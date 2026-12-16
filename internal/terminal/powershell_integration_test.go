package terminal

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests run the real wrapper in pwsh. They skip when pwsh is not on
// PATH. To run them against the engine image, build the test binary with
// `go test -c` and run it in a container that has pwsh:
//
//	/tmp/terminal.test -test.v -test.run Integration

func requirePwsh(t *testing.T) *PowerShell {
	t.Helper()
	if _, err := exec.LookPath("pwsh"); err != nil {
		t.Skip("pwsh is not on PATH")
	}
	return &PowerShell{}
}

func requireTool(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s is not on PATH", name)
	}
}

type pwshCase struct {
	name     string
	command  string
	timeout  time.Duration
	wantCode int
	// want is the exact output when set; contains/absent are checked otherwise.
	want     *string
	contains []string
	absent   []string
	prefix   string
	// inOrder must all appear, each after the previous one.
	inOrder []string
}

func strPtr(s string) *string { return &s }

func runPwshCase(t *testing.T, ps *PowerShell, tc pwshCase) ExecResult {
	t.Helper()
	timeout := tc.timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	res := ps.Execute(context.Background(), tc.command, timeout)
	t.Logf("exit=%v timedOut=%v duration=%v output:\n%s", derefCode(res.ExitCode), res.TimedOut, res.Duration, res.Output)
	if res.Err != nil {
		t.Fatalf("engine error: %v", res.Err)
	}
	if res.TimedOut {
		t.Fatal("unexpected timeout")
	}
	if res.ExitCode == nil || *res.ExitCode != tc.wantCode {
		t.Fatalf("exit code = %v, want %d", derefCode(res.ExitCode), tc.wantCode)
	}
	if tc.want != nil && res.Output != *tc.want {
		t.Fatalf("output = %q, want %q", res.Output, *tc.want)
	}
	for _, s := range tc.contains {
		if !strings.Contains(res.Output, s) {
			t.Fatalf("output is missing %q", s)
		}
	}
	for _, s := range tc.absent {
		if strings.Contains(res.Output, s) {
			t.Fatalf("output must not contain %q", s)
		}
	}
	if tc.prefix != "" && !strings.HasPrefix(res.Output, tc.prefix) {
		t.Fatalf("output must start with %q", tc.prefix)
	}
	checkInOrder(t, res.Output, tc.inOrder)
	return res
}

// checkInOrder fails unless every part appears in output after the previous
// one.
func checkInOrder(t *testing.T, output string, parts []string) {
	t.Helper()
	rest := output
	for _, part := range parts {
		i := strings.Index(rest, part)
		if i < 0 {
			t.Fatalf("output is missing %q in order %q", part, parts)
		}
		rest = rest[i+len(part):]
	}
}

func derefCode(code *int) interface{} {
	if code == nil {
		return nil
	}
	return *code
}

