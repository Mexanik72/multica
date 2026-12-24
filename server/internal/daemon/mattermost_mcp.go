package daemon

import (
	"encoding/json"
	"net/url"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

const mattermostServer = "multica-mattermost"

// Hermes can run in a container where daemon loopback isn't reachable.
// Its ACP client uses the same server URL and run credential as the CLI.
func mattermostMCPMount(task Task, managed bool, base string) (*parsedHTTPMCPServerEntry, error) {
	if !managed || task.Agent == nil || !task.Agent.MattermostMCP {
		return nil, nil
	}
	token, err := taskScopedAuthToken(task)
	if err != nil {
		return nil, err
	}
	endpoint, err := url.JoinPath(base, protocol.MattermostMCPPath)
	if err != nil {
		return nil, err
	}
	return &parsedHTTPMCPServerEntry{Type: "http", URL: endpoint, Headers: map[string]string{"Authorization": "Bearer " + token}}, nil
}

func addHermesMattermost(base json.RawMessage, entry *parsedHTTPMCPServerEntry) (json.RawMessage, error) {
	overlay, err := json.Marshal(map[string]any{"mcpServers": map[string]any{mattermostServer: map[string]any{"type": "http", "url": entry.URL, "headers": entry.Headers}}})
	if err != nil {
		return nil, err
	}
	return mergeTaskRemoteMCPConfig(base, overlay)
}

func mountMattermostProxy(entry *parsedHTTPMCPServerEntry, addr, slot string, routes map[string]sessionMCPRoute, servers map[string]any) {
	routes[mattermostServer] = sessionMCPRoute{kind: sessionMCPRouteAppsGateway, serverName: mattermostServer, upstreamURL: entry.URL, upstreamHeaders: entry.Headers}
	servers[mattermostServer] = map[string]any{"type": "http", "url": "http://" + addr + "/s/" + slot + "/" + mattermostServer}
}
