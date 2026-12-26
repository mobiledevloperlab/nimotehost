// SPDX-License-Identifier: Apache-2.0
package host

import (
	"errors"
	"fmt"
	"os/exec"
	"time"
)

// Startup can include plugin discovery, authentication checks and model catalogs.
// Keep every enclosing transport deadline longer than this cold-start budget.
const agentStartupTimeout = 45 * time.Second
const agentCreateRPCTimeout = 60 * time.Second
const agentCreateResponseTimeout = 65 * time.Second

var errProbeCanceled = errors.New("agent probe was canceled by the user")

func (a *structuredAgent) completeStartup(err error) {
	a.startupOnce.Do(func() { a.startup <- err })
}

// Auto mode probes a live stable-protocol handshake before a prompt is accepted.
// This wrapper never holds the manager lock while waiting for the agent, so an
// upgrade-incompatible CLI cannot freeze other terminals. No user turn is sent
// during probing, and running turns are never retried through another adapter.
func (m *Manager) Start(req StartRequest) (Session, error) {
	if req.Attach != nil {
		connection := *req.Attach
		req.Attach = &connection
	}
	return runOnce(m, req.RequestID, "session.start", req, func() (Session, error) {
		if req.Resume != nil {
			check := req
			if check.Interaction == "auto" {
				check.Interaction = "structured"
			}
			if err := resolveCommand(&check); err != nil {
				return Session{}, err
			}
			m.resumeMu.Lock()
			defer m.resumeMu.Unlock()
			if existing, ok, err := m.resumeExisting(req); err != nil || ok {
				return existing, err
			}
		}
		prepared, err := m.prepareWorktree(req)
		if err != nil {
			return Session{}, err
		}
		return m.startRequest(prepared)
	})
}

// Returning an ID before the Agent has acknowledged it can falsely report
// success on CLIs that only support new sessions.
func (req StartRequest) waitsForAgent() bool {
	return req.Kind == "agent" && (req.Interaction == "auto" ||
		(req.Interaction == "structured" && req.Resume != nil && negotiatedACPHistory(req.Agent)))
}

func (m *Manager) startRequest(req StartRequest) (Session, error) {
	if req.Interaction == "auto" {
		return m.startAuto(req, agentStartupTimeout)
	}
	if req.waitsForAgent() {
		return m.startAndWait(req, agentStartupTimeout)
	}
	return m.start(req)
}
func (m *Manager) startAuto(req StartRequest, timeout time.Duration) (Session, error) {
	if req.ExecutionPolicy != "" && req.ExecutionPolicy != "confirm" {
		return Session{}, errors.New("execution policies require explicit structured interaction; terminal fallback is not supported")
	}
	if req.Kind != "agent" || !supportsStructuredAgent(req.Agent) || len(req.Args) != 0 {
		return Session{}, errors.New("auto interaction requires a supported agent without CLI arguments")
	}
	if !structuredAgentSupported {
		if agentTerminalExecutable(req.Agent) == "" {
			return Session{}, errors.New("agent requires structured interaction on a supported platform")
		}
		req.Interaction = "terminal"
		return m.start(req)
	}
	req.Interaction = "structured"
	return m.startAndWait(req, timeout)
}

// Only auto starts may fall back to a terminal. Exact resumes return an error
// after cleanup if the provider cannot acknowledge the requested thread.
func (m *Manager) startAndWait(req StartRequest, timeout time.Duration) (Session, error) {
	record, err := m.start(req)
	if errors.Is(err, errResourceLimit) || (err != nil && (m.nativeConstraints() || req.Identity != nil)) {
		return Session{}, err
	}
	if err == nil {
		m.mu.Lock()
		item := m.sessions[record.ID]
		m.mu.Unlock()
		if item == nil {
			return Session{}, errors.New("agent startup session no longer exists")
		}
		timer := time.NewTimer(timeout)
		select {
		case err = <-item.agent.startup:
		case <-item.done:
			err = errors.New("agent protocol process exited during initialization")
		case <-timer.C:
			// A ready result may already be queued when both select cases wake.
			select {
			case err = <-item.agent.startup:
			default:
				err = fmt.Errorf("agent protocol initialization timed out after %s", timeout)
			}
		}
		timer.Stop()
		if err == nil {
			return record, nil
		}
		// An explicit cancellation during probing must never launch a new CLI.
		m.mu.Lock()
		canceled := item.userCanceled
		closed := m.closed
		resourceErr := item.resourceError
		m.mu.Unlock()
		if canceled {
			return m.Get(record.ID)
		}
		if closed {
			return Session{}, errors.New("Host stopped during agent initialization")
		}
		// Resource enforcement is not evidence of protocol incompatibility.
		// Never launch a fallback process after an enforced timeout/disk failure.
		if resourceErr != nil || item.output.failure() != nil || m.nativeConstraints() || req.Identity != nil {
			// Preserve a failed outcome. cancel() would incorrectly relabel this
			// as a user/probe cancellation while the wait worker is still settling.
			m.mu.Lock()
			if resourceErr == nil {
				resourceErr = fmt.Errorf("agent initialization failed under execution constraints: %w", err)
			}
			if item.process != nil {
				item.resourceError = resourceErr
				if stopErr := item.process.Kill(); stopErr != nil {
					m.mu.Unlock()
					return Session{}, stopErr
				}
			}
			m.mu.Unlock()
			<-item.done
			return Session{}, resourceErr
		}
		// Wait for complete process/pipe shutdown before starting the terminal.
		if stopErr := m.cancel(record.ID, false); stopErr != nil {
			return Session{}, fmt.Errorf("stop incompatible agent process: %w", stopErr)
		}
		<-item.done
		if deleteErr := m.delete(record.ID, true); deleteErr != nil {
			if errors.Is(deleteErr, errProbeCanceled) {
				return m.Get(record.ID)
			}
			return Session{}, deleteErr
		}
	}
	if req.Resume != nil {
		// Never fall back to a fresh terminal conversation when the requested
		// native conversation could not be resumed.
		return Session{}, fmt.Errorf("native conversation resume failed: %w", err)
	}
	if agentTerminalExecutable(req.Agent) == "" {
		return Session{}, fmt.Errorf("agent structured interface unavailable without terminal fallback: %w", err)
	}
	req.Interaction = "terminal"
	reason := err.Error()
	if len(reason) > 512 {
		reason = reason[:512]
	}
	req.fallbackReason = req.Agent + " structured interface unavailable; using terminal: " + reason
	return m.start(req)
}

// Resolve maintained adapters at session creation, never with npx/latest or
// automatic installation. Upgrades are checked by the live ACP handshake.
func configureStructuredCommand(cmd *exec.Cmd, a *structuredAgent) error {
	if a.attachment != nil {
		return errors.New("external attachments require a non-owning transport")
	}
	adapter, ok := lookupAgentAdapter(a.provider)
	if !ok {
		return errors.New("unknown Agent adapter")
	}
	if a.isolated {
		if native, ok := adapter.(cliAgentAdapter); ok {
			return native.configureCommand(cmd, false)
		}
	}
	return adapter.ConfigureCommand(cmd)
}
