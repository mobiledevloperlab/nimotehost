// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Nimote contributors

package host

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const agentHistoryTimeout = 20 * time.Second
const agentHistoryResponseTimeout = 25 * time.Second
const agentHistoryRPCTimeout = 30 * time.Second

func (s *Server) serveAgentHistory(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/agent-history" {
		if r.Method == http.MethodPost {
			var req struct {
				Agent      string             `json:"agent"`
				Directory  string             `json:"directory"`
				Cursor     string             `json:"cursor"`
				Connection ExternalAttachment `json:"connection"`
			}
			if !readJSON(w, r, &req) {
				return
			}
			if err := req.Connection.validateDiscovery(req.Agent); err != nil {
				fail(w, 400, err.Error())
				return
			}
			if req.Directory != "" {
				info, err := os.Stat(req.Directory)
				if !filepath.IsAbs(req.Directory) || err != nil || !info.IsDir() {
					fail(w, 400, "external workspace is unavailable")
					return
				}
			}
			ctx, cancel := context.WithTimeout(r.Context(), agentHistoryTimeout)
			defer cancel()
			page, err := listAttachedSessions(ctx, req.Agent, req.Directory, req.Cursor, req.Connection)
			if err != nil {
				fail(w, 503, "external Agent discovery is unavailable or unsupported")
				return
			}
			s.describeHistory(page.Items)
			respond(w, 200, page)
			return
		}
		if r.Method != http.MethodGet {
			fail(w, 405, "method not allowed")
			return
		}
		caps := capabilities(s.hostID)
		if !caps.Features["agent_history_v1"] {
			fail(w, 404, "native Agent history is unavailable")
			return
		}
		agent := r.URL.Query().Get("agent")
		if agent == "all" {
			directory := r.URL.Query().Get("directory")
			if directory != "" {
				if !filepath.IsAbs(directory) {
					fail(w, 400, "history directory must be absolute")
					return
				}
				if info, e := os.Stat(directory); e != nil || !info.IsDir() {
					fail(w, 400, "history directory is unavailable")
					return
				}
			}
			ctx, cancel := context.WithTimeout(r.Context(), agentHistoryTimeout)
			defer cancel()
			page, err := aggregateHistory(ctx, directory, r.URL.Query().Get("cursor"), caps.Agents)
			if err != nil {
				fail(w, 400, "invalid aggregate history request")
				return
			}
			s.describeHistory(page.Items)
			respond(w, 200, page)
			return
		}
		if agent == "" {
			for _, id := range historyProviders {
				if caps.Features[id+"_history_v1"] {
					agent = id
					break
				}
			}
		}
		adapter, ok := lookupExternalSessionAdapter(agent)
		if !ok || !caps.Features[agent+"_history_v1"] {
			fail(w, 400, "native history is not supported for this Agent")
			return
		}
		directory := r.URL.Query().Get("directory")
		if directory != "" {
			if !filepath.IsAbs(directory) {
				fail(w, 400, "history directory must be absolute")
				return
			}
			info, err := os.Stat(directory)
			if err != nil || !info.IsDir() {
				fail(w, 400, "history directory is unavailable")
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), agentHistoryTimeout)
		defer cancel()
		var err error
		var page codexHistoryPage
		page, err = adapter.ListSessions(ctx, directory, r.URL.Query().Get("cursor"))
		if err != nil {
			fail(w, 503, agent+" history is temporarily unavailable")
			return
		}
		s.describeHistory(page.Items)
		respond(w, 200, page)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v1/agent-history/") {
		if r.Method != http.MethodGet {
			fail(w, 405, "method not allowed")
			return
		}
		caps := capabilities(s.hostID)
		if !caps.Features["agent_history_v1"] {
			fail(w, 404, "native Agent history is unavailable")
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/v1/agent-history/")
		if id == "" || strings.Contains(id, "/") {
			fail(w, 404, "conversation not found")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), agentHistoryTimeout)
		defer cancel()
		agent := r.URL.Query().Get("agent")
		if agent == "" {
			agent = "codex"
		}
		directory := r.URL.Query().Get("directory")
		adapter, ok := lookupExternalSessionAdapter(agent)
		if !ok || !caps.Features[agent+"_history_v1"] || !validExternalConversationID(id) {
			fail(w, 404, "conversation is unavailable")
			return
		}
		if agent != "codex" {
			if !filepath.IsAbs(directory) {
				fail(w, 404, "conversation is unavailable")
				return
			}
			if info, statErr := os.Stat(directory); statErr != nil || !info.IsDir() {
				fail(w, 404, "conversation is unavailable")
				return
			}
		}
		page, err := adapter.ReadSession(ctx, id, directory, r.URL.Query().Get("cursor"))
		if err != nil {
			fail(w, 404, "conversation is unavailable")
			return
		}
		description := adapter.SessionCapabilities()
		description.History = "supported"
		page["session_capabilities"] = description
		respond(w, 200, page)
		return
	}
}

func (s *Server) describeHistory(items []map[string]any) {
	var sessions []Session
	if s.manager != nil {
		sessions = s.manager.List(0)
	}
	describeExternalSessions(items, sessions)
}
