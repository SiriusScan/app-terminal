package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SiriusScan/go-api/sirius/queue"
)

type fakeExecutor struct {
	mu       sync.Mutex
	commands []string
	output   string
	err      error
	closed   atomic.Int32
}

func (f *fakeExecutor) ExecuteContext(_ context.Context, command string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, command)
	return f.output, f.err
}

func (f *fakeExecutor) Close() error {
	f.closed.Add(1)
	return nil
}

func (f *fakeExecutor) lastCommand() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.commands) == 0 {
		return ""
	}
	return f.commands[len(f.commands)-1]
}

func TestNewManagerDefaultsToListenWithRetry(t *testing.T) {
	m := newManager(context.Background(), &fakeExecutor{}, nil)
	defer m.Shutdown()

	got := reflect.ValueOf(m.listenFunc).Pointer()
	want := reflect.ValueOf(queue.ListenWithRetry).Pointer()
	if got != want {
		t.Fatal("Manager should default to queue.ListenWithRetry for resilient RabbitMQ reconnection")
	}
}

func TestManagerListenForCommandsAndShutdown(t *testing.T) {
	exec := &fakeExecutor{output: "ok\n"}
	m := newManager(context.Background(), exec, nil)

	started := make(chan struct{})
	listenerExited := make(chan struct{})
	var gotQueue string
	var gotCtxErr error

	m.listenFunc = func(ctx context.Context, qName string, processor queue.MessageProcessor) {
		defer close(listenerExited)
		gotQueue = qName
		if processor == nil {
			t.Error("expected non-nil message processor")
		}
		close(started)
		<-ctx.Done()
		gotCtxErr = ctx.Err()
	}

	go m.ListenForCommands()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for listener to start")
	}

	m.Shutdown()

	select {
	case <-listenerExited:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for listener to exit after Shutdown")
	}

	if gotQueue != "terminal" {
		t.Fatalf("queue name = %q, want %q", gotQueue, "terminal")
	}
	if !errors.Is(gotCtxErr, context.Canceled) {
		t.Fatalf("listener ctx.Err() = %v, want context.Canceled", gotCtxErr)
	}
	if exec.closed.Load() != 1 {
		t.Fatalf("executor Close() called %d times, want 1", exec.closed.Load())
	}
}

func TestManagerStopsWhenParentContextCancelled(t *testing.T) {
	parentCtx, parentCancel := context.WithCancel(context.Background())
	exec := &fakeExecutor{}
	m := newManager(parentCtx, exec, nil)

	started := make(chan struct{})
	done := make(chan struct{})

	m.listenFunc = func(ctx context.Context, _ string, _ queue.MessageProcessor) {
		close(started)
		<-ctx.Done()
	}

	go func() {
		defer close(done)
		m.ListenForCommands()
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for listener to start")
	}

	// Simulate SIGINT/SIGTERM cancelling the parent context.
	parentCancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ListenForCommands did not stop when parent context was cancelled")
	}

	m.Shutdown()
	if exec.closed.Load() != 1 {
		t.Fatalf("executor Close() called %d times, want 1", exec.closed.Load())
	}
}

func TestManagerListenForCommandsContextStopsOnExternalCancel(t *testing.T) {
	m := newManager(context.Background(), &fakeExecutor{}, nil)
	defer m.Shutdown()

	listenCtx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan struct{})

	m.listenFunc = func(ctx context.Context, _ string, _ queue.MessageProcessor) {
		close(started)
		<-ctx.Done()
	}

	go func() {
		defer close(done)
		m.ListenForCommandsContext(listenCtx)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for listener to start")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ListenForCommandsContext did not stop when external context was cancelled")
	}
}

func TestManagerShutdownIsIdempotentUnderConcurrency(t *testing.T) {
	exec := &fakeExecutor{}
	m := newManager(context.Background(), exec, nil)

	started := make(chan struct{})
	m.listenFunc = func(ctx context.Context, _ string, _ queue.MessageProcessor) {
		close(started)
		<-ctx.Done()
	}

	go m.ListenForCommands()
	<-started

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.Shutdown()
		}()
	}
	wg.Wait()

	if exec.closed.Load() != 1 {
		t.Fatalf("executor Close() called %d times, want 1", exec.closed.Load())
	}
}

func TestManagerListenAfterShutdownIsNoOp(t *testing.T) {
	m := newManager(context.Background(), &fakeExecutor{}, nil)
	called := atomic.Bool{}
	m.listenFunc = func(_ context.Context, _ string, _ queue.MessageProcessor) {
		called.Store(true)
	}

	m.Shutdown()
	m.ListenForCommands()

	if called.Load() {
		t.Fatal("ListenForCommands should not start a listener after Shutdown")
	}
}

func TestManagerShutdownTimeoutDoesNotHang(t *testing.T) {
	m := newManager(context.Background(), &fakeExecutor{}, nil)
	m.shutdownTimeout = 50 * time.Millisecond

	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	m.listenFunc = func(_ context.Context, _ string, _ queue.MessageProcessor) {
		close(started)
		<-release
	}

	go m.ListenForCommands()
	<-started

	start := time.Now()
	m.Shutdown()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Shutdown hung for %v, expected prompt return after shutdownTimeout", elapsed)
	}
}

