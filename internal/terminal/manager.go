package terminal

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/SiriusScan/go-api/sirius/queue"
)

const defaultShutdownTimeout = 5 * time.Second

type commandExecutor interface {
	ExecuteContext(ctx context.Context, command string) (string, error)
	Close() error
}

type Command struct {
	Command       string `json:"command"`
	UserID        string `json:"userId"`
	Timestamp     string `json:"timestamp"`
	ResponseQueue string `json:"responseQueue"`
}

type Manager struct {
	ctx             context.Context
	cancel          context.CancelFunc
	ps              commandExecutor
	mu              sync.Mutex     // Protects PowerShell instance
	logger          *LoggingClient // Centralized logging client
	listenFunc      func(ctx context.Context, qName string, messageProcessor queue.MessageProcessor)
	sendFunc        func(qName string, message string) error
	shutdownTimeout time.Duration

	stateMu      sync.Mutex
	closed       bool
	listenerWg   sync.WaitGroup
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
		listenFunc:      queue.ListenWithRetry,
		sendFunc:        queue.Send,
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

func (m *Manager) handleCommand(msg string) {
	var cmd Command
	if err := json.Unmarshal([]byte(msg), &cmd); err != nil {
		slog.Error("failed to parse command")
		m.logger.LogTerminalError("PARSE_ERROR", "Failed to parse command message")
		return
	}

	send := m.sendFunc
	if send == nil {
		send = queue.Send
	}

	// Skip empty commands (used for connection test)
	if cmd.Command == "" {
		if cmd.ResponseQueue != "" {
			if err := send(cmd.ResponseQueue, "Connected"); err != nil {
				slog.Warn("failed to send connection confirmation")
				m.logger.LogQueueOperation("send_connection_confirmation", false, nil)
			} else {
				m.logger.LogQueueOperation("send_connection_confirmation", true, nil)
			}
		}
		return
	}

	m.logger.LogTerminalEvent("command_received", "Command received", map[string]interface{}{
		"user_id": cmd.UserID,
	})

	response := m.executeCommand(cmd)

	if cmd.ResponseQueue != "" {
		if err := send(cmd.ResponseQueue, response); err != nil {
			slog.Warn("failed to send response")
			m.logger.LogQueueOperation("send_response", false, map[string]interface{}{
				"user_id": cmd.UserID,
			})
		} else {
			m.logger.LogQueueOperation("send_response", true, map[string]interface{}{
				"user_id":         cmd.UserID,
				"response_length": len(response),
			})
		}
	}
}

func (m *Manager) executeCommand(cmd Command) string {
	m.mu.Lock()
	defer m.mu.Unlock()

	startTime := time.Now()

	if m.ps == nil {
		errorMsg := "Error: PowerShell session not initialized"
		m.logger.LogTerminalError("POWERSHELL_NOT_INITIALIZED", "PowerShell session not initialized")
		return errorMsg
	}

	// Format table output commands
	command := cmd.Command
	if strings.HasPrefix(command, "Get-") || strings.Contains(command, "| Format-Table") {
		if !strings.Contains(command, "| Format-Table") && !strings.Contains(command, "|ft") {
			command += " | Format-Table -AutoSize | Out-String -Width 120"
		}
	}

	output, err := m.ps.ExecuteContext(m.ctx, command)
	duration := time.Since(startTime)

	if err != nil {
		slog.Warn("failed to execute command")
		response := fmt.Sprintf("Error executing command: %v: %s", err, output)
		m.logger.LogCommandExecution(cmd.UserID, duration, false, len(output), command != cmd.Command)
		return response
	}

	m.logger.LogCommandExecution(cmd.UserID, duration, true, len(output), command != cmd.Command)

	return output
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

		if m.cancel != nil {
			m.cancel()
		}

		m.waitForListeners(m.shutdownTimeout)

		m.mu.Lock()
		ps := m.ps
		m.mu.Unlock()
		if ps != nil {
			if err := ps.Close(); err != nil {
				slog.Warn("failed to close PowerShell session", "error", err)
			}
		}
	})
}

func (m *Manager) waitForListeners(timeout time.Duration) {
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}

	done := make(chan struct{})
	go func() {
		m.listenerWg.Wait()
		close(done)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		slog.Warn("timed out waiting for command listener to stop", "timeout", timeout)
	}
}
