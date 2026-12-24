//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/daemonws"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"gopkg.in/yaml.v3"
)

// TestRunTaskHermesWorkspaceMCPMount drives the daemon with the restricted MCP
// payload it gets from claim. The ACP fixture starts from scratch on each run.
func TestRunTaskHermesWorkspaceMCPMount(t *testing.T) {
	for _, tc := range []struct {
		name               string
		mountSourceProfile bool
		relay              bool
	}{
		{name: "legacy_task_home"},
		{name: "task_home", relay: true},
		{name: "source_profile_mount", mountSourceProfile: true, relay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := t.TempDir()
			if err := os.WriteFile(filepath.Join(profile, "config.yaml"), []byte("mcp_servers:\n  codegraph: {command: fixture-codegraph}\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			testBinary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HERMES_MCP_FIXTURE_BINARY", testBinary)
			mount := ""
			if tc.mountSourceProfile {
				// Stand-in for docker run mounting the source profile at /opt/data.
				mount = profile
			}
			t.Setenv("HERMES_MCP_FIXTURE_MOUNT", mount)
			fake := filepath.Join(t.TempDir(), "hermes")
			writeTestExecutable(t, fake, []byte(`#!/bin/sh
case "$*" in *--version*) echo 'Hermes Agent 0.23.4'; exit 0;; esac
export HERMES_HOME="${HERMES_MCP_FIXTURE_MOUNT:-$HERMES_HOME}"
exec "$HERMES_MCP_FIXTURE_BINARY" -test.run='^TestHermesWorkspaceMCPMountACPFixture$' -- hermes-mcp-mount-fixture
`))

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			hub := daemonws.NewHub()
			server := hermesMCPMountServerFixture(t, hub)
			fixtureBackend := ""
			if tc.relay {
				fixtureBackend = server.URL
			}
			t.Setenv("HERMES_MCP_FIXTURE_BACKEND", fixtureBackend)
			d := &Daemon{
				client: NewClient(server.URL), logger: logger,
				workspaces: make(map[string]*workspaceState), activeEnvRoots: make(map[string]int),
				activeStores: make(map[string]int),
				runtimeIndex: map[string]Runtime{"test-rt": {ID: "test-rt", Provider: "hermes"}},
				cfg: Config{
					WorkspacesRoot: t.TempDir(), AgentTimeout: 10 * time.Second, ServerBaseURL: server.URL,
					Agents: map[string]AgentEntry{"hermes": {Path: fake}},
				},
			}
			if tc.relay {
				attachMCPMountDaemon(t, hub, d, server.URL)
			}
			config, err := json.Marshal(map[string]string{"url": server.URL + "/mcp"})
			if err != nil {
				t.Fatal(err)
			}
			task := Task{
				ID: "test-task", WorkspaceID: "test-ws", RuntimeID: "test-rt", IssueID: "test-issue",
				AgentID: "test-agent", AuthToken: "mat_test_fixture",
				Agent: &AgentData{
					ID: "test-agent", Name: "test", CustomEnv: map[string]string{"HERMES_HOME": profile},
					WorkspaceMCPRelay: tc.relay, MattermostMCP: true,
					RestrictedWorkspaceMCP: []protocol.RestrictedWorkspaceMCP{
						{Name: "issues", Config: config, Tools: []string{"search_issues"}},
					},
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			result, err := d.runTask(ctx, task, "hermes", 0, logger)
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != "completed" {
				t.Fatalf("ACP session did not complete: %+v", result)
			}
			var discovered []string
			if err := json.Unmarshal([]byte(result.Comment), &discovered); err != nil {
				t.Fatalf("decode ACP discovery result %q: %v", result.Comment, err)
			}
			if want := []string{"codegraph", "list_channels", "post_to_channel", "reply_in_thread", "search_issues"}; !slices.Equal(discovered, want) {
				t.Fatalf("ACP session discovered %q, want %q", discovered, want)
			}
		})
	}
}

func hermesMCPMountServerFixture(t *testing.T, hub *daemonws.Hub) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+protocol.MattermostMCPPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mat_test_fixture" {
			t.Error("wrong run credential")
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"reply_in_thread"},{"name":"post_to_channel"},{"name":"list_channels"}]}}`)
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"search_issues"},{"name":"create_issue"}]}}`)
	})
	mux.HandleFunc("GET /api/daemon/ws", func(w http.ResponseWriter, r *http.Request) {
		hub.HandleWebSocket(w, r, daemonws.ClientIdentity{RuntimeIDs: []string{"test-rt"}})
	})
	mux.HandleFunc("POST "+protocol.WorkspaceMCPRelayPath+"/{server}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mat_test_fixture" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		resp, err := hub.CallWorkspaceMCP(r.Context(), protocol.WorkspaceMCPRelayRequest{
			TaskID: "test-task", RuntimeID: "test-rt", TokenHash: auth.HashToken("mat_test_fixture"),
			Server: r.PathValue("server"), Method: r.Method, Body: body,
		})
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(resp.Status)
		_, _ = w.Write(resp.Body)
	})
	mux.HandleFunc("POST /api/daemon/tasks/{task}/workspace-mcp/{request}/result", func(w http.ResponseWriter, r *http.Request) {
		var resp protocol.WorkspaceMCPRelayResponse
		if err := json.NewDecoder(r.Body).Decode(&resp); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		resp.ID, resp.TaskID, resp.RuntimeID = r.PathValue("request"), r.PathValue("task"), "test-rt"
		if err := hub.CompleteWorkspaceMCP(resp); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func attachMCPMountDaemon(t *testing.T, hub *daemonws.Hub, d *Daemon, baseURL string) {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(baseURL, "http")+"/api/daemon/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.readTaskWakeupMessages(ws, nil)
	}()
	t.Cleanup(func() {
		_ = ws.Close()
		<-done
	})
	deadline := time.Now().Add(time.Second)
	for hub.RuntimeConnectionCount("test-rt") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("MCP relay fixture did not register the runtime")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHermesWorkspaceMCPMountACPFixture(t *testing.T) {
	if !slices.Contains(os.Args, "hermes-mcp-mount-fixture") {
		t.Skip("ACP fixture subprocess")
	}
	// stdout belongs to ACP. Let TestMain clean up the subprocess home normally.
	defer os.Stdout.Close()
	if err := serveHermesMCPMountACP(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		t.Fail()
	}
}

func serveHermesMCPMountACP() error {
	input, output := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	reply := func(id json.RawMessage, result map[string]any) error {
		return output.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	var discovered []string
	for {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				MCPServers []struct {
					Name    string
					Command string
					URL     string
					Headers []struct{ Name, Value string }
				}
			}
		}
		if err := input.Decode(&req); err != nil {
			return err
		}
		switch req.Method {
		case "initialize":
			if err := reply(req.ID, map[string]any{"protocolVersion": 1}); err != nil {
				return err
			}
		case "session/new":
			servers, err := readHermesMCPMountConfig(os.Getenv("HERMES_HOME"))
			if err != nil {
				return err
			}
			for _, server := range req.Params.MCPServers {
				if backend := os.Getenv("HERMES_MCP_FIXTURE_BACKEND"); backend != "" &&
					server.Name == "issues" && server.URL != backend+"/api/tasks/mcp/issues" {
					return fmt.Errorf("workspace MCP must use the Multica endpoint, got %q", server.URL)
				}
				headers := make(map[string]string, len(server.Headers))
				for _, header := range server.Headers {
					headers[header.Name] = header.Value
				}
				servers[server.Name] = hermesMCPMountServer{Command: server.Command, URL: server.URL, Headers: headers}
			}
			discovered, err = discoverHermesMCPMountTools(servers)
			if err != nil {
				return err
			}
			if err := reply(req.ID, map[string]any{"sessionId": "fixture-session"}); err != nil {
				return err
			}
		case "session/prompt":
			data, err := json.Marshal(discovered)
			if err != nil {
				return err
			}
			if err := output.Encode(map[string]any{
				"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
					"sessionId": "fixture-session", "update": map[string]any{
						"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": string(data)},
					},
				},
			}); err != nil {
				return err
			}
			return reply(req.ID, map[string]any{"stopReason": "end_turn"})
		}
	}
}

