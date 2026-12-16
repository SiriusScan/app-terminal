package terminal

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/SiriusScan/go-api/sirius/queue"
)

const (
	defaultShutdownTimeout = 5 * time.Second

	// ProtocolV2 is the request/reply envelope version described in README.md.
	ProtocolV2 = 2

	defaultTimeoutSeconds = 120
	minTimeoutSeconds     = 1
	maxTimeoutSeconds     = 900

	// maxConcurrentCommands bounds how many commands run at once.
	maxConcurrentCommands = 4

	StatusCompleted = "completed"
	StatusFailed    = "failed"
	StatusTimeout   = "timeout"
	StatusExpired   = "expired"
	StatusError     = "error"

	legacyErrorPrefix = "Error executing command: "
	shutdownMessage   = "command aborted: the terminal engine is shutting down"
)

type commandExecutor interface {
	Execute(ctx context.Context, command string, timeout time.Duration) ExecResult
	Close() error
}

// Command is a request on the "terminal" queue. Protocol, RequestID,
// TimeoutSeconds and StartBy are the optional protocol 2 fields.
type Command struct {
	Command        string      `json:"command"`
	UserID         string      `json:"userId"`
	Timestamp      string      `json:"timestamp"`
	ResponseQueue  string      `json:"responseQueue"`
	Protocol       json.Number `json:"protocol,omitempty"`
	RequestID      string      `json:"requestId,omitempty"`
	TimeoutSeconds json.Number `json:"timeoutSeconds,omitempty"`
	StartBy        string      `json:"startBy,omitempty"`
}

// Reply is the protocol 2 reply envelope.
type Reply struct {
	Protocol   int    `json:"protocol"`
	RequestID  string `json:"requestId"`
	Status     string `json:"status"`
	ExitCode   *int   `json:"exitCode"`
	Output     string `json:"output"`
	Truncated  bool   `json:"truncated"`
	DurationMs int64  `json:"durationMs"`
}

// request is a parsed Command.
type request struct {
	Command
	v2             bool
	timeoutSeconds int
	startBy        time.Time // zero when absent
}

// outcome is the protocol-independent result of handling a request.
type outcome struct {
	status    string
	exitCode  *int
	output    string
	truncated bool
	duration  time.Duration
}

type Manager struct {
	ctx      context.Context
	cancel   context.CancelFunc
	ps       commandExecutor
	logger   *LoggingClient // Centralized logging client
	sem      chan struct{}  // one slot per running command
	legacyMu sync.Mutex     // serializes legacy (protocol-less) requests

	listenFunc func(ctx context.Context, qName string, messageProcessor queue.MessageProcessor)
	// sendFunc declares the queue and publishes (legacy replies).
	sendFunc func(qName string, message string) error
	// replyFunc publishes to the default exchange without declaring the
	// queue (protocol 2 replies).
	replyFunc       func(qName string, correlationID string, message string) error
	now             func() time.Time
	shutdownTimeout time.Duration

	stateMu      sync.Mutex
	closed       bool
	listenerWg   sync.WaitGroup
	inflightWg   sync.WaitGroup
	shutdownOnce sync.Once
}

func newManager(parent context.Context, ps commandExecutor, logger *LoggingClient) *Manager {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	return &Manager{
		ctx:             ctx,
		cancel:          cancel,
		ps:              ps,
		logger:          logger,
		sem:             make(chan struct{}, maxConcurrentCommands),
		listenFunc:      queue.ListenWithRetry,
		sendFunc:        queue.Send,
		replyFunc:       publishReply,
		now:             time.Now,
		shutdownTimeout: defaultShutdownTimeout,
	}
}

func NewManager() (*Manager, error) {
	return NewManagerWithContext(context.Background())
}

func NewManagerWithContext(parent context.Context) (*Manager, error) {
	// Initialize logging client
	logger := NewLoggingClient()
	logger.LogServiceLifecycle("initializing", map[string]interface{}{
		"service": "sirius-terminal",
	})

	// Initialize PowerShell
	ps, err := NewPowerShell()
	if err != nil {
		logger.LogPowerShellInitialization(false, map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to initialize PowerShell: %w", err)
	}

	logger.LogPowerShellInitialization(true, map[string]interface{}{
		"powershell_available": true,
	})

	return newManager(parent, ps, logger), nil
}

// ListenForCommands listens on the "terminal" RabbitMQ queue with automatic
// reconnection until the manager's context is cancelled or Shutdown is called.
func (m *Manager) ListenForCommands() {
	m.ListenForCommandsContext(m.ctx)
}

// ListenForCommandsContext listens on the "terminal" RabbitMQ queue with
// automatic reconnection until either ctx or the manager's context is cancelled.
func (m *Manager) ListenForCommandsContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	m.stateMu.Lock()
	if m.closed || m.ctx.Err() != nil || ctx.Err() != nil {
		m.stateMu.Unlock()
		return
	}
	m.listenerWg.Add(1)
	m.stateMu.Unlock()
	defer m.listenerWg.Done()

	listenCtx, cancel := context.WithCancel(m.ctx)
	defer cancel()

	if ctx != m.ctx {
		stopWatch := context.AfterFunc(ctx, cancel)
		defer stopWatch()
	}

	slog.Info("starting command listener")
	m.logger.LogServiceLifecycle("listening_for_commands", map[string]interface{}{
		"queue_name": "terminal",
	})

	listen := m.listenFunc
	if listen == nil {
		listen = queue.ListenWithRetry
	}
	listen(listenCtx, "terminal", m.handleCommand)
}