func TestIntegrationWrapperSemantics(t *testing.T) {
	ps := requirePwsh(t)

	cases := []pwshCase{
		{
			name:     "streams are merged in order and Write-Error fails the command",
			command:  "Write-Warning 'careful'; Write-Host 'host text'; Write-Error 'boom'; 'after'",
			wantCode: 1,
			want:     strPtr("WARNING: careful\nhost text\nERROR: boom\nafter"),
		},
		{
			name:     "verbose and information records",
			command:  "Write-Verbose 'detail' -Verbose; Write-Information 'info'; 'done'",
			wantCode: 0,
			want:     strPtr("VERBOSE: detail\ninfo\ndone"),
		},
		{
			name:     "throw is a failure",
			command:  "'before'; throw 'fatal'; 'unreached'",
			wantCode: 1,
			want:     strPtr("before\nERROR: fatal"),
		},
		{
			name:     "non-terminating cmdlet error continues and fails",
			command:  "Get-Item /sirius-does-not-exist; 'after'",
			wantCode: 1,
			contains: []string{"ERROR: Cannot find path", "after"},
		},
		{
			name:     "unbalanced brace is a parse error",
			command:  "if ($true) {\n 'x'",
			wantCode: 2,
			prefix:   "ParseError: ",
		},
		{
			name:     "explicit exit keeps streamed output",
			command:  `"line1"; exit 7`,
			wantCode: 7,
			want:     strPtr("line1"),
		},
		{
			name:     "formatted output survives a later exit",
			command:  "Get-Date | Select-Object Year,Month; exit 3",
			wantCode: 3,
			inOrder:  []string{"Year Month", "----", fmt.Sprint(time.Now().Year())},
		},
		{
			name:     "formatted output survives exit 0",
			command:  "Get-ChildItem / | Select-Object -First 3 Name,Mode; exit 0",
			wantCode: 0,
			inOrder:  []string{"Name", "Mode", "----"},
		},
		{
			name:     "formatted output keeps its place between strings",
			command:  "'first'; Get-Date | Select-Object Year,Month; 'after'",
			wantCode: 0,
			inOrder:  []string{"first", "Year Month", fmt.Sprint(time.Now().Year()), "after"},
		},
		{
			name:     "break out of ForEach-Object after a failing native command keeps its exit code",
			command:  "sh -c 'echo native-fail >&2; exit 7'; 1..5 | ForEach-Object { if ($_ -gt 2) { break }; $_ }",
			wantCode: 7,
			want:     strPtr("native-fail\n1\n2"),
		},
		{
			name:     "break out of ForEach-Object after a cmdlet error still fails",
			command:  "Get-Item /sirius-does-not-exist; 1..5 | % { if ($_ -gt 2) { break }; $_ }",
			wantCode: 1,
			inOrder:  []string{"ERROR: Cannot find path", "1\n2"},
			absent:   []string{"3"},
		},
		{
			name:     "break after formatted output keeps the table",
			command:  "Get-Date | Select-Object Year,Month; 1..3 | % { if ($_ -eq 2) { break } }",
			wantCode: 0,
			inOrder:  []string{"Year Month", "----", fmt.Sprint(time.Now().Year())},
		},
		{
			name:     "top-level continue ends the command",
			command:  "'a'; continue; 'b'",
			wantCode: 0,
			want:     strPtr("a"),
		},
		{
			name:     "objects are formatted",
			command:  "Get-Date | Select-Object Year,Month",
			wantCode: 0,
			contains: []string{"Year", "Month", "----"},
		},
		{
			name:     "multi-statement command starting with Get- is not reformatted",
			command:  "Get-Date -Format 'yyyy'; 'second statement'",
			wantCode: 0,
			contains: []string{fmt.Sprint(time.Now().Year()), "second statement"},
			absent:   []string{"Format-Table", "ParseError"},
		},
		{
			name:     "exit code is the last native command's exit code",
			command:  "sh -c 'exit 28'; 'after'",
			wantCode: 28,
			want:     strPtr("after"),
		},
		{
			name:     "native stderr is kept when pwsh exits 0",
			command:  "sh -c 'echo to-stderr >&2'; 'after'",
			wantCode: 0,
			contains: []string{"to-stderr", "after"},
		},
		{
			name:     "native stdout and stderr with a non-zero exit",
			command:  "sh -c 'echo out-line; echo err-line >&2; exit 35'",
			wantCode: 35,
			contains: []string{"out-line", "err-line"},
		},
		{
			name:     "unicode output",
			command:  "'héllo ✓ 世界 🚀'; [string][char]0x00e9; Write-Output 'Ωmega'",
			wantCode: 0,
			want:     strPtr("héllo ✓ 世界 🚀\né\nΩmega"),
		},
		{
			name:     "trailing comment line",
			command:  "'ok'\n# trailing comment",
			wantCode: 0,
			want:     strPtr("ok"),
		},
		{
			name:     "trailing inline comment",
			command:  "'ok' # show ok",
			wantCode: 0,
			want:     strPtr("ok"),
		},
		{
			name:     "stdin is /dev/null so readers do not hang",
			command:  "cat; 'stdin closed'",
			timeout:  20 * time.Second,
			wantCode: 0,
			want:     strPtr("stdin closed"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runPwshCase(t, ps, tc)
		})
	}
}

