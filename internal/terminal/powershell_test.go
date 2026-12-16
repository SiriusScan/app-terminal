package terminal

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestBoundedOutputAtLimit(t *testing.T) {
	var out boundedOutput
	full := strings.Repeat("a", maxOutputBytes)
	n, err := out.Write([]byte(full))
	if n != len(full) || err != nil {
		t.Fatalf("Write returned (%d, %v), want (%d, nil)", n, err, len(full))
	}
	if got, truncated := out.snapshot(); got != full || truncated {
		t.Fatal("output at the limit should be preserved without truncation")
	}

	for _, chunk := range []string{"tail", strings.Repeat("b", 2*maxOutputBytes)} {
		n, err = out.Write([]byte(chunk))
		if n != len(chunk) || err != nil {
			t.Fatalf("overflow Write returned (%d, %v), want (%d, nil)", n, err, len(chunk))
		}
	}
	if got, truncated := out.snapshot(); got != full || !truncated {
		t.Fatal("overflow should keep the prefix and report truncation")
	}
}

func TestMergeOutput(t *testing.T) {
	cases := []struct {
		name      string
		stdout    string
		stderr    string
		want      string
		truncated bool
	}{
		{"crlf and trailing whitespace", "  hello\r\nworld  \r\n\r\n", "", "  hello\nworld", false},
		{"pwsh stderr is appended", "out\n", "crash text\n", "out\ncrash text", false},
		{"stderr only", "", "boom\n", "boom", false},
		{"empty", "\n \n", "", "", false},
		{"unicode", "héllo ✓ 世界\n", "", "héllo ✓ 世界", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, truncated := mergeOutput(tc.stdout, false, tc.stderr, false)
			if got != tc.want || truncated != tc.truncated {
				t.Fatalf("mergeOutput = (%q, %v), want (%q, %v)", got, truncated, tc.want, tc.truncated)
			}
		})
	}
}

func TestMergeOutputTruncation(t *testing.T) {
	t.Run("total over the limit", func(t *testing.T) {
		got, truncated := mergeOutput(strings.Repeat("a", maxOutputBytes-2), false, "bbbb", false)
		if !truncated || !strings.HasSuffix(got, outputTruncatedMarker) {
			t.Fatalf("expected truncation marker, got suffix %q", got[len(got)-30:])
		}
		if body := strings.TrimSuffix(got, outputTruncatedMarker); len(body) > maxOutputBytes {
			t.Fatalf("kept %d bytes, limit %d", len(body), maxOutputBytes)
		}
	})

	t.Run("stream already truncated", func(t *testing.T) {
		got, truncated := mergeOutput("abc", true, "", false)
		if !truncated || got != "abc"+outputTruncatedMarker {
			t.Fatalf("got (%q, %v)", got, truncated)
		}
	})

	t.Run("limit splits a UTF-8 sequence", func(t *testing.T) {
		prefix := strings.Repeat("a", maxOutputBytes-1)
		got, truncated := mergeOutput(prefix+"é", false, "", false)
		if !truncated || !utf8.ValidString(got) || got != prefix+outputTruncatedMarker {
			t.Fatal("truncating inside a UTF-8 sequence should keep a valid prefix")
		}
	})
}

func TestWrapperScriptIsStatic(t *testing.T) {
	for _, want := range []string{
		"$env:SIRIUS_COMMAND_B64",
		"[ScriptBlock]::Create(",
		"*>&1",
		"'ParseError: '",
		"Out-String -Stream -Width 200",
		"$PSNativeCommandUseErrorActionPreference = $false",
	} {
		if !strings.Contains(wrapperScript, want) {
			t.Fatalf("wrapper is missing %q", want)
		}
	}
	if strings.Contains(wrapperScript, "%s") || strings.Contains(wrapperScript, "Format-Table") {
		t.Fatal("wrapper must not splice the command or force table formatting")
	}
}

