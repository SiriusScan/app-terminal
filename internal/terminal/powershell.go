package terminal

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	// maxOutputBytes bounds the output returned in a reply.
	maxOutputBytes        = 64 * 1024
	outputTruncatedMarker = "\n[output truncated]"

	// maxCommandBytes bounds the command text. The command travels base64
	// encoded in one environment variable, and Linux limits a single
	// environment string to 128 KiB.
	maxCommandBytes = 64 * 1024

	// commandEnvVar carries the base64 (UTF-8) user command to the wrapper.
	commandEnvVar = "SIRIUS_COMMAND_B64"

	// pipeWaitDelay bounds how long Wait keeps reading pipes that a surviving
	// child process holds open after pwsh exits or is killed.
	pipeWaitDelay = 2 * time.Second

	// stopGracePeriod is how long a timed-out or cancelled command gets
	// after SIGINT (pwsh stops the pipeline and the wrapper flushes pending
	// formatted output) before the whole process group gets SIGKILL.
	stopGracePeriod = 2 * time.Second
)

// wrapperScript is the static script passed to pwsh with -Command. The user
// command is never spliced into it: the wrapper decodes SIRIUS_COMMAND_B64,
// compiles it as a script block and runs it with every PowerShell stream and
// native stderr merged, in order, into stdout. The process exit code is the
// last native command's exit code, else 1 when an error record was written,
// else 0. A command that does not parse exits 2 with "ParseError: ...".
//
// The user block runs inside a one-pass do/while loop, so a stray break or
// continue (for example breaking out of ForEach-Object) ends only the user
// command, like it ends a top-level script, and the exit-code lines still
// run.
//
// Every line is written to stdout as soon as it exists, so output survives a
// user "exit N" and the timeout kill. Strings and stream records are written
// directly. Other objects go to an Out-String formatter that is flushed
// before the next string or record and in a finally block, which runs on
// "exit N" and when pwsh stops the pipeline on SIGINT (the first step of the
// timeout kill, see stopProcessGroup).
const wrapperScript = `$ErrorActionPreference = 'Continue'
$ProgressPreference = 'SilentlyContinue'
$InformationPreference = 'Continue'
$PSNativeCommandUseErrorActionPreference = $false
try { $PSStyle.OutputRendering = 'PlainText' } catch {}
$OutputEncoding = [Text.UTF8Encoding]::new($false)
try { [Console]::OutputEncoding = $OutputEncoding } catch {}
$global:LASTEXITCODE = 0
$siriusFailed = $false
$siriusFormatter = $null
function siriusFlush {
  if ($script:siriusFormatter) {
    $f = $script:siriusFormatter; $script:siriusFormatter = $null
    foreach ($l in $f.End()) { [Console]::Out.WriteLine($l) }
  }
}
try {
  $siriusBlock = [ScriptBlock]::Create([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($env:SIRIUS_COMMAND_B64)))
} catch {
  $e = $_.Exception; if ($e.InnerException) { $e = $e.InnerException }
  [Console]::Out.WriteLine('ParseError: ' + $e.Message); exit 2
}
try {
  & {
    try { do { & $siriusBlock } while ($false) } catch { $_ }
  } *>&1 | ForEach-Object {
    $line = $null
    if ($_ -is [System.Management.Automation.ErrorRecord]) {
      if ($_.FullyQualifiedErrorId -like 'NativeCommandError*') { $line = "$_" }
      else { $script:siriusFailed = $true; $line = 'ERROR: ' + $_.ToString() }
    } elseif ($_ -is [System.Management.Automation.WarningRecord]) { $line = 'WARNING: ' + $_.Message }
    elseif ($_ -is [System.Management.Automation.VerboseRecord]) { $line = 'VERBOSE: ' + $_.Message }
    elseif ($_ -is [System.Management.Automation.DebugRecord]) { $line = 'DEBUG: ' + $_.Message }
    elseif ($_ -is [System.Management.Automation.InformationRecord]) { $line = $_.ToString() }
    elseif ($_ -is [string]) { $line = $_ }
    if ($null -ne $line) {
      siriusFlush
      [Console]::Out.WriteLine($line)
    } elseif ($null -ne $_) {
      if (-not $script:siriusFormatter) {
        $script:siriusFormatter = { Out-String -Stream -Width 200 }.GetSteppablePipeline()
        $script:siriusFormatter.Begin($true)
      }
      foreach ($l in $script:siriusFormatter.Process($_)) { [Console]::Out.WriteLine($l) }
    }
  }
} finally {
  siriusFlush
}
$code = $global:LASTEXITCODE
if ($code -is [int] -and $code -ne 0) { exit $code }
if ($siriusFailed) { exit 1 }
exit 0
`

