package daemonws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

type workspaceMCPTestFanout []*Hub

func (fanout workspaceMCPTestFanout) PublishWithID(_ string, scopeID, _ string, frame []byte, id string) error {
	for _, hub := range fanout {
		hub.DeliverDaemonRuntime(scopeID, frame, id)
	}
	return nil
}

func TestWorkspaceMCPRelayAcrossBackendReplicas(t *testing.T) {
	caller, daemonHost := NewHub(), NewHub()
	fanout := workspaceMCPTestFanout{caller, daemonHost}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		daemonHost.HandleWebSocket(w, r, ClientIdentity{RuntimeIDs: []string{"runtime-1"}})
	}))
	defer server.Close()
	conn := dialPendingWorkClient(t, daemonHost, server.URL, "runtime-1")
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan protocol.WorkspaceMCPRelayResponse, 1)
	failure := make(chan error, 1)
	go func() {
		resp, err := NewRelayNotifier(caller, fanout).CallWorkspaceMCP(ctx, protocol.WorkspaceMCPRelayRequest{
			TaskID: "task-1", RuntimeID: "runtime-1", Server: "issues", Method: http.MethodPost,
		})
		if err != nil {
			failure <- err
			return
		}
		result <- resp
	}()
	var msg protocol.Message
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatal(err)
	}
	var req protocol.WorkspaceMCPRelayRequest
	if err := json.Unmarshal(msg.Payload, &req); err != nil || msg.Type != protocol.WorkspaceMCPRelayRequestEvent || req.ID == "" || req.TaskID != "task-1" {
		t.Fatalf("unexpected MCP request: %s (%v)", msg.Payload, err)
	}
	daemonRelay := NewRelayNotifier(daemonHost, fanout)
	if err := daemonRelay.CompleteWorkspaceMCP(protocol.WorkspaceMCPRelayResponse{
		ID: req.ID, TaskID: "task-2", RuntimeID: "runtime-1", Status: http.StatusForbidden,
	}); err != nil {
		t.Fatal(err)
	}
	if err := daemonRelay.CompleteWorkspaceMCP(protocol.WorkspaceMCPRelayResponse{
		ID: req.ID, TaskID: "task-1", RuntimeID: "runtime-1", Status: http.StatusOK, Body: []byte(`{"result":{}}`),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-result:
		if resp.Status != http.StatusOK || string(resp.Body) != `{"result":{}}` {
			t.Fatalf("unexpected MCP response: %+v", resp)
		}
	case err := <-failure:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
