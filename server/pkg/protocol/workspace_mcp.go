package protocol

import (
	"encoding/json"
	"regexp"
	"time"
)

const DaemonCapabilityHermesWorkspaceMCPToolsV1 = "hermes-workspace-mcp-tools-v1"
const DaemonCapabilityHermesWorkspaceMCPRelayV1 = "hermes-workspace-mcp-relay-v1"

const (
	WorkspaceMCPRelayPath          = "/api/tasks/mcp"
	WorkspaceMCPRelayRequestEvent  = "daemon:workspace_mcp_request"
	WorkspaceMCPRelayResponseEvent = "daemon:workspace_mcp_response"
	WorkspaceMCPRelayRequestLimit  = 1 << 20
	WorkspaceMCPRelayReportLimit   = 6 << 20
	WorkspaceMCPRelayTimeout       = 35 * time.Second
)

type WorkspaceMCPRelayRequest struct {
	ID              string    `json:"id"`
	TaskID          string    `json:"task_id"`
	RuntimeID       string    `json:"runtime_id"`
	TokenHash       string    `json:"token_hash"`
	Server          string    `json:"server"`
	Method          string    `json:"method"`
	SessionID       string    `json:"session_id,omitempty"`
	ProtocolVersion string    `json:"protocol_version,omitempty"`
	Body            []byte    `json:"body,omitempty"`
	Deadline        time.Time `json:"deadline"`
}

type WorkspaceMCPRelayResponse struct {
	ID              string `json:"id"`
	TaskID          string `json:"task_id"`
	RuntimeID       string `json:"runtime_id"`
	Status          int    `json:"status"`
	SessionID       string `json:"session_id,omitempty"`
	ProtocolVersion string `json:"protocol_version,omitempty"`
	Body            []byte `json:"body,omitempty"`
}

const MaxWorkspaceMCPTools = 1000

var WorkspaceMCPToolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// RestrictedWorkspaceMCP is carried only in daemon claims. An empty Tools
// array still installs a broker and denies all calls.
type RestrictedWorkspaceMCP struct {
	Name   string          `json:"name"`
	Config json.RawMessage `json:"config"`
	Tools  []string        `json:"tools"`
}

type DaemonHeartbeatPendingMcpProbe struct {
	ID string `json:"id"`
}

const (
	McpProbeCodeTimeout              = "timeout"
	McpProbeCodeUnauthorized         = "unauthorized"
	McpProbeCodeUnsupportedTransport = "unsupported_transport"
	McpProbeCodeHandshake            = "handshake"
	McpProbeCodeInternal             = "internal"
)

// WorkspaceMCPToolList contains tool names and the subset explicitly annotated read-only.
type WorkspaceMCPToolList struct {
	Tools         []string `json:"tools"`
	ReadOnlyTools []string `json:"read_only_tools,omitempty"`
}