// parseRequest validates a decoded Command and applies protocol defaults.
func parseRequest(cmd Command) (request, error) {
	req := request{Command: cmd, timeoutSeconds: defaultTimeoutSeconds}
	if p, err := cmd.Protocol.Int64(); err == nil && p == ProtocolV2 {
		req.v2 = true
	}
	if cmd.TimeoutSeconds != "" {
		if f, err := cmd.TimeoutSeconds.Float64(); err == nil && !math.IsNaN(f) {
			req.timeoutSeconds = clampTimeout(f)
		}
	}
	if s := strings.TrimSpace(cmd.StartBy); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return req, fmt.Errorf("invalid startBy %q: expected an ISO-8601 (RFC 3339) time", s)
		}
		req.startBy = t
	}
	return req, nil
}

func clampTimeout(seconds float64) int {
	switch {
	case seconds < minTimeoutSeconds:
		return minTimeoutSeconds
	case seconds > maxTimeoutSeconds:
		return maxTimeoutSeconds
	default:
		return int(math.Ceil(seconds))
	}
}

func (m *Manager) handleCommand(msg string) {
	// Track the handler so Shutdown can let it publish its reply. Messages
	// that arrive after Shutdown still run (and are aborted immediately).
	m.stateMu.Lock()
	tracked := !m.closed
	if tracked {
		m.inflightWg.Add(1)
	}
	m.stateMu.Unlock()
	if tracked {
		defer m.inflightWg.Done()
	}

	var cmd Command
	if err := json.Unmarshal([]byte(msg), &cmd); err != nil {
		slog.Error("failed to parse command")
		m.logger.LogTerminalError("PARSE_ERROR", "Failed to parse command message")
		return
	}

	req, parseErr := parseRequest(cmd)

	var out outcome
	switch {
	case parseErr != nil:
		out = outcome{status: StatusError, output: parseErr.Error()}
	case cmd.Command == "":
		// Empty command: connection test.
		if cmd.ResponseQueue == "" {
			return
		}
		body := "Connected"
		if req.v2 {
			zero := 0
			body = formatV2Reply(req, outcome{status: StatusCompleted, exitCode: &zero, output: "Connected"})
		}
		m.sendReply(req, body, "send_connection_confirmation")
		return
	default:
		m.logger.LogTerminalEvent("command_received", "Command received", map[string]interface{}{
			"user_id":    cmd.UserID,
			"request_id": cmd.RequestID,
			"protocol":   protocolLabel(req),
		})
		out = m.run(req)
		m.logger.LogCommandExecution(cmd.UserID, cmd.RequestID, out.status, out.exitCode, out.duration, len(out.output))
	}

	if cmd.ResponseQueue == "" {
		return
	}
	var body string
	if req.v2 {
		body = formatV2Reply(req, out)
	} else {
		body = formatLegacyReply(req, out)
	}
	m.sendReply(req, body, "send_response")
}

func protocolLabel(req request) string {
	if req.v2 {
		return "2"
	}
	return "legacy"
}

func (m *Manager) sendReply(req request, body string, operation string) {
	var err error
	if req.v2 {
		reply := m.replyFunc
		if reply == nil {
			reply = publishReply
		}
		err = reply(req.ResponseQueue, req.RequestID, body)
	} else {
		send := m.sendFunc
		if send == nil {
			send = queue.Send
		}
		err = send(req.ResponseQueue, body)
	}
	meta := map[string]interface{}{
		"user_id":         req.UserID,
		"request_id":      req.RequestID,
		"response_length": len(body),
	}
	if err != nil {
		slog.Warn("failed to send reply", "request_id", req.RequestID, "error", err)
		m.logger.LogQueueOperation(operation, false, meta)
		return
	}
	m.logger.LogQueueOperation(operation, true, meta)
}

