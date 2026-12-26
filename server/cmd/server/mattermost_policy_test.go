package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
)

func TestMattermostAdminTask(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	f := dbfx.New(testPool, testWorkspaceID, testUserID)
	f.WorkspaceID = f.Workspace(t, "Channel policy", "mm-"+uuid.NewString())
	f.Member(t, f.WorkspaceID, f.UserID, "admin")
	runtimeID := f.Runtime(t, "Policy")
	agentID := f.Agent(t, "Policy", runtimeID)
	taskID := f.Task(t, agentID, dbfx.Cols{"runtime_id": runtimeID, "status": "running", "originator_user_id": f.UserID, "accountable_user_id": f.UserID})
	token := mintInboxTaskToken(t, f, taskID, agentID)
	t.Setenv("MULTICA_MATTERMOST_SECRET_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	router := NewRouter(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil)
	prefix := "/api/workspaces/" + f.WorkspaceID + "/mattermost/"
	path := prefix + "installations/" + uuid.NewString()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", prefix + "installations", 200},
		{"POST", prefix + "install?agent_id=" + agentID, 403},
		{"DELETE", path, 403},
		{"PUT", path + "/policy", 403},
	} {
		t.Run(tc.method, func(t *testing.T) {
			req := dbfx.WithHeaders(dbfx.JSONRequest(tc.method, tc.path, "{}"), "Authorization", "Bearer "+token, "X-Actor-Source", "user")
			dbfx.Call(t, router.ServeHTTP, req).Want(tc.want)
		})
	}
}

