// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Narrow launch interface; protocol events, approval semantics and history stay
// in the existing Codex/ACP implementations and shared structuredAgent lifecycle.
type agentAdapter interface {
	ConfigureCommand(*exec.Cmd) error
	ProtocolVersion() int
	Executable() string
	Protocol() string
}
type cliAgentAdapter struct {
	executable string
	protocol   string
	version    int
	args       []string
}

func (d cliAgentAdapter) ProtocolVersion() int { return d.version }
func (d cliAgentAdapter) Executable() string   { return d.executable }
func (d cliAgentAdapter) Protocol() string     { return d.protocol }
func (d cliAgentAdapter) ConfigureCommand(cmd *exec.Cmd) error {
	return d.configureCommand(cmd, true)
}

func (d cliAgentAdapter) configureCommand(cmd *exec.Cmd, discover bool) error {
	var err error
	if discover {
		err = configureToolCommand(cmd, d.executable)
	} else {
		cmd.Path, err = exec.LookPath(d.executable)
		cmd.Err = err
	}
	if err != nil {
		if d.executable == "claude-agent-acp" {
			return fmt.Errorf("Claude ACP adapter is not installed: %w", err)
		}
		return err
	}
	cmd.Args = append([]string{cmd.Path}, d.args...)
	return nil
}

// IDs are stable protocol values; terminal executables can have different names.
// A terminal-only provider must never be accepted as a structured adapter.
type builtinAgent struct {
	id, terminalExecutable string
	adapter                cliAgentAdapter
}

var builtinAgents = []builtinAgent{
	{"codex", "codex", cliAgentAdapter{"codex", "codex-app-server", 0, []string{"app-server"}}},
	{"claude", "claude", cliAgentAdapter{"claude-agent-acp", "acp", 2, nil}},
	{"opencode", "opencode", cliAgentAdapter{"opencode", "acp", 1, []string{"acp"}}},
	{"gemini-cli", "gemini", cliAgentAdapter{"gemini", "acp", 1, []string{"--acp"}}},
	{"kimi-code", "kimi", cliAgentAdapter{"kimi", "acp", 1, []string{"acp"}}},
	// dsh ships an ACP profile, but no default interactive terminal profile.
	{"deepseek-harness", "", cliAgentAdapter{"dsh", "acp", 1, []string{"--profile", "acp"}}},
	{"pi", "pi", cliAgentAdapter{}},
}

func lookupBuiltinAgent(provider string) (builtinAgent, bool) {
	for _, agent := range builtinAgents {
		if agent.id == provider {
			return agent, true
		}
	}
	return builtinAgent{}, false
}

func lookupAgentAdapter(provider string) (agentAdapter, bool) {
	if agent, ok := lookupBuiltinAgent(provider); ok {
		return agent.adapter, agent.adapter.executable != ""
	}
	return communityAdapter(provider)
}

func agentTerminalExecutable(provider string) string {
	agent, _ := lookupBuiltinAgent(provider)
	return agent.terminalExecutable
}

var _ agentAdapter = cliAgentAdapter{}

type AgentInstallation struct {
	PathSource          string                       `json:"path_source,omitempty"`
	DiscoveryError      string                       `json:"discovery_error,omitempty"`
	SessionCapabilities *ExternalSessionCapabilities `json:"session_capabilities,omitempty"`
	CLIPath             string                       `json:"cli_path,omitempty"`
	CLIDiscovered       bool                         `json:"cli_discovered"`
	History             string                       `json:"history"`
	Resume              string                       `json:"resume"`
	LiveAttach          bool                         `json:"live_attach"`
	LiveAttachReason    string                       `json:"live_attach_reason"`
	Path                string                       `json:"path,omitempty"`
	Protocol            string                       `json:"protocol"`
	ProtocolVersion     int                          `json:"protocol_version,omitempty"`
	Installed           bool                         `json:"installed"`
	Version             string                       `json:"version,omitempty"`
	ProbeStatus         string                       `json:"probe_status"`
}

