package terminal

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sentMessage is one reply captured from either publisher.
type sentMessage struct {
	queue         string
	correlationID string
	body          string
	declared      bool // true: legacy sendFunc (declare + publish)
}

type recorder struct {
	mu   sync.Mutex
	msgs []sentMessage
	ch   chan sentMessage
}

func newRecorder() *recorder {
	return &recorder{ch: make(chan sentMessage, 64)}
}

func (r *recorder) add(msg sentMessage) {
	r.mu.Lock()
	r.msgs = append(r.msgs, msg)
	r.mu.Unlock()
	r.ch <- msg
}

func (r *recorder) all() []sentMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sentMessage(nil), r.msgs...)
}

func (r *recorder) wait(t *testing.T, timeout time.Duration) sentMessage {
	t.Helper()
	select {
	case msg := <-r.ch:
		return msg
	case <-time.After(timeout):
		t.Fatal("timed out waiting for a reply")
		return sentMessage{}
	}
}

// newTestManager returns a manager whose publishers record into rec.
func newTestManager(t *testing.T, exec commandExecutor) (*Manager, *recorder) {
	t.Helper()
	m := newManager(context.Background(), exec, nil)
	rec := newRecorder()
	m.sendFunc = func(qName, message string) error {
		rec.add(sentMessage{queue: qName, body: message, declared: true})
		return nil
	}
	m.replyFunc = func(qName, correlationID, message string) error {
		rec.add(sentMessage{queue: qName, correlationID: correlationID, body: message})
		return nil
	}
	t.Cleanup(m.Shutdown)
	return m, rec
}

func marshalRequest(t *testing.T, fields map[string]interface{}) string {
	t.Helper()
	payload, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	return string(payload)
}

func v2Request(command, requestID string, extra map[string]interface{}) map[string]interface{} {
	req := map[string]interface{}{
		"command":       command,
		"userId":        "u1",
		"timestamp":     time.Now().UTC().Format(time.RFC3339),
		"responseQueue": "terminal_response." + requestID,
		"protocol":      2,
		"requestId":     requestID,
	}
	for k, v := range extra {
		req[k] = v
	}
	return req
}

func legacyRequest(command, responseQueue string) map[string]interface{} {
	return map[string]interface{}{
		"command":       command,
		"userId":        "u1",
		"timestamp":     time.Now().UTC().Format(time.RFC3339),
		"responseQueue": responseQueue,
	}
}

// decodeReply decodes a v2 reply and checks it has exactly the contract keys.
func decodeReply(t *testing.T, body string) Reply {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatalf("reply is not a JSON object: %v: %s", err, body)
	}
	want := []string{"protocol", "requestId", "status", "exitCode", "output", "truncated", "durationMs"}
	if len(raw) != len(want) {
		t.Fatalf("reply keys = %d, want %d: %s", len(raw), len(want), body)
	}
	for _, k := range want {
		if _, ok := raw[k]; !ok {
			t.Fatalf("reply is missing %q: %s", k, body)
		}
	}
	var reply Reply
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	return reply
}