// run waits for an execution slot and runs the request.
func (m *Manager) run(req request) outcome {
	if m.ps == nil {
		m.logger.LogTerminalError("POWERSHELL_NOT_INITIALIZED", "PowerShell session not initialized")
		return outcome{status: StatusError, output: "PowerShell session not initialized"}
	}

	now := m.clock()
	if !req.startBy.IsZero() && now.After(req.startBy) {
		return outcome{status: StatusExpired}
	}

	if !req.v2 {
		// Legacy requests run one at a time, as before.
		m.legacyMu.Lock()
		defer m.legacyMu.Unlock()
	}

	var expiry <-chan time.Time
	if !req.startBy.IsZero() {
		t := time.NewTimer(req.startBy.Sub(m.clock()))
		defer t.Stop()
		expiry = t.C
	}

	select {
	case m.sem <- struct{}{}:
	case <-expiry:
		return outcome{status: StatusExpired}
	case <-m.ctx.Done():
		return outcome{status: StatusError, output: shutdownMessage}
	}
	defer func() { <-m.sem }()

	if !req.startBy.IsZero() && m.clock().After(req.startBy) {
		return outcome{status: StatusExpired}
	}

	res := m.ps.Execute(m.ctx, req.Command.Command, time.Duration(req.timeoutSeconds)*time.Second)
	return outcomeFromResult(res)
}

func (m *Manager) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func outcomeFromResult(res ExecResult) outcome {
	out := outcome{output: res.Output, truncated: res.Truncated, duration: res.Duration}
	switch {
	case res.Err != nil:
		out.status = StatusError
		if out.output == "" {
			out.output = res.Err.Error()
		}
	case res.Canceled:
		out.status = StatusError
		out.output = joinLines(out.output, shutdownMessage)
	case res.TimedOut:
		out.status = StatusTimeout
	case res.ExitCode == nil:
		out.status = StatusError
		out.output = joinLines(out.output, "PowerShell exited without an exit code")
	case *res.ExitCode == 0:
		out.status = StatusCompleted
		out.exitCode = res.ExitCode
	default:
		out.status = StatusFailed
		out.exitCode = res.ExitCode
	}
	return out
}

func joinLines(text, line string) string {
	if text == "" {
		return line
	}
	return text + "\n" + line
}

func formatV2Reply(req request, out outcome) string {
	payload, err := json.Marshal(Reply{
		Protocol:   ProtocolV2,
		RequestID:  req.RequestID,
		Status:     out.status,
		ExitCode:   out.exitCode,
		Output:     out.output,
		Truncated:  out.truncated,
		DurationMs: out.duration.Milliseconds(),
	})
	if err != nil {
		// Reply holds only strings, ints and bools; Marshal cannot fail.
		return fmt.Sprintf(`{"protocol":2,"requestId":%q,"status":"error","exitCode":null,"output":"reply encoding failed","truncated":false,"durationMs":0}`, req.RequestID)
	}
	return string(payload)
}

// legacyTrailer is the status line appended for non-completed statuses. The
// error status has no trailer: its text carries the legacy error prefix.
func legacyTrailer(req request, out outcome) string {
	switch out.status {
	case StatusFailed:
		code := -1
		if out.exitCode != nil {
			code = *out.exitCode
		}
		return fmt.Sprintf("[exit code %d]", code)
	case StatusTimeout:
		return fmt.Sprintf("[timed out after %ds; output above is partial]", req.timeoutSeconds)
	case StatusExpired:
		return "[not run: the request expired before the engine started it]"
	default:
		return ""
	}
}

// formatLegacyReply renders the plain-text reply for callers that do not
// send a protocol.
func formatLegacyReply(req request, out outcome) string {
	if out.status == StatusError {
		return legacyErrorPrefix + out.output
	}
	text := out.output
	if trailer := legacyTrailer(req, out); trailer != "" {
		text = joinLines(text, trailer)
	}
	return text + "\n"
}

func (m *Manager) Shutdown() {
	m.shutdownOnce.Do(func() {
		slog.Info("shutting down terminal manager")
		m.logger.LogServiceLifecycle("shutting_down", map[string]interface{}{
			"service": "sirius-terminal",
		})

		m.stateMu.Lock()
		m.closed = true
		m.stateMu.Unlock()

		// Cancelling the context kills running process groups; handlers then
		// publish their (error) replies.
		if m.cancel != nil {
			m.cancel()
		}

		deadline := time.Now().Add(m.effectiveShutdownTimeout())
		waitGroupUntil(&m.listenerWg, time.Until(deadline), "command listener")
		waitGroupUntil(&m.inflightWg, time.Until(deadline), "in-flight commands")

		if m.ps != nil {
			if err := m.ps.Close(); err != nil {
				slog.Warn("failed to close PowerShell session", "error", err)
			}
		}
	})
}

func (m *Manager) effectiveShutdownTimeout() time.Duration {
	if m.shutdownTimeout <= 0 {
		return defaultShutdownTimeout
	}
	return m.shutdownTimeout
}

func waitGroupUntil(wg *sync.WaitGroup, timeout time.Duration, what string) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	if timeout <= 0 {
		timeout = time.Millisecond
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		slog.Warn("timed out waiting during shutdown", "waiting_for", what)
	}
}
