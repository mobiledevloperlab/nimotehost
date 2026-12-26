// SPDX-License-Identifier: Apache-2.0
//go:build linux || darwin

package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPriorityAgentLaunchers(t *testing.T) {
	for _, tt := range []struct {
		id, executable, acpArgs string
		terminal                bool
	}{
		{"gemini-cli", "gemini", "--acp", true},
		{"kimi-code", "kimi", "acp", true},
		{"deepseek-harness", "dsh", "--profile acp", false},
		{"pi", "pi", "", true},
	} {
		t.Run(tt.id, func(t *testing.T) {
			bin, dir := t.TempDir(), t.TempDir()
			t.Setenv("PATH", bin)
			if caps := capabilities("host"); caps.Features[tt.id+"_terminal"] || caps.Features[tt.id+"_structured"] {
				t.Fatal("uninstalled provider was offered")
			}
			t.Setenv("NIMOTE_ACP_PROTOCOL_CHILD", "1")
			executable := filepath.Join(bin, tt.executable)
			fixture := "#!/bin/sh\nif [ \"$#\" -eq 0 ]; then printf 'terminal ready\\n'; exit; fi\nexit 89\n"
			if tt.acpArgs != "" {
				peer, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				fixture = "#!/bin/sh\nif [ \"$*\" = '" + tt.acpArgs + "' ]; then\nexec '" + strings.ReplaceAll(peer, "'", "'\\''") + "' -test.run=^TestACPProtocolChild$\nfi\n" + strings.TrimPrefix(fixture, "#!/bin/sh\n")
			}
			if err := os.WriteFile(executable, []byte(fixture), 0700); err != nil {
				t.Fatal(err)
			}
			caps := capabilities("host")
			info := caps.Agents[tt.id]
			if !info.Installed || info.CLIDiscovered != tt.terminal || caps.Tools[tt.executable] != executable ||
				caps.Features[tt.id+"_terminal"] != tt.terminal || caps.Features[tt.id+"_structured"] != (tt.acpArgs != "") ||
				caps.Features[tt.id+"_structured_auto"] != (tt.terminal && tt.acpArgs != "") ||
				(info.SessionCapabilities.Resume == "conditional") != (tt.acpArgs != "") || caps.Features[tt.id+"_history_v1"] != (tt.acpArgs != "") {
				t.Fatal("unexpected provider capabilities", info, caps.Features)
			}
			m := newTestManager(t)
			req := StartRequest{Kind: "agent", Agent: tt.id, Directory: dir, Interaction: "terminal", Command: "not-the-registered-command"}
			session, err := m.Start(req)
			if tt.terminal {
				if err != nil || session.Command != tt.executable || session.Agent != tt.id || session.Interaction != "terminal" {
					t.Fatal(session, err)
				}
				awaitSession(t, m, session.ID)
				data, _, err := m.Output(session.ID, 0)
				if err != nil || !strings.Contains(string(data), "terminal ready") {
					t.Fatal(string(data), err)
				}
			} else if err == nil {
				t.Fatal("structured-only provider accepted terminal mode")
			}

			req.Interaction = "auto"
			session, err = m.startAuto(req, 5*time.Second)
			if tt.acpArgs == "" {
				if err == nil {
					t.Fatal("terminal-only provider accepted structured mode")
				}
				return
			}
			if err != nil || session.Interaction != "structured" {
				t.Fatal(session, err)
			}
			if err = m.AgentMessage(session.ID, AgentMessage{Action: "prompt", RequestID: "prompt-1", Text: "hello"}); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			var data []byte
			for {
				data, _, err = m.Output(session.ID, 0)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), `"type":"turn_completed"`) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("prompt did not complete", string(data))
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !strings.Contains(string(data), "hello from ACP subprocess") {
				t.Fatal("structured text missing", string(data))
			}
			req.Interaction = "structured"
			req.Resume = &AgentResume{ConversationID: "other-session"}
			if _, err = m.Start(req); err == nil {
				t.Fatal("unadvertised native resume accepted")
			}
			if !tt.terminal {
				t.Setenv("NIMOTE_ACP_PROTOCOL_VARIANT", "unsupported")
				req.Resume = nil
				req.Interaction = "auto"
				if _, err := m.startAuto(req, 5*time.Second); err == nil || !strings.Contains(err.Error(), "without terminal fallback") || len(m.List(0)) != 1 {
					t.Fatal("expected a structured startup failure without fallback", err, m.List(0))
				}
			}
		})
	}
}