func TestV2ReplyEnvelope(t *testing.T) {
	cases := []struct {
		name       string
		result     ExecResult
		status     string
		exitCode   *int
		output     string
		truncated  bool
		durationMs int64
	}{
		{
			name:       "completed",
			result:     ExecResult{Output: "hello", ExitCode: intPtr(0), Duration: 1500 * time.Millisecond},
			status:     StatusCompleted,
			exitCode:   intPtr(0),
			output:     "hello",
			durationMs: 1500,
		},
		{
			name:     "failed keeps output and exit code",
			result:   ExecResult{Output: "== https\ncurl: (35) OpenSSL SSL_connect: Connection reset by peer", ExitCode: intPtr(35)},
			status:   StatusFailed,
			exitCode: intPtr(35),
			output:   "== https\ncurl: (35) OpenSSL SSL_connect: Connection reset by peer",
		},
		{
			name:     "parse error is failed with exit code 2",
			result:   ExecResult{Output: "ParseError: Missing closing '}'", ExitCode: intPtr(2)},
			status:   StatusFailed,
			exitCode: intPtr(2),
			output:   "ParseError: Missing closing '}'",
		},
		{
			name:   "timeout has null exit code and partial output",
			result: ExecResult{Output: "before", TimedOut: true, Duration: 2 * time.Second},
			status: StatusTimeout, output: "before", durationMs: 2000,
		},
		{
			name:   "engine error",
			result: ExecResult{Output: "failed to start PowerShell: exec: not found", Err: fmt.Errorf("failed to start PowerShell")},
			status: StatusError, output: "failed to start PowerShell: exec: not found",
		},
		{
			name:   "shutdown abort is error",
			result: ExecResult{Output: "partial", Canceled: true},
			status: StatusError, output: "partial\n" + shutdownMessage,
		},
		{
			name:      "truncated flag",
			result:    ExecResult{Output: "x" + outputTruncatedMarker, Truncated: true, ExitCode: intPtr(0)},
			status:    StatusCompleted,
			exitCode:  intPtr(0),
			output:    "x" + outputTruncatedMarker,
			truncated: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := tc.result
			exec := &fakeExecutor{fn: func(context.Context, string, time.Duration) ExecResult { return res }}
			m, rec := newTestManager(t, exec)

			m.handleCommand(marshalRequest(t, v2Request("Get-Date; curl -sSk https://x", "req-42", nil)))

			msgs := rec.all()
			if len(msgs) != 1 {
				t.Fatalf("replies = %d, want 1", len(msgs))
			}
			msg := msgs[0]
			if msg.declared {
				t.Fatal("v2 reply must be published without declaring the reply queue")
			}
			if msg.queue != "terminal_response.req-42" || msg.correlationID != "req-42" {
				t.Fatalf("reply routed to (%q, %q)", msg.queue, msg.correlationID)
			}
			reply := decodeReply(t, msg.body)
			if reply.Protocol != 2 || reply.RequestID != "req-42" {
				t.Fatalf("protocol/requestId = (%d, %q)", reply.Protocol, reply.RequestID)
			}
			if reply.Status != tc.status || reply.Output != tc.output || reply.Truncated != tc.truncated || reply.DurationMs != tc.durationMs {
				t.Fatalf("reply = %+v, want status=%q output=%q truncated=%v durationMs=%d", reply, tc.status, tc.output, tc.truncated, tc.durationMs)
			}
			if (reply.ExitCode == nil) != (tc.exitCode == nil) || (reply.ExitCode != nil && *reply.ExitCode != *tc.exitCode) {
				t.Fatalf("exitCode = %v, want %v", reply.ExitCode, tc.exitCode)
			}
			if tc.exitCode == nil && !strings.Contains(msg.body, `"exitCode":null`) {
				t.Fatalf("exitCode must be JSON null: %s", msg.body)
			}
			if strings.Contains(reply.Output, "[exit code") || strings.Contains(reply.Output, "[timed out") {
				t.Fatalf("v2 output must not carry a status trailer: %q", reply.Output)
			}
			if exec.lastCommand() != "Get-Date; curl -sSk https://x" {
				t.Fatalf("command was modified: %q", exec.lastCommand())
			}
		})
	}
}

func TestLegacyReplyTrailers(t *testing.T) {
	cases := []struct {
		name   string
		result ExecResult
		want   string
	}{
		{"completed", ExecResult{Output: "a\nb", ExitCode: intPtr(0)}, "a\nb\n"},
		{"completed empty", ExecResult{ExitCode: intPtr(0)}, "\n"},
		{"failed", ExecResult{Output: "curl: (35) reset", ExitCode: intPtr(35)}, "curl: (35) reset\n[exit code 35]\n"},
		{"failed empty", ExecResult{ExitCode: intPtr(7)}, "[exit code 7]\n"},
		{"timeout", ExecResult{Output: "before", TimedOut: true}, "before\n[timed out after 120s; output above is partial]\n"},
		{"error", ExecResult{Output: "failed to start PowerShell: boom", Err: fmt.Errorf("boom")}, "Error executing command: failed to start PowerShell: boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := tc.result
			exec := &fakeExecutor{fn: func(context.Context, string, time.Duration) ExecResult { return res }}
			m, rec := newTestManager(t, exec)

			m.handleCommand(marshalRequest(t, legacyRequest("Get-Process", "terminal_response")))

			msgs := rec.all()
			if len(msgs) != 1 {
				t.Fatalf("replies = %d, want 1", len(msgs))
			}
			if !msgs[0].declared || msgs[0].queue != "terminal_response" {
				t.Fatalf("legacy reply must declare and publish to terminal_response, got %+v", msgs[0])
			}
			if msgs[0].body != tc.want {
				t.Fatalf("legacy body = %q, want %q", msgs[0].body, tc.want)
			}
			if exec.lastCommand() != "Get-Process" {
				t.Fatalf("legacy command was modified (Get- heuristic must be gone): %q", exec.lastCommand())
			}
		})
	}
}

