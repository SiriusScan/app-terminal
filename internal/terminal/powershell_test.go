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
	if out.String() != full {
		t.Fatal("output at the limit should be preserved without a truncation marker")
	}

	for _, chunk := range []string{"tail", strings.Repeat("b", 2*maxOutputBytes)} {
		n, err = out.Write([]byte(chunk))
		if n != len(chunk) || err != nil {
			t.Fatalf("overflow Write returned (%d, %v), want (%d, nil)", n, err, len(chunk))
		}
	}
	if out.String() != full+outputTruncatedMarker {
		t.Fatal("overflow should preserve the retained prefix and append one marker")
	}
}

func TestBoundedOutputWhenLimitSplitsUTF8(t *testing.T) {
	var out boundedOutput
	prefix := strings.Repeat("a", maxOutputBytes-1)
	input := prefix + "é"
	n, err := out.Write([]byte(input))
	if n != len(input) || err != nil {
		t.Fatalf("Write returned (%d, %v), want (%d, nil)", n, err, len(input))
	}
	got := out.String()
	if !utf8.ValidString(got) || got != prefix+outputTruncatedMarker {
		t.Fatal("truncating inside a UTF-8 sequence should preserve a valid output prefix")
	}
}

func TestBuildPowerShellCommandGuardsConsoleResize(t *testing.T) {
	script := buildPowerShellCommand("Get-Location")

	if !strings.Contains(script, "[Console]::IsOutputRedirected") {
		t.Fatalf("script should skip RawUI resize when output is redirected:\n%s", script)
	}
	if !strings.Contains(script, "try {") || !strings.Contains(script, "} catch {}") {
		t.Fatalf("script should guard RawUI resize with try/catch:\n%s", script)
	}
	if !strings.Contains(script, "$OutputEncoding = [Text.Encoding]::UTF8") {
		t.Fatalf("script should configure UTF-8 output encoding:\n%s", script)
	}

	tryIdx := strings.Index(script, "try {")
	bufIdx := strings.Index(script, "$Host.UI.RawUI.BufferSize")
	winIdx := strings.Index(script, "$Host.UI.RawUI.WindowSize")
	catchIdx := strings.Index(script, "} catch {}")
	if tryIdx < 0 || bufIdx < 0 || winIdx < 0 || catchIdx < 0 || !(tryIdx < bufIdx && bufIdx < winIdx && winIdx < catchIdx) {
		t.Fatalf("RawUI BufferSize and WindowSize assignments must be inside try/catch:\n%s", script)
	}
}

func TestBuildPowerShellCommandWrapsInScriptBlock(t *testing.T) {
	tests := []struct {
		name    string
		command string
	}{
		{
			name:    "simple cmdlet",
			command: "Get-Location",
		},
		{
			name:    "variable assignment",
			command: "$x = 1",
		},
		{
			name:    "multi-statement command",
			command: "$x = 1; $y = 2; $x + $y",
		},
		{
			name:    "multi-line script",
			command: "$x = 1\n$x + 2",
		},
		{
			name:    "control flow statement",
			command: `if ($true) { "ok" }`,
		},
		{
			name:    "trailing comment",
			command: "Get-Date # show current date",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			script := buildPowerShellCommand(tc.command)
			wantBlock := "& {\n" + tc.command + "\n} | Out-String -Width 120"
			if !strings.Contains(script, wantBlock) {
				t.Fatalf("expected script to contain %q, got:\n%s", wantBlock, script)
			}

			barePipe := tc.command + " | Out-String -Width 120"
			if strings.Contains(script, barePipe) {
				t.Fatalf("script must not pipe bare command %q without scriptblock wrapper:\n%s", barePipe, script)
			}
		})
	}
}

func TestPowerShellExecuteWithStubBinary(t *testing.T) {
	tmpDir := t.TempDir()
	argsFile := filepath.Join(tmpDir, "args.txt")
	stubPath := filepath.Join(tmpDir, "pwsh")

	stubScript := `#!/bin/sh
if [ "$1" = "-NoProfile" ] && [ "$2" = "-NonInteractive" ] && [ "$3" = "-Command" ]; then
	printf '%s' "$4" > "` + argsFile + `"
	case "$4" in
		*"TRIGGER_FAIL"*)
			printf 'boom error\n' >&2
			exit 1
			;;
		*"TRIGGER_SLEEP"*)
			exec sleep 10
			;;
	esac
	printf '  hello\r\nworld  \r\n'
	exit 0
fi
exit 2
`
	if err := os.WriteFile(stubPath, []byte(stubScript), 0o755); err != nil {
		t.Fatalf("failed to write stub pwsh: %v", err)
	}

	t.Setenv("PATH", tmpDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ps := &PowerShell{}

	t.Run("success normalizes output and wraps command", func(t *testing.T) {
		got, err := ps.Execute("$x = 1; $x")
		if err != nil {
			t.Fatalf("Execute returned unexpected error: %v", err)
		}
		if got != "hello\nworld\n" {
			t.Fatalf("Execute output = %q, want %q", got, "hello\nworld\n")
		}

		captured, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read captured command: %v", err)
		}
		want := buildPowerShellCommand("$x = 1; $x")
		if string(captured) != want {
			t.Fatalf("pwsh -Command argument mismatch:\ngot:\n%s\nwant:\n%s", string(captured), want)
		}
	})

	t.Run("failure returns stderr and wrapped error", func(t *testing.T) {
		got, err := ps.Execute("TRIGGER_FAIL")
		if err == nil {
			t.Fatal("expected error from failing command, got nil")
		}
		if !strings.Contains(got, "boom error") {
			t.Fatalf("stderr output = %q, want to contain %q", got, "boom error")
		}
	})

	t.Run("context cancellation aborts subprocess", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		_, err := ps.ExecuteContext(ctx, "TRIGGER_SLEEP")
		if err == nil {
			t.Fatal("expected error when context is cancelled, got nil")
		}
	})
}
