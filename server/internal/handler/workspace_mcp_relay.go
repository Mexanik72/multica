package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/auth"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/remotemcp"
)

type WorkspaceMCPRelay interface {
	CallWorkspaceMCP(context.Context, protocol.WorkspaceMCPRelayRequest) (protocol.WorkspaceMCPRelayResponse, error)
	CompleteWorkspaceMCP(protocol.WorkspaceMCPRelayResponse) error
}

func (h *Handler) workspaceMCPRelay() WorkspaceMCPRelay {
	if h.DaemonWorkspaceMCP != nil {
		return h.DaemonWorkspaceMCP
	}
	return h.DaemonHub
}

func (h *Handler) ServeWorkspaceMCP(w http.ResponseWriter, r *http.Request) {
	token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !bearer || !strings.HasPrefix(token, "mat_") || r.Header.Get("X-Actor-Source") != "task_token" {
		writeError(w, http.StatusForbidden, "workspace MCP requires a task token")
		return
	}
	name := chi.URLParam(r, "server")
	if validateWorkspaceMcpServerName(name) != nil {
		writeError(w, http.StatusNotFound, "MCP server not found")
		return
	}
	taskID, ok := parseUUIDOrBadRequest(w, r.Header.Get("X-Task-ID"), "task_id")
	if !ok {
		return
	}
	workspaceID, ok := parseUUIDOrBadRequest(w, r.Header.Get("X-Workspace-ID"), "workspace_id")
	if !ok {
		return
	}
	task, err := h.Queries.GetAgentTaskInWorkspace(r.Context(), db.GetAgentTaskInWorkspaceParams{ID: taskID, WorkspaceID: workspaceID})
	if err != nil && !isNotFound(err) {
		writeError(w, http.StatusInternalServerError, "failed to load task")
		return
	}
	if err != nil || task.Status != "running" || !task.RuntimeID.Valid || uuidToString(task.AgentID) != r.Header.Get("X-Agent-ID") {
		writeError(w, http.StatusNotFound, "running task not found")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, protocol.WorkspaceMCPRelayRequestLimit))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid MCP request body")
		return
	}
	resp, err := h.workspaceMCPRelay().CallWorkspaceMCP(r.Context(), protocol.WorkspaceMCPRelayRequest{
		TaskID: uuidToString(task.ID), RuntimeID: uuidToString(task.RuntimeID), TokenHash: auth.HashToken(token),
		Server: name, Method: r.Method, Body: body, SessionID: r.Header.Get("Mcp-Session-Id"),
		ProtocolVersion: r.Header.Get("Mcp-Protocol-Version"),
	})
	if err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		writeError(w, status, "workspace MCP relay is unavailable")
		return
	}
	if resp.Status < http.StatusOK || resp.Status > 599 {
		writeError(w, http.StatusBadGateway, "invalid workspace MCP response")
		return
	}
	if resp.Status >= 300 {
		writeError(w, resp.Status, "workspace MCP request rejected")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if resp.SessionID != "" {
		w.Header().Set("Mcp-Session-Id", resp.SessionID)
	}
	if resp.ProtocolVersion != "" {
		w.Header().Set("Mcp-Protocol-Version", resp.ProtocolVersion)
	}
	if len(resp.Body) > 0 {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}

func (h *Handler) ReportWorkspaceMCPRelayResult(w http.ResponseWriter, r *http.Request) {
	task, ok := h.requireDaemonTaskAccess(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return
	}
	requestID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "requestId"), "request_id")
	if !ok {
		return
	}
	var resp protocol.WorkspaceMCPRelayResponse
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, protocol.WorkspaceMCPRelayReportLimit)).Decode(&resp); err != nil || len(resp.Body) > remotemcp.MaxResponseBytes {
		writeError(w, http.StatusBadRequest, "invalid MCP response body")
		return
	}
	resp.ID, resp.TaskID, resp.RuntimeID = uuidToString(requestID), uuidToString(task.ID), uuidToString(task.RuntimeID)
	if err := h.workspaceMCPRelay().CompleteWorkspaceMCP(resp); err != nil {
		writeError(w, http.StatusServiceUnavailable, "failed to deliver MCP response")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