func TestLegacyExpiredTrailer(t *testing.T) {
	exec := &fakeExecutor{}
	m, rec := newTestManager(t, exec)
	req := legacyRequest("Get-Date", "terminal_response")
	req["startBy"] = time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)
	m.handleCommand(marshalRequest(t, req))

	msgs := rec.all()
	if len(msgs) != 1 || msgs[0].body != "[not run: the request expired before the engine started it]\n" {
		t.Fatalf("replies = %+v", msgs)
	}
	if exec.calls() != 0 {
		t.Fatal("expired request must not run")
	}
}

func TestConnectionTest(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		exec := &fakeExecutor{}
		m, rec := newTestManager(t, exec)
		m.handleCommand(marshalRequest(t, legacyRequest("", "resp-1")))
		msgs := rec.all()
		if len(msgs) != 1 || msgs[0].queue != "resp-1" || msgs[0].body != "Connected" || !msgs[0].declared {
			t.Fatalf("replies = %+v", msgs)
		}
		if exec.calls() != 0 {
			t.Fatal("connection test must not execute")
		}
	})
	t.Run("v2", func(t *testing.T) {
		exec := &fakeExecutor{}
		m, rec := newTestManager(t, exec)
		m.handleCommand(marshalRequest(t, v2Request("", "conn-1", nil)))
		msgs := rec.all()
		if len(msgs) != 1 || msgs[0].declared {
			t.Fatalf("replies = %+v", msgs)
		}
		reply := decodeReply(t, msgs[0].body)
		if reply.Status != StatusCompleted || reply.RequestID != "conn-1" || reply.Output != "Connected" {
			t.Fatalf("reply = %+v", reply)
		}
		if exec.calls() != 0 {
			t.Fatal("connection test must not execute")
		}
	})
	t.Run("no response queue", func(t *testing.T) {
		m, rec := newTestManager(t, &fakeExecutor{})
		m.handleCommand(marshalRequest(t, legacyRequest("", "")))
		if len(rec.all()) != 0 {
			t.Fatal("no reply expected without a response queue")
		}
	})
}

func TestInvalidJSONIsIgnored(t *testing.T) {
	exec := &fakeExecutor{}
	m, rec := newTestManager(t, exec)
	m.handleCommand("{not-json")
	if len(rec.all()) != 0 || exec.calls() != 0 {
		t.Fatal("invalid JSON must neither run nor reply")
	}
}

func TestNoReplyWithoutResponseQueue(t *testing.T) {
	exec := &fakeExecutor{output: "x"}
	m, rec := newTestManager(t, exec)
	m.handleCommand(marshalRequest(t, legacyRequest("Get-Date", "")))
	if exec.calls() != 1 || len(rec.all()) != 0 {
		t.Fatalf("calls=%d replies=%d", exec.calls(), len(rec.all()))
	}
}

func TestNilExecutorRepliesError(t *testing.T) {
	m, rec := newTestManager(t, nil)
	m.handleCommand(marshalRequest(t, legacyRequest("Get-Date", "resp-5")))
	m.handleCommand(marshalRequest(t, v2Request("Get-Date", "nil-1", nil)))
	msgs := rec.all()
	if len(msgs) != 2 {
		t.Fatalf("replies = %d", len(msgs))
	}
	if msgs[0].body != "Error executing command: PowerShell session not initialized" {
		t.Fatalf("legacy body = %q", msgs[0].body)
	}
	if reply := decodeReply(t, msgs[1].body); reply.Status != StatusError || reply.ExitCode != nil {
		t.Fatalf("v2 reply = %+v", reply)
	}
}

