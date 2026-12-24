package daemon

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestMattermostMCPMount(t *testing.T) {
	task := Task{Agent: &AgentData{MattermostMCP: true}, AuthToken: "mat_fixture"}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/base"+protocol.MattermostMCPPath || r.Header.Get("Authorization") != "Bearer "+task.AuthToken {
			t.Error("wrong run credential or server URL")
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"list_channels"}]}}`)
	}))
	defer upstream.Close()
	proxy := newDaemonSessionMCPProxy(true, slog.Default())
	defer proxy.Close()
	providers := append([]string{}, agent.SupportedTypes...)
	for _, runtime := range agent.BuiltinRuntimes {
		providers = append(providers, runtime.ID)
	}
	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			managed := agent.LoadsManagedMcp(provider, agent.Config{}, agent.ExecOptions{})
			entry, err := mattermostMCPMount(task, managed, upstream.URL+"/base")
			if err != nil {
				t.Fatal(err)
			}
			if !managed {
				if entry != nil {
					t.Fatal("unexpected mount")
				}
				return
			}
			if entry == nil {
				t.Fatal("missing server")
			}
			if provider != "hermes" {
				routes := map[string]sessionMCPRoute{}
				servers := map[string]any{}
				addr, slot, err := proxy.AcquireFreshSlot()
				if err != nil {
					t.Fatal(err)
				}
				defer proxy.ReleaseSlot(slot)
				mountMattermostProxy(entry, addr, slot, routes, servers)
				unbind, err := proxy.BindTurn(t.Context(), slot, "task", routes)
				if err != nil {
					t.Fatal(err)
				}
				defer unbind()
				endpoint := servers[mattermostServer].(map[string]any)["url"].(string)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer unrelated")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != 200 || !strings.Contains(string(body), "list_channels") {
					t.Fatalf("tool discovery status %d: %s", resp.StatusCode, body)
				}
				data, _ := json.Marshal(servers)
				if strings.Contains(string(data), task.AuthToken) || routes[mattermostServer].upstreamHeaders["Authorization"] != "Bearer mat_fixture" {
					t.Fatal("run token should only reach the upstream")
				}
				return
			}
			raw, err := addHermesMattermost(nil, entry)
			if err != nil {
				t.Fatal(err)
			}
			var v struct {
				Servers map[string]struct {
					URL     string
					Headers map[string]string
				} `json:"mcpServers"`
			}
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatal(err)
			}
			s := v.Servers["multica-mattermost"]
			if s.URL != upstream.URL+"/base"+protocol.MattermostMCPPath || s.Headers["Authorization"] != "Bearer mat_fixture" {
				t.Fatal("MCP mount lacks the run credential or server URL")
			}
		})
	}
	task.Agent.MattermostMCP = false
	if entry, err := mattermostMCPMount(task, true, "https://multica.example"); err != nil || entry != nil {
		t.Fatal("mount without bot")
	}
}
