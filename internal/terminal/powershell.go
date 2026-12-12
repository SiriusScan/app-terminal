package terminal

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

const (
	maxOutputBytes        = 64 * 1024
	outputTruncatedMarker = "\n[output truncated]\n"
)

// boundedOutput keeps the start of a stream and continues draining it after the limit.
type boundedOutput struct {
	data      [maxOutputBytes]byte
	used      int
	truncated bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := copy(b.data[b.used:], p)
	b.used += n
	b.truncated = b.truncated || n < len(p)
	return len(p), nil
}

func (b *boundedOutput) String() string {
	output := string(b.data[:b.used])
	if b.truncated {
		// The byte limit can split a UTF-8 sequence.
		return strings.ToValidUTF8(output, "") + outputTruncatedMarker
	}
	return output
}

type PowerShell struct{}

func NewPowerShell() (*PowerShell, error) {
	// Test PowerShell availability
	testCmd := exec.Command("pwsh", "-NoProfile", "-Command", "Get-Location")
	if err := testCmd.Run(); err != nil {
		return nil, fmt.Errorf("PowerShell not available: %v", err)
	}

	return &PowerShell{}, nil
}

// buildPowerShellCommand wraps a user command for headless PowerShell execution.
// Console resize is skipped when stdout is redirected (non-TTY containers) and
// guarded with try/catch so RawUI errors never fail or pollute command output.
// The user command runs inside a scriptblock (& { ... }) so variable
// assignments, control flow, and multi-statement commands pipe cleanly into
// Out-String without PowerShell parse errors.
func buildPowerShellCommand(command string) string {
	return fmt.Sprintf(`try {
	if ((-not [Console]::IsOutputRedirected) -and $Host -and $Host.UI -and $Host.UI.RawUI) {
		$Host.UI.RawUI.BufferSize = New-Object Management.Automation.Host.Size(120, 50)
		$Host.UI.RawUI.WindowSize = New-Object Management.Automation.Host.Size(120, 50)
	}
} catch {}
$OutputEncoding = [Text.Encoding]::UTF8
try { [Console]::OutputEncoding = [Text.Encoding]::UTF8 } catch {}
& {
%s
} | Out-String -Width 120`, command)
}

func (p *PowerShell) Execute(command string) (string, error) {
	return p.ExecuteContext(context.Background(), command)
}

func (p *PowerShell) ExecuteContext(ctx context.Context, command string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// Create PowerShell process with formatting
	formattedCmd := buildPowerShellCommand(command)

	args := []string{
		"-NoProfile",
		"-NonInteractive",
		"-Command",
		formattedCmd,
	}

	cmd := exec.CommandContext(ctx, "pwsh", args...)

	var stdout, stderr boundedOutput
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return stderr.String(), fmt.Errorf("command failed: %w", err)
	}

	// Process the output
	output := stdout.String()
	output = strings.ReplaceAll(output, "\r\n", "\n") // Normalize line endings
	output = strings.TrimSpace(output)                // Remove leading/trailing whitespace

	// Ensure consistent line endings for terminal
	if !strings.HasSuffix(output, "\n") {
		output += "\n"
	}

	return output, nil
}

func (p *PowerShell) Close() error {
	// Nothing to clean up in this implementation
	return nil
}