func installedAgents() map[string]AgentInstallation {
	result := make(map[string]AgentInstallation, len(builtinAgents))
	for _, agent := range builtinAgents {
		d := agent.adapter
		var cliPath, cliSource string
		var cliErr error
		if agent.terminalExecutable != "" {
			cliPath, cliSource, cliErr = resolveTool(agent.terminalExecutable, false)
		}
		cliInstalled := agent.terminalExecutable != "" && cliErr == nil
		path, source, err := cliPath, cliSource, cliErr
		if d.executable != "" && d.executable != agent.terminalExecutable {
			path, source, err = resolveTool(d.executable, false)
		}
		protocol := d.protocol
		if protocol == "" {
			protocol = "terminal"
		}
		info := AgentInstallation{
			CLIPath: cliPath, CLIDiscovered: cliInstalled, Path: path, PathSource: source,
			Protocol: protocol, ProtocolVersion: d.version, Installed: err == nil, ProbeStatus: "not_probed",
			History: "unsupported", Resume: "unsupported", LiveAttachReason: "arbitrary process attachment is not supported by installed adapters",
		}
		if err != nil {
			info.DiscoveryError = err.Error()
		}
		caps := ExternalSessionCapabilities{
			Discovery: "unsupported", History: "unsupported", Resume: "unsupported",
			LiveControl: "unsupported", HistoryMode: "unavailable", Reason: "This adapter does not provide native history, resume or live attachment",
		}
		if adapter, ok := lookupExternalSessionAdapter(agent.id); ok {
			info.History, info.Resume = "requires_successful_protocol_query", "requires_successful_protocol_handshake"
			caps = adapter.SessionCapabilities()
			if err != nil {
				caps.Discovery, caps.History, caps.Resume = "unsupported", "unsupported", "unsupported"
				caps.Reason = "Required native protocol adapter is not installed"
				if agent.id == "claude" && cliInstalled {
					caps.Discovery = "conditional"
					caps.Reason = "Claude CLI discovery is available; structured history and resume require the ACP adapter"
				}
			}
		}
		info.SessionCapabilities = &caps
		result[agent.id] = info
	}
	return result
}

// InspectAgents is an explicit local diagnostic, never called by capabilities
// polling. A --version result is descriptive only; live handshakes decide safety.
// Uses the same owned process backend, bounded output and tree cancellation.
func InspectAgents(ctx context.Context) map[string]AgentInstallation {
	result := installedAgents()
	for _, agent := range builtinAgents {
		name := agent.id
		info := result[name]
		if !info.Installed {
			info.ProbeStatus = "not_installed"
			result[name] = info
			continue
		}
		if ctx.Err() != nil {
			info.ProbeStatus = "canceled"
			result[name] = info
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		executable := agent.adapter.executable
		if executable == "" {
			executable = agent.terminalExecutable
		}
		cmd := exec.Command(executable, "--version")
		if err := configureToolCommandWithRefresh(cmd, executable, false); err != nil {
			info.ProbeStatus = "failed"
			result[name] = info
			cancel()
			continue
		}
		cmd.WaitDelay = time.Second
		var output agentDiagnostics
		process, terminal, err := startProcess(cmd, false, &output)
		if terminal != nil {
			_ = terminal.Close()
		}
		if err != nil {
			info.ProbeStatus = "failed"
			cancel()
			result[name] = info
			continue
		}
		done := make(chan error, 1)
		go func() {
			code, err := process.Wait()
			if code != 0 && err == nil {
				err = errors.New("version command failed")
			}
			done <- err
		}()
		select {
		case err = <-done:
			info.ProbeStatus = "ok"
			if err != nil {
				info.ProbeStatus = "failed"
			} else {
				info.Version = strings.TrimSpace(output.text())
			}
		case <-probeCtx.Done():
			_ = process.Kill()
			<-done
			info.ProbeStatus = "timeout"
			if ctx.Err() != nil {
				info.ProbeStatus = "canceled"
			}
		}
		_ = process.Close()
		cancel()
		result[name] = info
	}
	return result
}