func mustMarshalCommand(t *testing.T, cmd Command) string {
	t.Helper()
	payload, err := json.Marshal(cmd)
	if err != nil {
		t.Fatalf("failed to marshal command: %v", err)
	}
	return string(payload)
}

func TestManagerHandleCommand(t *testing.T) {
	t.Run("empty command sends connection confirmation", func(t *testing.T) {
		exec := &fakeExecutor{}
		m := newManager(context.Background(), exec, nil)
		defer m.Shutdown()

		var sentQueue, sentBody string
		m.sendFunc = func(qName, message string) error {
			sentQueue = qName
			sentBody = message
			return nil
		}

		m.handleCommand(mustMarshalCommand(t, Command{Command: "", ResponseQueue: "resp-1"}))

		if sentQueue != "resp-1" || sentBody != "Connected" {
			t.Fatalf("sent (%q, %q), want (%q, %q)", sentQueue, sentBody, "resp-1", "Connected")
		}
		if exec.lastCommand() != "" {
			t.Fatalf("executor should not run for connection test, got %q", exec.lastCommand())
		}
	})

	t.Run("invalid JSON is ignored safely", func(t *testing.T) {
		exec := &fakeExecutor{}
		m := newManager(context.Background(), exec, nil)
		defer m.Shutdown()

		sendCalled := false
		m.sendFunc = func(_, _ string) error {
			sendCalled = true
			return nil
		}

		m.handleCommand("{not-json")

		if sendCalled {
			t.Fatal("should not send response for invalid JSON")
		}
		if exec.lastCommand() != "" {
			t.Fatal("should not execute command for invalid JSON")
		}
	})

	t.Run("executes assignment command and sends response", func(t *testing.T) {
		exec := &fakeExecutor{output: "2\n"}
		m := newManager(context.Background(), exec, nil)
		defer m.Shutdown()

		var sentQueue, sentBody string
		m.sendFunc = func(qName, message string) error {
			sentQueue = qName
			sentBody = message
			return nil
		}

		m.handleCommand(mustMarshalCommand(t, Command{
			Command:       "$x = 1; $x + 1",
			UserID:        "u1",
			ResponseQueue: "resp-2",
		}))

		if exec.lastCommand() != "$x = 1; $x + 1" {
			t.Fatalf("executed command = %q, want %q", exec.lastCommand(), "$x = 1; $x + 1")
		}
		if sentQueue != "resp-2" || sentBody != "2\n" {
			t.Fatalf("sent (%q, %q), want (%q, %q)", sentQueue, sentBody, "resp-2", "2\n")
		}
	})

	t.Run("formats Get- commands unless already formatted", func(t *testing.T) {
		exec := &fakeExecutor{output: "table\n"}
		m := newManager(context.Background(), exec, nil)
		defer m.Shutdown()
		m.sendFunc = func(_, _ string) error { return nil }

		m.handleCommand(mustMarshalCommand(t, Command{Command: "Get-Process", ResponseQueue: "resp-3"}))

		want := "Get-Process | Format-Table -AutoSize | Out-String -Width 120"
		if exec.lastCommand() != want {
			t.Fatalf("executed command = %q, want %q", exec.lastCommand(), want)
		}

		m.handleCommand(mustMarshalCommand(t, Command{Command: "Get-Process | Format-Table", ResponseQueue: "resp-3"}))
		if exec.lastCommand() != "Get-Process | Format-Table" {
			t.Fatalf("already-formatted command was modified: %q", exec.lastCommand())
		}
	})

	t.Run("returns error message when execution fails", func(t *testing.T) {
		exec := &fakeExecutor{output: "bad syntax", err: errors.New("exit status 1")}
		m := newManager(context.Background(), exec, nil)
		defer m.Shutdown()

		var sentBody string
		m.sendFunc = func(_, message string) error {
			sentBody = message
			return nil
		}

		m.handleCommand(mustMarshalCommand(t, Command{Command: "Broken-Cmd", ResponseQueue: "resp-4"}))

		if !strings.Contains(sentBody, "Error executing command") || !strings.Contains(sentBody, "bad syntax") {
			t.Fatalf("error response = %q, want error prefix and stderr output", sentBody)
		}
	})

	t.Run("handles nil executor cleanly", func(t *testing.T) {
		m := newManager(context.Background(), nil, nil)
		defer m.Shutdown()

		var sentBody string
		m.sendFunc = func(_, message string) error {
			sentBody = message
			return nil
		}

		m.handleCommand(mustMarshalCommand(t, Command{Command: "Get-Date", ResponseQueue: "resp-5"}))

		if sentBody != "Error: PowerShell session not initialized" {
			t.Fatalf("response = %q, want %q", sentBody, "Error: PowerShell session not initialized")
		}
	})
}