func TestTimeoutSeconds(t *testing.T) {
	cases := []struct {
		name  string
		value interface{}
		want  time.Duration
	}{
		{"absent defaults to 120", nil, 120 * time.Second},
		{"in range", 30, 30 * time.Second},
		{"zero clamps to 1", 0, time.Second},
		{"negative clamps to 1", -5, time.Second},
		{"above max clamps to 900", 5000, 900 * time.Second},
		{"fraction rounds up", 2.5, 3 * time.Second},
		{"numeric string", "45", 45 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := &fakeExecutor{}
			m, rec := newTestManager(t, exec)
			extra := map[string]interface{}{}
			if tc.value != nil {
				extra["timeoutSeconds"] = tc.value
			}
			m.handleCommand(marshalRequest(t, v2Request("Get-Date", "t-1", extra)))
			if exec.lastTimeout() != tc.want {
				t.Fatalf("timeout = %v, want %v", exec.lastTimeout(), tc.want)
			}
			if len(rec.all()) != 1 {
				t.Fatal("expected one reply")
			}
		})
	}

	t.Run("legacy gets the default timeout", func(t *testing.T) {
		exec := &fakeExecutor{}
		m, _ := newTestManager(t, exec)
		m.handleCommand(marshalRequest(t, legacyRequest("Get-Date", "terminal_response")))
		if exec.lastTimeout() != 120*time.Second {
			t.Fatalf("timeout = %v", exec.lastTimeout())
		}
	})

	t.Run("timeout status trailer uses the applied timeout", func(t *testing.T) {
		exec := &fakeExecutor{fn: func(context.Context, string, time.Duration) ExecResult {
			return ExecResult{Output: "partial", TimedOut: true}
		}}
		m, rec := newTestManager(t, exec)
		req := legacyRequest("sleep 30", "terminal_response")
		req["timeoutSeconds"] = 2
		m.handleCommand(marshalRequest(t, req))
		if got := rec.all()[0].body; got != "partial\n[timed out after 2s; output above is partial]\n" {
			t.Fatalf("body = %q", got)
		}
	})
}

func TestProtocolStringIsAccepted(t *testing.T) {
	exec := &fakeExecutor{output: "ok"}
	m, rec := newTestManager(t, exec)
	req := v2Request("Get-Date", "s-1", nil)
	req["protocol"] = "2"
	m.handleCommand(marshalRequest(t, req))
	msgs := rec.all()
	if len(msgs) != 1 || msgs[0].declared {
		t.Fatalf("replies = %+v", msgs)
	}
	decodeReply(t, msgs[0].body)
}

func TestUnknownProtocolIsLegacy(t *testing.T) {
	exec := &fakeExecutor{output: "ok"}
	m, rec := newTestManager(t, exec)
	req := v2Request("Get-Date", "p-1", nil)
	req["protocol"] = 1
	m.handleCommand(marshalRequest(t, req))
	msgs := rec.all()
	if len(msgs) != 1 || !msgs[0].declared || msgs[0].body != "ok\n" {
		t.Fatalf("replies = %+v", msgs)
	}
}