func TestIntegrationCurlStderrIsKept(t *testing.T) {
	ps := requirePwsh(t)
	requireTool(t, "curl")
	// Port 1 on loopback refuses the connection, so curl exits 7 and writes
	// its diagnosis to stderr for both schemes.
	cmd := `foreach ($u in 'http://127.0.0.1:1/', 'https://127.0.0.1:1/') {
  "== $u"
  curl -sSk -D - $u -o /dev/null --max-time 15
}`
	runPwshCase(t, ps, pwshCase{
		command:  cmd,
		wantCode: 7,
		contains: []string{"== http://127.0.0.1:1/", "== https://127.0.0.1:1/", "curl: (7)"},
	})
	// A break out of ForEach-Object must not hide curl's failure.
	runPwshCase(t, ps, pwshCase{
		command:  `curl -sS http://127.0.0.1:1/ -o /dev/null --max-time 15; 1..5 | ForEach-Object { if ($_ -gt 2) { break }; $_ }`,
		wantCode: 7,
		inOrder:  []string{"curl: (7)", "1\n2"},
	})
}

func TestIntegrationLongCommand(t *testing.T) {
	ps := requirePwsh(t)

	var b strings.Builder
	b.WriteString(`$name = "Sirius"
$items = @{ 'alpha' = 1; "beta" = 2; gamma = @(3, 4) }
$literal = @'
literal $name {braces} "double" 'single' ` + "`" + `backtick
'@
$expanded = @"
expanded $name and $($items['beta'] + 40) {braces} 'single'
"@
function Join-Parts { param([string[]] $Parts) ($Parts | ForEach-Object { "[$_]" }) -join '' }
if ($items.ContainsKey('alpha')) { $literal.TrimEnd() } else { 'missing' }
$expanded
Join-Parts -Parts @('a', "b", 'c''d')
$sum = 0; foreach ($n in $items.gamma) { $sum += $n }; "sum=$sum"
`)
	// Pad to well over 2000 characters with statements that keep producing
	// checkable output.
	for i := 0; b.Len() < 2100; i++ {
		fmt.Fprintf(&b, "$v%d = \"{q%d}\" + '\"' + \"'\"; if ($v%d.Length -lt 0) { throw 'never' } # pad %d\n", i, i, i, i)
	}
	b.WriteString(`"tail $($v0) done"` + "\n# closing comment")
	command := b.String()
	if len(command) < 2000 {
		t.Fatalf("command is only %d characters", len(command))
	}

	want := strings.Join([]string{
		`literal $name {braces} "double" 'single' ` + "`" + `backtick`,
		`expanded Sirius and 42 {braces} 'single'`,
		`[a][b][c'd]`,
		`sum=7`,
		`tail {q0}"' done`,
	}, "\n")
	runPwshCase(t, ps, pwshCase{command: command, wantCode: 0, want: &want})
}

// sleepAlive reports whether a process whose arguments are "sleep <arg>"
// is still running (zombies excluded).
func sleepAlive(arg string) bool {
	entries, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, path := range entries {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "sleep\x00"+arg+"\x00" {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(filepath.Dir(path), "stat"))
		if err != nil {
			continue
		}
		if fields := strings.Fields(string(stat)); len(fields) > 2 && fields[2] != "Z" {
			return true
		}
	}
	return false
}

