package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type workspaceMCPRelayCapture struct {
	calls []protocol.WorkspaceMCPRelayRequest
}

func (c *workspaceMCPRelayCapture) CallWorkspaceMCP(_ context.Context, req protocol.WorkspaceMCPRelayRequest) (protocol.WorkspaceMCPRelayResponse, error) {
	c.calls = append(c.calls, req)
	return protocol.WorkspaceMCPRelayResponse{Status: http.StatusOK, SessionID: "fixture-session", Body: []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`)}, nil
}

func (*workspaceMCPRelayCapture) CompleteWorkspaceMCP(protocol.WorkspaceMCPRelayResponse) error {
	return nil
}

func TestWorkspaceMCPGatewayUsesOnlyTheBoundRunningTask(t *testing.T) {
	runtimeID := dbfx.Runtime(t, "hermes", testutil.Cols{"runtime_mode": "local", "provider": "hermes"})
	agentID := dbfx.Agent(t, "relay-hermes", runtimeID, testutil.Cols{"runtime_mode": "local"})
	taskID := dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "status": "running"})
	otherTaskID := dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID})
	token := "mat_workspace_mcp_test_" + taskID
	_, err := testHandler.Queries.CreateTaskToken(t.Context(), db.CreateTaskTokenParams{
		TokenHash: auth.HashToken(token), TaskID: parseUUID(taskID), AgentID: parseUUID(agentID),
		WorkspaceID: parseUUID(testWorkspaceID), UserID: parseUUID(testUserID),
		ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testHandler.Queries.DeleteTaskTokensByTask(context.Background(), parseUUID(taskID)) })
	capture := &workspaceMCPRelayCapture{}
	h := &Handler{Queries: testHandler.Queries, DaemonWorkspaceMCP: capture}
	serve := middleware.Auth(h.Queries, nil, nil, nil)(http.HandlerFunc(h.ServeWorkspaceMCP))
	call := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		request = withURLParam(request, "server", "issues")
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("X-Task-ID", otherTaskID)
		request.Header.Set("Mcp-Protocol-Version", "2025-03-26")
		response := httptest.NewRecorder()
		serve.ServeHTTP(response, request)
		return response
	}
	if response := call(); response.Code != http.StatusOK || response.Header().Get("Mcp-Session-Id") != "fixture-session" {
		t.Fatalf("running task response: %d %s", response.Code, response.Body)
	}
	if len(capture.calls) != 1 || capture.calls[0].TaskID != taskID || capture.calls[0].RuntimeID != runtimeID || capture.calls[0].TokenHash != auth.HashToken(token) || capture.calls[0].ProtocolVersion != "2025-03-26" {
		t.Fatal("MCP request did not use the running task's authenticated scope")
	}
	dbfx.Exec(t, "UPDATE agent_task_queue SET status = 'dispatched' WHERE id = $1", taskID)
	if response := call(); response.Code != http.StatusNotFound || len(capture.calls) != 1 {
		t.Fatalf("dispatched task response: %d %s", response.Code, response.Body)
	}
	dbfx.Exec(t, "UPDATE agent_task_queue SET status = 'completed' WHERE id = $1", taskID)
	if response := call(); response.Code != http.StatusUnauthorized || len(capture.calls) != 1 {
		t.Fatalf("completed task response: %d %s", response.Code, response.Body)
	}
}