func TestStartByExpiry(t *testing.T) {
	t.Run("past startBy is expired without running", func(t *testing.T) {
		exec := &fakeExecutor{}
		m, rec := newTestManager(t, exec)
		m.handleCommand(marshalRequest(t, v2Request("Get-Date", "e-1", map[string]interface{}{
			"startBy": time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano),
		})))
		reply := decodeReply(t, rec.all()[0].body)
		if reply.Status != StatusExpired || reply.ExitCode != nil || reply.Output != "" || reply.RequestID != "e-1" {
			t.Fatalf("reply = %+v", reply)
		}
		if exec.calls() != 0 {
			t.Fatal("expired request must not run")
		}
	})

	t.Run("future startBy runs", func(t *testing.T) {
		exec := &fakeExecutor{output: "ok"}
		m, rec := newTestManager(t, exec)
		m.handleCommand(marshalRequest(t, v2Request("Get-Date", "e-2", map[string]interface{}{
			// JavaScript Date.toISOString format.
			"startBy": time.Now().Add(90 * time.Second).UTC().Format("2006-01-02T15:04:05.000Z"),
		})))
		if reply := decodeReply(t, rec.all()[0].body); reply.Status != StatusCompleted {
			t.Fatalf("reply = %+v", reply)
		}
	})

	t.Run("expiry is checked when the engine dequeues (fake clock)", func(t *testing.T) {
		exec := &fakeExecutor{}
		m, rec := newTestManager(t, exec)
		startBy := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
		m.now = func() time.Time { return startBy.Add(time.Millisecond) }
		m.handleCommand(marshalRequest(t, v2Request("Get-Date", "e-3", map[string]interface{}{
			"startBy": startBy.Format(time.RFC3339),
		})))
		if reply := decodeReply(t, rec.all()[0].body); reply.Status != StatusExpired {
			t.Fatalf("reply = %+v", reply)
		}
		if exec.calls() != 0 {
			t.Fatal("expired request must not run")
		}
	})

	t.Run("invalid startBy is an error", func(t *testing.T) {
		exec := &fakeExecutor{}
		m, rec := newTestManager(t, exec)
		m.handleCommand(marshalRequest(t, v2Request("Get-Date", "e-4", map[string]interface{}{"startBy": "tomorrow"})))
		reply := decodeReply(t, rec.all()[0].body)
		if reply.Status != StatusError || !strings.Contains(reply.Output, "startBy") {
			t.Fatalf("reply = %+v", reply)
		}
		if exec.calls() != 0 {
			t.Fatal("invalid request must not run")
		}
	})

	t.Run("expires while waiting for a slot", func(t *testing.T) {
		release := make(chan struct{})
		exec := &fakeExecutor{fn: func(context.Context, string, time.Duration) ExecResult {
			<-release
			return ExecResult{ExitCode: intPtr(0)}
		}}
		m, rec := newTestManager(t, exec)
		for i := 0; i < maxConcurrentCommands; i++ {
			go m.handleCommand(marshalRequest(t, v2Request("block", fmt.Sprintf("busy-%d", i), nil)))
		}
		waitFor(t, func() bool { return exec.calls() == maxConcurrentCommands })

		start := time.Now()
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.handleCommand(marshalRequest(t, v2Request("late", "late-1", map[string]interface{}{
				"startBy": time.Now().Add(150 * time.Millisecond).UTC().Format(time.RFC3339Nano),
			})))
		}()
		msg := rec.wait(t, 3*time.Second)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("expiry took %v", elapsed)
		}
		reply := decodeReply(t, msg.body)
		if reply.RequestID != "late-1" || reply.Status != StatusExpired {
			t.Fatalf("reply = %+v", reply)
		}
		<-done
		close(release)
		for i := 0; i < maxConcurrentCommands; i++ {
			rec.wait(t, 3*time.Second)
		}
		if exec.calls() != maxConcurrentCommands {
			t.Fatalf("calls = %d; the expired request must not run", exec.calls())
		}
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// concurrencyExecutor tracks the peak number of concurrent executions.
type concurrencyExecutor struct {
	running atomic.Int32
	peak    atomic.Int32
	calls   atomic.Int32
	hold    time.Duration
}

func (c *concurrencyExecutor) Execute(_ context.Context, command string, _ time.Duration) ExecResult {
	c.calls.Add(1)
	n := c.running.Add(1)
	for {
		p := c.peak.Load()
		if n <= p || c.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(c.hold)
	c.running.Add(-1)
	return ExecResult{Output: command, ExitCode: intPtr(0)}
}

func (c *concurrencyExecutor) Close() error { return nil }

func TestConcurrencyLimits(t *testing.T) {
	t.Run("v2 runs up to four at once", func(t *testing.T) {
		exec := &concurrencyExecutor{hold: 100 * time.Millisecond}
		m, rec := newTestManager(t, exec)
		const n = 10
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				m.handleCommand(marshalRequest(t, v2Request(fmt.Sprintf("cmd-%d", i), fmt.Sprintf("r-%d", i), nil)))
			}(i)
		}
		wg.Wait()
		if peak := exec.peak.Load(); peak != maxConcurrentCommands {
			t.Fatalf("peak concurrency = %d, want %d", peak, maxConcurrentCommands)
		}
		// Every reply echoes its own request and output.
		seen := map[string]bool{}
		for _, msg := range rec.all() {
			reply := decodeReply(t, msg.body)
			want := "cmd-" + strings.TrimPrefix(reply.RequestID, "r-")
			if reply.Output != want || msg.queue != "terminal_response."+reply.RequestID || msg.correlationID != reply.RequestID {
				t.Fatalf("reply %+v routed to %q mismatches its request", reply, msg.queue)
			}
			seen[reply.RequestID] = true
		}
		if len(seen) != n {
			t.Fatalf("distinct replies = %d, want %d", len(seen), n)
		}
	})

	t.Run("legacy runs one at a time", func(t *testing.T) {
		exec := &concurrencyExecutor{hold: 30 * time.Millisecond}
		m, rec := newTestManager(t, exec)
		var wg sync.WaitGroup
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				m.handleCommand(marshalRequest(t, legacyRequest("Get-Date", "terminal_response")))
			}()
		}
		wg.Wait()
		if peak := exec.peak.Load(); peak != 1 {
			t.Fatalf("legacy peak concurrency = %d, want 1", peak)
		}
		if len(rec.all()) != 5 {
			t.Fatalf("replies = %d", len(rec.all()))
		}
	})

	t.Run("legacy takes a slot alongside v2", func(t *testing.T) {
		exec := &concurrencyExecutor{hold: 80 * time.Millisecond}
		m, _ := newTestManager(t, exec)
		var wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			wg.Add(2)
			go func(i int) {
				defer wg.Done()
				m.handleCommand(marshalRequest(t, v2Request("v2", fmt.Sprintf("mix-%d", i), nil)))
			}(i)
			go func() {
				defer wg.Done()
				m.handleCommand(marshalRequest(t, legacyRequest("legacy", "terminal_response")))
			}()
		}
		wg.Wait()
		if peak := exec.peak.Load(); peak > maxConcurrentCommands {
			t.Fatalf("peak concurrency = %d exceeds %d", peak, maxConcurrentCommands)
		}
		if exec.calls.Load() != 12 {
			t.Fatalf("calls = %d", exec.calls.Load())
		}
	})
}