type hermesMCPMountServer struct {
	Command string
	URL     string
	Headers map[string]string
}

func readHermesMCPMountConfig(home string) (map[string]hermesMCPMountServer, error) {
	data, err := os.ReadFile(filepath.Join(home, "config.yaml"))
	if err != nil {
		return nil, err
	}
	var config struct {
		Servers map[string]hermesMCPMountServer `yaml:"mcp_servers"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	if config.Servers == nil {
		config.Servers = make(map[string]hermesMCPMountServer)
	}
	return config.Servers, nil
}

func discoverHermesMCPMountTools(servers map[string]hermesMCPMountServer) ([]string, error) {
	client := &http.Client{Timeout: 3 * time.Second}
	var discovered []string
	for name, server := range servers {
		if server.Command != "" {
			discovered = append(discovered, name)
			continue
		}
		tools, err := listHermesMCPMountTools(client, server)
		if err != nil {
			return nil, fmt.Errorf("discover fixture MCP server %s: %w", name, err)
		}
		discovered = append(discovered, tools...)
	}
	slices.Sort(discovered)
	return discovered, nil
}

func listHermesMCPMountTools(client *http.Client, server hermesMCPMountServer) ([]string, error) {
	req, err := http.NewRequest(http.MethodPost, server.URL,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		return nil, err
	}
	for name, value := range server.Headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tools/list returned HTTP %d", res.StatusCode)
	}
	var response struct {
		Result struct {
			Tools []struct{ Name string }
		}
	}
	if err := json.NewDecoder(res.Body).Decode(&response); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(response.Result.Tools))
	for _, tool := range response.Result.Tools {
		names = append(names, tool.Name)
	}
	return names, nil
}