// ExecResult describes one command run.
type ExecResult struct {
	// Output is the merged, ordered stdout and stderr of the wrapper, with
	// any text pwsh itself wrote to stderr appended. CRLF is normalized to
	// LF, trailing whitespace is trimmed and the size is bounded.
	Output string
	// Truncated reports that Output was cut to maxOutputBytes.
	Truncated bool
	// ExitCode is the process exit code; nil when the process did not exit
	// on its own (timeout, cancellation, start failure).
	ExitCode *int
	// TimedOut reports that the process group was killed at the timeout.
	TimedOut bool
	// Canceled reports that the process group was killed because ctx ended
	// (engine shutdown).
	Canceled bool
	// Err is an engine-side failure (pwsh did not start, invalid command).
	Err error
	// Duration is the wall time of the run.
	Duration time.Duration
}

// boundedOutput keeps the start of a stream and continues draining it after
// the limit. It is safe for concurrent writes.
type boundedOutput struct {
	mu        sync.Mutex
	data      []byte
	truncated bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	room := maxOutputBytes - len(b.data)
	if room > 0 {
		n := len(p)
		if n > room {
			n = room
		}
		b.data = append(b.data, p[:n]...)
	}
	if len(p) > room {
		b.truncated = true
	}
	return len(p), nil
}

func (b *boundedOutput) snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data), b.truncated
}

// normalizeOutput converts CRLF (and stray CR) line endings to LF and trims
// trailing whitespace. Leading indentation is preserved.
func normalizeOutput(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimRight(s, " \t\r\n")
}

// truncateUTF8 cuts s to at most limit bytes without splitting a UTF-8
// sequence.
func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// mergeOutput builds the reply output from the wrapper stdout and pwsh's own
// stderr, bounded to maxOutputBytes.
func mergeOutput(stdout string, stdoutTruncated bool, stderr string, stderrTruncated bool) (string, bool) {
	merged := normalizeOutput(stdout)
	if extra := normalizeOutput(stderr); extra != "" {
		if merged != "" {
			merged += "\n"
		}
		merged += extra
	}
	truncated := stdoutTruncated || stderrTruncated || len(merged) > maxOutputBytes
	if truncated {
		merged = strings.TrimRight(truncateUTF8(merged, maxOutputBytes), " \t\r\n") + outputTruncatedMarker
	}
	return strings.ToValidUTF8(merged, string(utf8.RuneError)), truncated
}

// PowerShell runs commands in a fresh pwsh process per command.
type PowerShell struct {
	// binary is the pwsh executable; empty means "pwsh" from PATH.
	binary string
	// stopGrace overrides stopGracePeriod when positive (tests).
	stopGrace time.Duration
}

func NewPowerShell() (*PowerShell, error) {
	// Test PowerShell availability
	testCmd := exec.Command("pwsh", "-NoProfile", "-NonInteractive", "-Command", "exit 0")
	if err := testCmd.Run(); err != nil {
		return nil, fmt.Errorf("PowerShell not available: %v", err)
	}

	return &PowerShell{}, nil
}

func (p *PowerShell) pwshPath() string {
	if p != nil && p.binary != "" {
		return p.binary
	}
	return "pwsh"
}

