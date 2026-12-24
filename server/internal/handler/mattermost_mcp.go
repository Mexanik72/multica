package handler

import (
	"encoding/json"
	"net/http"
	"strings"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Auth replaces all three identity headers from the task token. A session,
// PAT or external MCP credential must never select an agent by header.
func (h *Handler) MattermostMCP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.MattermostInstall == nil || !isTaskTokenRequest(r) || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer mat_") {
		writeError(w, 403, "Mattermost tools require an active run")
		return
	}
	taskID, ok := parseUUIDOrBadRequest(w, r.Header.Get("X-Task-ID"), "task_id")
	if !ok {
		return
	}
	ws, ok := parseUUIDOrBadRequest(w, r.Header.Get("X-Workspace-ID"), "workspace_id")
	if !ok {
		return
	}
	task, err := h.Queries.GetAgentTaskInWorkspace(r.Context(), db.GetAgentTaskInWorkspaceParams{ID: taskID, WorkspaceID: ws})
	if err != nil || (task.Status != "running" && task.Status != "dispatched") || isQuickCreateTask(&task) || uuidToString(task.AgentID) != r.Header.Get("X-Agent-ID") {
		writeError(w, 403, "Mattermost tools require an active run")
		return
	}
	inst, err := h.Queries.GetActiveMattermostInstallation(r.Context(), db.GetActiveMattermostInstallationParams{WorkspaceID: ws, AgentID: task.AgentID})
	if err != nil {
		writeError(w, 403, "no active Mattermost bot for this run")
		return
	}
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req) != nil || req.JSONRPC != "2.0" {
		writeError(w, 400, "invalid MCP request")
		return
	}
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	switch req.Method {
	case "initialize":
		resp["result"] = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": struct{}{}}, "serverInfo": map[string]string{"name": "multica-mattermost", "version": "1"}}
	case "ping":
		resp["result"] = struct{}{}
	case "tools/list":
		resp["result"] = map[string]any{"tools": mattermostTools()}
	case "tools/call":
		var params struct {
			Name      string            `json:"name"`
			Arguments map[string]string `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &params) != nil {
			resp["error"] = map[string]any{"code": -32602, "message": "invalid tool arguments"}
			break
		}
		result, err := h.MattermostInstall.CallTool(r.Context(), h.Queries, inst, taskID, params.Name, params.Arguments)
		if err != nil {
			result = err.Error()
		}
		resp["result"] = map[string]any{"content": []any{map[string]string{"type": "text", "text": result}}, "isError": err != nil}
	default:
		resp["error"] = map[string]any{"code": -32601, "message": "method not found"}
	}
	writeJSON(w, http.StatusOK, resp)
}

func mattermostTools() []any {
	tool := func(name, description string, fields ...string) any {
		props := map[string]any{}
		for _, field := range fields {
			props[field] = map[string]any{"type": "string", "minLength": 1}
		}
		schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(fields) > 0 {
			schema["required"] = fields
		}
		return map[string]any{"name": name, "description": description, "inputSchema": schema}
	}
	return []any{
		tool("list_channels", "List configured Mattermost channels and allowed actions."),
		tool("reply_in_thread", "Reply in the thread containing an existing Mattermost post. Check delivery before retrying.", "post_id", "message"),
		tool("post_to_channel", "Start a new Mattermost channel post. Check delivery before retrying.", "channel_id", "message"),
	}
}