func TestShutdownAbortsRunningCommand(t *testing.T) {
	started := make(chan struct{})
	exec := &fakeExecutor{fn: func(ctx context.Context, _ string, _ time.Duration) ExecResult {
		close(started)
		<-ctx.Done()
		return ExecResult{Output: "partial", Canceled: true}
	}}
	m, rec := newTestManager(t, exec)
	go m.handleCommand(marshalRequest(t, v2Request("sleep 600", "sd-1", nil)))
	<-started
	m.Shutdown()

	// Shutdown waits for in-flight handlers, so the reply is already sent.
	msgs := rec.all()
	if len(msgs) != 1 {
		t.Fatalf("replies = %d, want 1 before Shutdown returns", len(msgs))
	}
	reply := decodeReply(t, msgs[0].body)
	if reply.Status != StatusError || !strings.Contains(reply.Output, shutdownMessage) || !strings.HasPrefix(reply.Output, "partial") {
		t.Fatalf("reply = %+v", reply)
	}
}

func TestShutdownAbortsQueuedCommand(t *testing.T) {
	exec := &fakeExecutor{fn: func(ctx context.Context, _ string, _ time.Duration) ExecResult {
		<-ctx.Done()
		return ExecResult{Canceled: true}
	}}
	m, rec := newTestManager(t, exec)
	for i := 0; i < maxConcurrentCommands; i++ {
		go m.handleCommand(marshalRequest(t, v2Request("block", fmt.Sprintf("q-%d", i), nil)))
	}
	waitFor(t, func() bool { return exec.calls() == maxConcurrentCommands })
	go m.handleCommand(marshalRequest(t, v2Request("queued", "queued-1", nil)))
	time.Sleep(50 * time.Millisecond)
	m.Shutdown()

	var queued *Reply
	for _, msg := range rec.all() {
		reply := decodeReply(t, msg.body)
		if reply.RequestID == "queued-1" {
			queued = &reply
		}
	}
	if queued == nil || queued.Status != StatusError || queued.Output != shutdownMessage {
		t.Fatalf("queued reply = %+v", queued)
	}
	if exec.calls() != maxConcurrentCommands {
		t.Fatal("queued command must not run after shutdown")
	}
}

func TestParseRequestDefaults(t *testing.T) {
	req, err := parseRequest(Command{Command: "x"})
	if err != nil || req.v2 || req.timeoutSeconds != defaultTimeoutSeconds || !req.startBy.IsZero() {
		t.Fatalf("parseRequest = %+v, %v", req, err)
	}
	req, err = parseRequest(Command{Command: "x", Protocol: "2", TimeoutSeconds: "900.0", StartBy: "2026-12-16T10:00:00+01:00"})
	if err != nil || !req.v2 || req.timeoutSeconds != 900 || req.startBy.IsZero() {
		t.Fatalf("parseRequest = %+v, %v", req, err)
	}
}