func TestIntegrationTimeoutKillsChildren(t *testing.T) {
	ps := requirePwsh(t)
	requireTool(t, "sleep")

	cases := []struct {
		name    string
		command string
		marker  string
		want    string
		inOrder []string
	}{
		{name: "native child", command: "'before'; sleep 37.25; 'after'", marker: "37.25", want: "before"},
		{name: "native child inside a pipeline", command: "'before'; sleep 38.25 | Out-String; 'after'", marker: "38.25", want: "before"},
		{name: "pwsh itself", command: "'before'; Start-Sleep -Seconds 30; 'after'", want: "before"},
		{
			name:    "formatted output then a string before a native child",
			command: "Get-ChildItem / | Select-Object -First 3 Name; 'after'; sh -c 'sleep 40.25'; 'unreached'",
			marker:  "40.25",
			inOrder: []string{"Name", "----", "after"},
		},
		{
			name:    "formatted output between strings before Start-Sleep",
			command: "'first'; Get-Date | Select-Object Year,Month; 'after'; Start-Sleep 30; 'unreached'",
			inOrder: []string{"first", "Year Month", fmt.Sprint(time.Now().Year()), "after"},
		},
		{
			name:    "formatted output directly before a native child",
			command: "Get-Date | Select-Object Year,Month; sleep 41.25; 'unreached'",
			marker:  "41.25",
			inOrder: []string{"Year Month", "----", fmt.Sprint(time.Now().Year())},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			timeout := 3 * time.Second
			start := time.Now()
			res := ps.Execute(context.Background(), tc.command, timeout)
			elapsed := time.Since(start)
			t.Logf("timedOut=%v elapsed=%v output=%q", res.TimedOut, elapsed, res.Output)
			if !res.TimedOut || res.ExitCode != nil || res.Err != nil {
				t.Fatalf("result = %+v", res)
			}
			if elapsed > timeout+stopGracePeriod+pipeWaitDelay+2*time.Second {
				t.Fatalf("timeout returned after %v", elapsed)
			}
			if tc.want != "" && res.Output != tc.want {
				t.Fatalf("partial output = %q, want %q", res.Output, tc.want)
			}
			if strings.Contains(res.Output, "unreached") {
				t.Fatal("the command kept running after the timeout")
			}
			checkInOrder(t, res.Output, tc.inOrder)
			if tc.marker != "" {
				deadline := time.Now().Add(3 * time.Second)
				for sleepAlive(tc.marker) {
					if time.Now().After(deadline) {
						t.Fatalf("child 'sleep %s' survived the timeout", tc.marker)
					}
					time.Sleep(50 * time.Millisecond)
				}
			}
		})
	}
}

func TestIntegrationManagerV2EndToEnd(t *testing.T) {
	ps := requirePwsh(t)
	m, rec := newTestManager(t, ps)

	m.handleCommand(marshalRequest(t, v2Request(`"line1"; exit 7`, "int-1", map[string]interface{}{"timeoutSeconds": 30})))
	m.handleCommand(marshalRequest(t, v2Request("'before'; sleep 39.25", "int-2", map[string]interface{}{"timeoutSeconds": 2})))
	m.handleCommand(marshalRequest(t, legacyRequest("Write-Error 'boom'", "terminal_response")))

	msgs := rec.all()
	if len(msgs) != 3 {
		t.Fatalf("replies = %d", len(msgs))
	}
	r1 := decodeReply(t, msgs[0].body)
	if r1.RequestID != "int-1" || r1.Status != StatusFailed || r1.ExitCode == nil || *r1.ExitCode != 7 || r1.Output != "line1" {
		t.Fatalf("reply 1 = %+v", r1)
	}
	r2 := decodeReply(t, msgs[1].body)
	if r2.RequestID != "int-2" || r2.Status != StatusTimeout || r2.ExitCode != nil || r2.Output != "before" || r2.DurationMs < 2000 {
		t.Fatalf("reply 2 = %+v", r2)
	}
	if got := msgs[2].body; got != "ERROR: boom\n[exit code 1]\n" || !msgs[2].declared {
		t.Fatalf("legacy reply = %q", got)
	}
}