// commandEnv returns the process environment with the encoded command set,
// replacing any inherited value.
func commandEnv(command string) []string {
	prefix := commandEnvVar + "="
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, prefix) {
			env = append(env, kv)
		}
	}
	return append(env, prefix+base64.StdEncoding.EncodeToString([]byte(command)))
}

// killProcessGroup sends SIGKILL to every process in the group led by pid.
func killProcessGroup(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

func (p *PowerShell) stopGracePeriod() time.Duration {
	if p != nil && p.stopGrace > 0 {
		return p.stopGrace
	}
	return stopGracePeriod
}

// stopProcessGroup ends a timed-out or cancelled run. SIGINT goes to the
// whole group first: pwsh stops the running pipeline, the wrapper's finally
// block writes any formatted output it still holds, and native children get
// the chance to exit. After pwsh exits, or after the grace period, the whole
// group gets SIGKILL. pwsh is not reaped yet (see awaitExit), so its pid
// still names the group.
func (p *PowerShell) stopProcessGroup(pid int, exited <-chan struct{}) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGINT)
	grace := time.NewTimer(p.stopGracePeriod())
	select {
	case <-exited:
	case <-grace.C:
	}
	grace.Stop()
	killProcessGroup(pid)
}

// Execute runs command with the given timeout. ctx cancellation (engine
// shutdown) kills the process group like a timeout does. A non-positive
// timeout means no timeout beyond ctx.
func (p *PowerShell) Execute(ctx context.Context, command string, timeout time.Duration) ExecResult {
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()
	result := ExecResult{}

	if len(command) > maxCommandBytes {
		result.Err = fmt.Errorf("command is %d bytes; the limit is %d bytes", len(command), maxCommandBytes)
		result.Output = result.Err.Error()
		return result
	}
	if err := ctx.Err(); err != nil {
		result.Canceled = true
		result.Duration = time.Since(start)
		return result
	}

	cmd := exec.Command(p.pwshPath(), "-NoProfile", "-NonInteractive", "-Command", wrapperScript)
	cmd.Env = commandEnv(command)
	cmd.Stdin = nil // os/exec connects a nil Stdin to /dev/null.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = pipeWaitDelay

	var stdout, stderr boundedOutput
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		result.Err = fmt.Errorf("failed to start PowerShell: %w", err)
		result.Output = result.Err.Error()
		result.Duration = time.Since(start)
		return result
	}
	pid := cmd.Process.Pid

	// exited is closed once pwsh has exited. On Linux pwsh stays unreaped
	// until cmd.Wait below, after every signal to its group has been sent.
	exited := make(chan struct{})
	var waitErr error
	reaped := false
	go func() {
		if !awaitExit(pid) {
			waitErr = cmd.Wait()
			reaped = true
		}
		close(exited)
	}()

	var timer <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timer = t.C
	}

	select {
	case <-exited:
	case <-timer:
		result.TimedOut = true
		p.stopProcessGroup(pid, exited)
	case <-ctx.Done():
		result.Canceled = true
		p.stopProcessGroup(pid, exited)
	}
	<-exited
	if !reaped {
		waitErr = cmd.Wait()
	}

	if errors.Is(waitErr, exec.ErrWaitDelay) {
		// pwsh exited but a child still holds the output pipes, so the group
		// still has a member: kill the stragglers.
		killProcessGroup(pid)
	}

	result.Duration = time.Since(start)
	out, outTrunc := stdout.snapshot()
	errOut, errTrunc := stderr.snapshot()
	result.Output, result.Truncated = mergeOutput(out, outTrunc, errOut, errTrunc)

	if result.TimedOut || result.Canceled {
		return result
	}

	state := cmd.ProcessState
	if state == nil {
		result.Err = fmt.Errorf("PowerShell did not run: %v", waitErr)
		if result.Output == "" {
			result.Output = result.Err.Error()
		}
		return result
	}
	code := state.ExitCode()
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		// Killed by a signal we did not send (for example the OOM killer).
		code = 128 + int(ws.Signal())
	}
	result.ExitCode = &code
	return result
}

func (p *PowerShell) Close() error {
	// Nothing to clean up: every command runs in its own process.
	return nil
}
