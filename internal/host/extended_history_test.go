// SPDX-License-Identifier: Apache-2.0
package host

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestExtendedACPResumeNegotiation(t *testing.T) {
	for _, tc := range []struct{ caps, method string }{
		{`{"loadSession":true}`, "session/load"},
		{`{"sessionCapabilities":{"resume":{}}}`, "session/resume"},
		{`{"loadSession":true,"sessionCapabilities":{"resume":{}}}`, "session/resume"},
		{`{"sessionCapabilities":{"resume":false}}`, ""},
		{`{"sessionCapabilities":{"resume":null}}`, ""},
		{`{}`, ""},
	} {
		t.Run(tc.caps, func(t *testing.T) {
			a := newStructuredAgent("kimi-code", &bytes.Buffer{}, "/repo", "original")
			a.input = discardAgentInput{}
			if err := a.initialize(); err != nil {
				t.Fatal(err)
			}
			queuedFrame(t, a)
			a.receiveACPResult("host-init", json.RawMessage(`{"protocolVersion":1,"agentCapabilities":`+tc.caps+`}`), nil)
			if tc.method == "" {
				select {
				case err := <-a.startup:
					if err == nil {
						t.Fatal("unadvertised resume accepted")
					}
				default:
					t.Fatal("unsupported resume did not fail during initialization")
				}
				return
			}
			frame := queuedFrame(t, a)
			if frame["method"] != tc.method || frame["params"].(map[string]any)["sessionId"] != "original" {
				t.Fatal(frame)
			}
		})
	}
}

func TestSixProviderHistoryCursor(t *testing.T) {
	adapters := map[string]externalSessionAdapter{}
	large := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("x", 4096)))
	for _, id := range []string{"codex", "claude", "opencode", "gemini-cli", "kimi-code", "deepseek-harness"} {
		adapters[id] = fixtureSessionAdapter{list: func(_ context.Context, _, cursor string) (codexHistoryPage, error) {
			if cursor != "" {
				if cursor != large {
					t.Error("cursor changed")
				}
				return codexHistoryPage{}, nil
			}
			return codexHistoryPage{Items: []map[string]any{{"agent": id, "conversation_id": "saved"}}, NextCursor: &large}, nil
		}}
	}
	page, err := aggregateSessionHistory(context.Background(), "", "", adapters)
	if err != nil || len(page.Items) != 6 || page.NextCursor == nil {
		t.Fatal(len(page.Items), err)
	}
	page, err = aggregateSessionHistory(context.Background(), "", *page.NextCursor, adapters)
	if err != nil || len(page.Items) != 0 || page.NextCursor != nil {
		t.Fatal("invalid second page", err)
	}
}

func TestExtendedResumeRejectsExplicitInvalidIDs(t *testing.T) {
	for _, payload := range []string{`{"sessionId":null}`, `{"sessionId":""}`, `{"sessionId":"replacement"}`} {
		a := newStructuredAgent("gemini-cli", &bytes.Buffer{}, "/repo", "original")
		a.receiveACPResult("host-session", json.RawMessage(payload), nil)
		if err := <-a.startup; err == nil || a.thread != "" {
			t.Errorf("accepted %s as %s", payload, a.thread)
		}
	}
}

func TestAggregateSkipsUnsupportedMethodsWithoutRetryLoop(t *testing.T) {
	page, err := aggregateSessionHistory(context.Background(), "", "", map[string]externalSessionAdapter{
		"kimi-code": fixtureSessionAdapter{list: func(context.Context, string, string) (codexHistoryPage, error) {
			return codexHistoryPage{}, errUnsupportedACPHistory
		}},
	})
	if err != nil || !page.Partial || page.NextCursor != nil || page.Providers["kimi-code"] != "unavailable_or_protocol_unsupported" {
		t.Fatal(page, err)
	}
}
