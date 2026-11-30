package daemon

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/remotemcp"
)

type workspaceMCPRelayTask struct {
	ctx       context.Context
	runtimeID string
	tokenHash string
	proxies   map[string]*remoteMCPProxy
	mu        sync.Mutex
	seen      map[string]time.Time
}

func (d *Daemon) registerWorkspaceMCPRelay(ctx context.Context, task Task) (json.RawMessage, func(), error) {
	token, err := taskScopedAuthToken(task)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	active := &workspaceMCPRelayTask{
		ctx: ctx, runtimeID: task.RuntimeID, tokenHash: auth.HashToken(token),
		proxies: make(map[string]*remoteMCPProxy), seen: make(map[string]time.Time),
	}
	failed := true
	defer func() {
		if failed {
			active.close(cancel)
		}
	}()
	mounts := make(map[string]map[string]any, len(task.Agent.RestrictedWorkspaceMCP))
	for _, binding := range task.Agent.RestrictedWorkspaceMCP {
		endpoint, err := url.JoinPath(d.cfg.ServerBaseURL, protocol.WorkspaceMCPRelayPath, url.PathEscape(binding.Name))
		if err != nil {
			return nil, nil, err
		}
		proxy, err := newWorkspaceMCPProxy(binding)
		if err != nil {
			return nil, nil, err
		}
		active.proxies[binding.Name] = proxy
		mounts[binding.Name] = map[string]any{
			"type": "http", "url": endpoint,
			"headers": map[string]string{"Authorization": "Bearer " + token},
		}
	}
	config, err := json.Marshal(map[string]any{"mcpServers": mounts})
	if err != nil {
		return nil, nil, err
	}
	if _, loaded := d.workspaceMCPTasks.LoadOrStore(task.ID, active); loaded {
		return nil, nil, errors.New("workspace MCP relay already active for task")
	}
	failed = false
	return config, func() {
		d.workspaceMCPTasks.Delete(task.ID)
		active.close(cancel)
	}, nil
}

func (a *workspaceMCPRelayTask) close(cancel context.CancelFunc) {
	cancel()
	for _, proxy := range a.proxies {
		proxy.client.CloseIdleConnections()
	}
}

func (d *Daemon) dispatchWorkspaceMCPRelay(req protocol.WorkspaceMCPRelayRequest) {
	value, ok := d.workspaceMCPTasks.Load(req.TaskID)
	if !ok {
		return
	}
	active := value.(*workspaceMCPRelayTask)
	if req.RuntimeID != active.runtimeID || subtle.ConstantTimeCompare([]byte(req.TokenHash), []byte(active.tokenHash)) != 1 ||
		!active.reserve(req) {
		return
	}
	go func() {
		ctx, cancel := context.WithDeadline(active.ctx, req.Deadline)
		defer cancel()
		resp := active.call(ctx, req)
		path := fmt.Sprintf("/api/daemon/tasks/%s/workspace-mcp/%s/result", url.PathEscape(req.TaskID), url.PathEscape(req.ID))
		if err := d.client.postJSON(ctx, path, resp, nil); err != nil {
			d.logger.Debug("could not report workspace MCP response", "task_id", req.TaskID, "request_id", req.ID)
		}
	}()
}

func (a *workspaceMCPRelayTask) reserve(req protocol.WorkspaceMCPRelayRequest) bool {
	now := time.Now()
	if a.ctx.Err() != nil || req.ID == "" || !now.Before(req.Deadline) || len(req.Body) > protocol.WorkspaceMCPRelayRequestLimit {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, deadline := range a.seen {
		if !now.Before(deadline) {
			delete(a.seen, id)
		}
	}
	if _, seen := a.seen[req.ID]; seen || len(a.seen) >= 256 {
		return false
	}
	// The same request can reach more than one daemon websocket during reconnect.
	a.seen[req.ID] = req.Deadline
	return true
}

func (a *workspaceMCPRelayTask) call(ctx context.Context, req protocol.WorkspaceMCPRelayRequest) protocol.WorkspaceMCPRelayResponse {
	proxy := a.proxies[req.Server]
	if proxy == nil {
		return protocol.WorkspaceMCPRelayResponse{Status: http.StatusNotFound}
	}
	r, err := http.NewRequestWithContext(ctx, req.Method, proxy.path, bytes.NewReader(req.Body))
	if err != nil {
		return protocol.WorkspaceMCPRelayResponse{Status: http.StatusBadRequest}
	}
	r.Header.Set("Mcp-Session-Id", req.SessionID)
	r.Header.Set("Mcp-Protocol-Version", req.ProtocolVersion)
	w := &workspaceMCPRelayWriter{header: make(http.Header), status: http.StatusOK}
	proxy.ServeHTTP(w, r)
	if w.body.Len() > remotemcp.MaxResponseBytes {
		return protocol.WorkspaceMCPRelayResponse{Status: http.StatusBadGateway}
	}
	return protocol.WorkspaceMCPRelayResponse{
		Status: w.status, Body: w.body.Bytes(),
		SessionID: w.header.Get("Mcp-Session-Id"), ProtocolVersion: w.header.Get("Mcp-Protocol-Version"),
	}
}

type workspaceMCPRelayWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *workspaceMCPRelayWriter) Header() http.Header         { return w.header }
func (w *workspaceMCPRelayWriter) WriteHeader(status int)      { w.status = status }
func (w *workspaceMCPRelayWriter) Write(b []byte) (int, error) { return w.body.Write(b) }
