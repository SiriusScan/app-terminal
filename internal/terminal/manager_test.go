package terminal

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SiriusScan/go-api/sirius/queue"
)

func intPtr(v int) *int { return &v }

// fakeExecutor records calls. By default it returns output with exit code 0;
// fn overrides the result.
type fakeExecutor struct {
	mu       sync.Mutex
	commands []string
	timeouts []time.Duration
	output   string
	fn       func(ctx context.Context, command string, timeout time.Duration) ExecResult
	closed   atomic.Int32
}

func (f *fakeExecutor) Execute(ctx context.Context, command string, timeout time.Duration) ExecResult {
	f.mu.Lock()
	f.commands = append(f.commands, command)
	f.timeouts = append(f.timeouts, timeout)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, command, timeout)
	}
	return ExecResult{Output: f.output, ExitCode: intPtr(0), Duration: 5 * time.Millisecond}
}

func (f *fakeExecutor) Close() error {
	f.closed.Add(1)
	return nil
}

func (f *fakeExecutor) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.commands)
}

func (f *fakeExecutor) lastCommand() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.commands) == 0 {
		return ""
	}
	return f.commands[len(f.commands)-1]
}

func (f *fakeExecutor) lastTimeout() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.timeouts) == 0 {
		return 0
	}
	return f.timeouts[len(f.timeouts)-1]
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
