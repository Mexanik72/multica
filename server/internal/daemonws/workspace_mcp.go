package daemonws

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/realtime"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/oklog/ulid/v2"
)

type workspaceMCPWaiter struct {
	taskID    string
	runtimeID string
	response  chan protocol.WorkspaceMCPRelayResponse
}

func (h *Hub) CallWorkspaceMCP(ctx context.Context, req protocol.WorkspaceMCPRelayRequest) (protocol.WorkspaceMCPRelayResponse, error) {
	return h.callWorkspaceMCP(ctx, req, nil)
}

func (n *RelayNotifier) CallWorkspaceMCP(ctx context.Context, req protocol.WorkspaceMCPRelayRequest) (protocol.WorkspaceMCPRelayResponse, error) {
	return n.local.callWorkspaceMCP(ctx, req, n.relay)
}

func (h *Hub) callWorkspaceMCP(ctx context.Context, req protocol.WorkspaceMCPRelayRequest, relay realtime.RelayPublisher) (protocol.WorkspaceMCPRelayResponse, error) {
	var zero protocol.WorkspaceMCPRelayResponse
	if h == nil {
		return zero, errors.New("workspace MCP relay is unavailable")
	}
	req.ID = uuid.NewString()
	ctx, cancel := context.WithTimeout(ctx, protocol.WorkspaceMCPRelayTimeout)
	defer cancel()
	req.Deadline, _ = ctx.Deadline()
	result := make(chan protocol.WorkspaceMCPRelayResponse, 1)
	h.workspaceMCPMu.Lock()
	if len(h.workspaceMCPWaiter) >= 256 {
		h.workspaceMCPMu.Unlock()
		return zero, errors.New("workspace MCP relay is busy")
	}
	if h.workspaceMCPWaiter == nil {
		h.workspaceMCPWaiter = make(map[string]workspaceMCPWaiter)
	}
	h.workspaceMCPWaiter[req.ID] = workspaceMCPWaiter{req.TaskID, req.RuntimeID, result}
	h.workspaceMCPMu.Unlock()
	defer func() {
		h.workspaceMCPMu.Lock()
		delete(h.workspaceMCPWaiter, req.ID)
		h.workspaceMCPMu.Unlock()
	}()
	frame := workspaceMCPRelayFrame(protocol.WorkspaceMCPRelayRequestEvent, req)
	if delivered, _ := h.notifyFrame(req.RuntimeID, frame, req.ID); !delivered {
		if relay == nil {
			return zero, errors.New("workspace MCP runtime has no daemon connection")
		}
		if err := relay.PublishWithID(realtime.ScopeDaemonRuntime, req.TaskID, "", frame, ulid.Make().String()); err != nil {
			return zero, err
		}
	}
	select {
	case resp := <-result:
		return resp, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func (h *Hub) CompleteWorkspaceMCP(resp protocol.WorkspaceMCPRelayResponse) error {
	h.completeWorkspaceMCP(resp)
	return nil
}

func (n *RelayNotifier) CompleteWorkspaceMCP(resp protocol.WorkspaceMCPRelayResponse) error {
	if n.local.completeWorkspaceMCP(resp) || n.relay == nil {
		return nil
	}
	frame := workspaceMCPRelayFrame(protocol.WorkspaceMCPRelayResponseEvent, resp)
	return n.relay.PublishWithID(realtime.ScopeDaemonRuntime, resp.TaskID, "", frame, ulid.Make().String())
}

func (h *Hub) completeWorkspaceMCP(resp protocol.WorkspaceMCPRelayResponse) bool {
	if h == nil {
		return false
	}
	h.workspaceMCPMu.Lock()
	defer h.workspaceMCPMu.Unlock()
	waiter, ok := h.workspaceMCPWaiter[resp.ID]
	if !ok || waiter.taskID != resp.TaskID || waiter.runtimeID != resp.RuntimeID {
		return false
	}
	select {
	case waiter.response <- resp:
	default:
	}
	return true
}

func (h *Hub) deliverWorkspaceMCPRelay(msg protocol.Message, frame []byte) bool {
	switch msg.Type {
	case protocol.WorkspaceMCPRelayRequestEvent:
		var req protocol.WorkspaceMCPRelayRequest
		if json.Unmarshal(msg.Payload, &req) == nil && req.ID != "" && req.RuntimeID != "" {
			h.notifyFrame(req.RuntimeID, frame, req.ID)
		}
	case protocol.WorkspaceMCPRelayResponseEvent:
		var resp protocol.WorkspaceMCPRelayResponse
		if json.Unmarshal(msg.Payload, &resp) == nil {
			h.completeWorkspaceMCP(resp)
		}
	default:
		return false
	}
	return true
}

func workspaceMCPRelayFrame(event string, payload any) []byte {
	frame, _ := json.Marshal(protocol.Message{Type: event, Payload: mustMarshalRaw(payload)})
	return frame
}