func TestMattermostRunTools(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	f := dbfx.New(testPool, testWorkspaceID, testUserID)
	f.WorkspaceID = f.Workspace(t, "Channel tools", "mm-"+uuid.NewString())
	f.Member(t, f.WorkspaceID, f.UserID, "owner")
	runtimeID := f.Runtime(t, "Tools")
	agentID := f.Agent(t, "Tools", runtimeID)
	issueID := f.Issue(t, "Discussion")
	run := func(id string) string {
		taskID := f.Task(t, id, dbfx.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "running", "originator_user_id": f.UserID, "accountable_user_id": f.UserID})
		return mintInboxTaskToken(t, f, taskID, id)
	}
	token := run(agentID)
	other := run(f.Agent(t, "Other", runtimeID))
	t.Setenv("MULTICA_MATTERMOST_SECRET_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	router := NewRouter(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil)
	prefix := "/api/workspaces/" + f.WorkspaceID + "/mattermost/"
	const channelID = "abcdefghijklmnopqrstuvwxy1"
	const root = "abcdefghijklmnopqrstuvwxy2"
	const nested = "abcdefghijklmnopqrstuvwxy3"
	const foreign = "abcdefghijklmnopqrstuvwxy4"
	secret := uuid.NewString()
	var posted []map[string]string
	var offline atomic.Bool
	var bot atomic.Value
	bot.Store("bot")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			t.Error("missing bot credential")
		}
		switch r.URL.Path {
		case "/api/v4/users/me":
			fmt.Fprintf(w, `{"id":%q,"username":"helper","is_bot":true}`, bot.Load())
		case "/api/v4/users/me/channels":
			if offline.Load() {
				http.Error(w, secret, 503)
				return
			}
			fmt.Fprintf(w, `[{"id":%q,"type":"O","display_name":"Engineering"},{"id":%q,"type":"P","name":"support"},{"id":"direct","type":"D"}]`, channelID, foreign)
		case "/api/v4/posts/" + nested:
			fmt.Fprintf(w, `{"id":%q,"channel_id":%q,"root_id":%q}`, nested, channelID, root)
		case "/api/v4/posts/" + root:
			fmt.Fprintf(w, `{"id":%q,"channel_id":%q}`, root, channelID)
		case "/api/v4/posts/" + foreign:
			fmt.Fprintf(w, `{"id":%q,"channel_id":%q}`, foreign, foreign)
		case "/api/v4/posts":
			var post map[string]string
			if err := json.NewDecoder(r.Body).Decode(&post); err != nil {
				t.Error(err)
			}
			posted = append(posted, post)
			fmt.Fprintf(w, `{"id":%q}`, root)
		default:
			http.Error(w, secret, 404)
		}
	}))
	defer server.Close()
	call := func(method, path, bearer string, body any, status int) string {
		t.Helper()
		req := dbfx.WithHeaders(dbfx.JSONRequest(method, path, body), "Authorization", "Bearer "+bearer, "X-Agent-ID", agentID, "X-Workspace-ID", f.WorkspaceID)
		res := dbfx.Call(t, router.ServeHTTP, req).Want(status)
		if strings.Contains(res.Body.String(), secret) || strings.Contains(res.Body.String(), "access_token") {
			t.Fatal("bot credential leaked")
		}
		return res.Body.String()
	}
	const endpoint = "/api/mattermost/mcp"
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	call("POST", endpoint, token, list, 403)
	register := func() string {
		var inst struct{ ID string }
		response := call("POST", prefix+"install?agent_id="+agentID, testToken, map[string]string{"server_url": server.URL, "access_token": secret}, 200)
		if json.Unmarshal([]byte(response), &inst) != nil || inst.ID == "" {
			t.Fatal("missing installation")
		}
		return inst.ID
	}
	id := register()
	t.Cleanup(func() { f.Exec(t, "DELETE FROM channel_installation WHERE id=$1", id) })
	path := prefix + "installations/" + id + "/policy"
	if body := call("GET", path, testToken, nil, 200); !strings.Contains(body, `"configured":true`) || !strings.Contains(body, `"channels":[]`) || !strings.Contains(body, `"direct_messages":false`) {
		t.Fatal("new installations must deny every channel")
	}
	call("POST", endpoint, other, list, 403)
	req := dbfx.WithHeaders(dbfx.JSONRequest("POST", endpoint, list), "Authorization", "Bearer "+token, "X-Workspace-ID", testWorkspaceID)
	dbfx.Call(t, router.ServeHTTP, req).Want(403)
	call("PUT", path, testToken, `{"channels":[{"channel_id":"direct","allow_channel_posts":true}]}`, 400)
	f.Exec(t, "UPDATE member SET role='member' WHERE workspace_id=$1 AND user_id=$2", f.WorkspaceID, f.UserID)
	if body := call("GET", path, testToken, nil, 200); strings.Contains(body, foreign) {
		t.Fatal("member saw unconfigured channels")
	}
	call("PUT", path, testToken, `{"channels":[]}`, 403)
	f.Exec(t, "UPDATE member SET role='admin' WHERE workspace_id=$1 AND user_id=$2", f.WorkspaceID, f.UserID)
	call("POST", endpoint, testToken, list, 403)
	if body := call("POST", endpoint, token, list, 200); !strings.Contains(body, "reply_in_thread") || !strings.Contains(body, "post_to_channel") || !strings.Contains(body, "list_channels") {
		t.Fatal("missing tools")
	}
	tool := func(name, args string, allowed bool) string {
		t.Helper()
		raw := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
		before := len(posted)
		result := call("POST", endpoint, token, raw, 200)
		failed := strings.Contains(result, `"isError":true`) || strings.Contains(result, `"error":`)
		if failed == allowed || (!allowed && len(posted) != before) {
			t.Fatalf("%s allowed=%t: %s", name, allowed, result)
		}
		return result
	}
	reply := func(post string, allowed bool) {
		tool("reply_in_thread", fmt.Sprintf(`{"post_id":%q,"message":"answer"}`, post), allowed)
	}
	post := fmt.Sprintf(`{"channel_id":%q,"message":"hello"}`, channelID)
	tool("post_to_channel", post, false)
	for _, threads := range []bool{false, true} {
		for _, posts := range []bool{false, true} {
			body := fmt.Sprintf(`{"channels":[{"channel_id":%q,"allow_thread_replies":%t,"allow_channel_posts":%t}]}`, channelID, threads, posts)
			call("PUT", path, testToken, body, 200)
			if got := tool("list_channels", "{}", true); !strings.Contains(got, channelID) || strings.Contains(got, foreign) {
				t.Fatalf("invalid channel list %s", got)
			}
			tool("post_to_channel", post, posts)
			if posts && posted[len(posted)-1]["root_id"] != "" {
				t.Fatal("channel post got a thread")
			}
			for _, p := range []string{root, nested} {
				reply(p, threads)
				if threads && posted[len(posted)-1]["root_id"] != root {
					t.Fatal("wrong root")
				}
			}
		}
	}
	reply(foreign, false)
	reply("abcdefghijklmnopqrstuvwxy5", false)
	discuss := fmt.Sprintf(`{"channels":[{"channel_id":%q,"allow_channel_posts":true,"allow_thread_replies":true,"dialog":"everyone"}]}`, channelID)
	call("PUT", path, testToken, strings.Replace(discuss, `"allow_thread_replies":true`, `"allow_thread_replies":false`, 1), 400)
	offline.Store(true)
	call("PUT", path, testToken, discuss, 503)
	offline.Store(false)
	call("PUT", path, testToken, strings.Replace(discuss, `"dialog":"everyone"`, `"dialog":"unknown"`, 1), 400)
	call("PUT", path, testToken, strings.Replace(discuss, `"dialog":"everyone"`, `"dialog":"everyone","discussion_owner":"other"`, 1), 400)
	discuss = strings.Replace(discuss, `{"channels"`, `{"direct_messages":true,"channels"`, 1)
	call("PUT", path, testToken, discuss, 200)
	f.Cleanup(t, "DELETE FROM mattermost_issue_thread WHERE installation_id=$1", id)
	checkLinks := func(want int) {
		t.Helper()
		if got := f.Count(t, "SELECT count(*) FROM mattermost_issue_thread WHERE installation_id=$1 AND channel_id=$2 AND root_id=$3 AND issue_id=$4", id, channelID, root, issueID); got != want {
			t.Fatalf("got %d links, want %d", got, want)
		}
	}
	reply(nested, true)
	checkLinks(0)
	tool("post_to_channel", post, true)
	checkLinks(1)
	tool("post_to_channel", strings.TrimSuffix(post, "}")+`,"root_id":"override"}`, false)
	tool("reply_in_thread", fmt.Sprintf(`{"post_id":%q,"agent_id":%q,"message":"answer"}`, nested, agentID), false)
	register()
	if got := call("GET", path, testToken, nil, 200); !strings.Contains(got, `"direct_messages":true`) || !strings.Contains(got, `"dialog":"everyone"`) || strings.Contains(got, "discussion_owner") {
		t.Fatal("reconnecting the same bot must retain conversation settings without exposing trigger ownership")
	}
	reply(root, true)
	if body := call("GET", path, token, nil, 200); strings.Contains(body, foreign) {
		t.Fatal("unexpected access to unconfigured channel")
	}
	offline.Store(true)
	if got := call("GET", path, testToken, nil, 200); !strings.Contains(got, `"unreachable":true`) {
		t.Fatal("missing outage state")
	}
	call("PUT", path, testToken, `{"channels":[]}`, 200)
	call("PUT", path, testToken, fmt.Sprintf(`{"channels":[{"channel_id":%q,"allow_channel_posts":true}]}`, channelID), 503)
	offline.Store(false)
	f.Exec(t, "UPDATE channel_installation SET config = config - 'channel_policy' WHERE id = $1", id)
	register()
	if body := call("GET", path, testToken, nil, 200); !strings.Contains(body, `"configured":false`) {
		t.Fatal("lost legacy state on reconnect")
	}
	reply(root, false)
	tool("post_to_channel", post, false)
	call("PUT", path, testToken, fmt.Sprintf(`{"channels":[{"channel_id":%q,"allow_channel_posts":true}]}`, channelID), 200)
	bot.Store("replacement")
	register()
	tool("post_to_channel", post, false)
	call("PUT", path, testToken, `{"channels":[]}`, 200)
	if register() != id {
		t.Fatal("reconnect changed installation")
	}
	reply(root, false)
	got := call("GET", path, token, nil, 200)
	if !strings.Contains(got, `"configured":true`) || !strings.Contains(got, `"channels":[]`) || !strings.Contains(got, `"direct_messages":false`) {
		t.Fatalf("empty policy lost: %s", got)
	}
	call("DELETE", prefix+"installations/"+id, testToken, nil, 204)
	call("POST", endpoint, token, list, 403)
}