func TestCommandEnvReplacesInheritedValue(t *testing.T) {
	t.Setenv(commandEnvVar, "c3RhbGU=")
	env := commandEnv("Get-Date")
	count := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, commandEnvVar+"=") {
			count++
			if kv != commandEnvVar+"=R2V0LURhdGU=" {
				t.Fatalf("env = %q", kv)
			}
		}
	}
	if count != 1 {
		t.Fatalf("%s appears %d times", commandEnvVar, count)
	}
}

// stubPwsh writes a shell script that stands in for pwsh. It checks the
// argument shape, decodes the command from the environment and acts on it.
func stubPwsh(t *testing.T) (*PowerShell, string) {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	pidFile := filepath.Join(dir, "child.pid")
	stub := filepath.Join(dir, "pwsh")
	script := `#!/bin/sh
if [ "$1" != "-NoProfile" ] || [ "$2" != "-NonInteractive" ] || [ "$3" != "-Command" ] || [ $# -ne 4 ]; then
	echo "bad args" >&2
	exit 99
fi
printf '%s' "$4" > "` + argsFile + `"
cmd=$(printf '%s' "$SIRIUS_COMMAND_B64" | base64 -d)
case "$cmd" in
	ECHO:*) printf '%s\r\n' "${cmd#ECHO:}" ;;
	EXIT:*) printf 'before exit\n'; exit "${cmd#EXIT:}" ;;
	STDERR) printf 'out line\n'; printf 'pwsh crash text\n' >&2; exit 0 ;;
	STDIN) cat; printf 'stdin closed\n' ;;
	HANG)
		printf 'partial line\n'
		sleep 30 &
		echo $! > "` + pidFile + `"
		wait ;;
	ORPHAN)
		sleep 30 &
		echo $! > "` + pidFile + `"
		printf 'parent done\n'
		exit 0 ;;
	INTFLUSH)
		trap 'printf "flushed on stop\n"; exit 1' INT
		printf 'partial line\n'
		sleep 30 &
		echo $! > "` + pidFile + `"
		wait ;;
	IGNOREINT)
		trap '' INT
		printf 'partial line\n'
		sleep 30 &
		echo $! > "` + pidFile + `"
		while :; do wait; done ;;
	SIGNAL) kill -9 $$ ;;
	*) printf 'unknown\n'; exit 98 ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	return &PowerShell{binary: stub}, dir
}

func processAlive(t *testing.T, pidFile string) bool {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	pid := strings.TrimSpace(string(data))
	stat, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return false
	}
	// A zombie (state Z) is dead but not yet reaped by its parent.
	fields := strings.Fields(string(stat))
	return len(fields) > 2 && fields[2] != "Z"
}

func TestPowerShellExecuteWithStub(t *testing.T) {
	ps, dir := stubPwsh(t)
	ctx := context.Background()

	t.Run("passes the static wrapper and the encoded command", func(t *testing.T) {
		res := ps.Execute(ctx, `ECHO:"quoted" $x {braces} ✓`, 10*time.Second)
		if res.Err != nil || res.ExitCode == nil || *res.ExitCode != 0 {
			t.Fatalf("result = %+v", res)
		}
		if res.Output != `"quoted" $x {braces} ✓` {
			t.Fatalf("output = %q", res.Output)
		}
		captured, err := os.ReadFile(filepath.Join(dir, "args.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if string(captured) != wrapperScript {
			t.Fatal("pwsh -Command argument must be exactly the static wrapper")
		}
	})

	t.Run("exit code is reported with output", func(t *testing.T) {
		res := ps.Execute(ctx, "EXIT:35", 10*time.Second)
		if res.ExitCode == nil || *res.ExitCode != 35 || res.Output != "before exit" || res.Err != nil {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("pwsh stderr is appended even on exit 0", func(t *testing.T) {
		res := ps.Execute(ctx, "STDERR", 10*time.Second)
		if res.ExitCode == nil || *res.ExitCode != 0 || res.Output != "out line\npwsh crash text" {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("stdin is /dev/null", func(t *testing.T) {
		start := time.Now()
		res := ps.Execute(ctx, "STDIN", 5*time.Second)
		if res.TimedOut || res.Output != "stdin closed" || time.Since(start) > 3*time.Second {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("timeout kills the process group and keeps partial output", func(t *testing.T) {
		start := time.Now()
		res := ps.Execute(ctx, "HANG", 300*time.Millisecond)
		elapsed := time.Since(start)
		if !res.TimedOut || res.ExitCode != nil || res.Output != "partial line" {
			t.Fatalf("result = %+v", res)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("timeout took %v", elapsed)
		}
		waitFor(t, func() bool { return !processAlive(t, filepath.Join(dir, "child.pid")) })
	})

	t.Run("timeout sends SIGINT first so pending output is flushed", func(t *testing.T) {
		start := time.Now()
		res := ps.Execute(ctx, "INTFLUSH", 300*time.Millisecond)
		elapsed := time.Since(start)
		if !res.TimedOut || res.ExitCode != nil || res.Output != "partial line\nflushed on stop" {
			t.Fatalf("result = %+v", res)
		}
		if elapsed > stopGracePeriod {
			t.Fatalf("a process that exits on SIGINT must not wait out the grace period; took %v", elapsed)
		}
		waitFor(t, func() bool { return !processAlive(t, filepath.Join(dir, "child.pid")) })
	})

	t.Run("timeout SIGKILLs the group when SIGINT is ignored", func(t *testing.T) {
		graceful := &PowerShell{binary: ps.binary, stopGrace: 500 * time.Millisecond}
		start := time.Now()
		res := graceful.Execute(ctx, "IGNOREINT", 300*time.Millisecond)
		elapsed := time.Since(start)
		if !res.TimedOut || res.ExitCode != nil || res.Output != "partial line" {
			t.Fatalf("result = %+v", res)
		}
		if elapsed < 800*time.Millisecond || elapsed > 3*time.Second {
			t.Fatalf("expected SIGKILL after timeout plus grace, took %v", elapsed)
		}
		waitFor(t, func() bool { return !processAlive(t, filepath.Join(dir, "child.pid")) })
	})

	t.Run("orphaned child holding pipes cannot hang Wait", func(t *testing.T) {
		start := time.Now()
		res := ps.Execute(ctx, "ORPHAN", 20*time.Second)
		elapsed := time.Since(start)
		if res.TimedOut || res.ExitCode == nil || *res.ExitCode != 0 || res.Output != "parent done" {
			t.Fatalf("result = %+v", res)
		}
		if elapsed > pipeWaitDelay+3*time.Second {
			t.Fatalf("Wait took %v", elapsed)
		}
		waitFor(t, func() bool { return !processAlive(t, filepath.Join(dir, "child.pid")) })
	})

	t.Run("context cancellation aborts", func(t *testing.T) {
		cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		res := ps.Execute(cctx, "HANG", time.Minute)
		if !res.Canceled || res.TimedOut || res.ExitCode != nil {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("killed by a foreign signal reports 128+signal", func(t *testing.T) {
		res := ps.Execute(ctx, "SIGNAL", 10*time.Second)
		if res.ExitCode == nil || *res.ExitCode != 137 {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("start failure is an engine error", func(t *testing.T) {
		missing := &PowerShell{binary: filepath.Join(dir, "does-not-exist")}
		res := missing.Execute(ctx, "Get-Date", time.Second)
		if res.Err == nil || res.ExitCode != nil || !strings.Contains(res.Output, "failed to start PowerShell") {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("oversized command is rejected", func(t *testing.T) {
		res := ps.Execute(ctx, strings.Repeat("x", maxCommandBytes+1), time.Second)
		if res.Err == nil || res.ExitCode != nil {
			t.Fatalf("result = %+v", res)
		}
	})
}
