package handler

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	"github.com/multica-ai/multica/server/internal/integrations/mattermost"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestMattermostDiscussionClaim(t *testing.T) {
	for _, tc := range []struct {
		name                string
		linkedIssue, revoke bool
	}{
		{name: "standalone mention"},
		{name: "issue thread", linkedIssue: true},
		{name: "revoked while queued", linkedIssue: true, revoke: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := dbfx.Runtime(t, "discussion", testutil.Cols{"runtime_mode": "local", "provider": "hermes"})
			agent := dbfx.Agent(t, "discussion bot", runtime, testutil.Cols{"runtime_mode": "local"})
			app := uuid.NewString()
			config := fmt.Sprintf(`{"app_id":%q,"channel_policy":[{"channel_id":"dev","allow_thread_replies":true,"dialog":"everyone","discussion_owner":%q}]}`, app, testUserID)
			id := dbfx.Insert(t, "channel_installation", testutil.Cols{
				"workspace_id": testWorkspaceID, "agent_id": agent, "channel_type": "mattermost", "status": "active", "installer_user_id": testUserID, "config": []byte(config),
			})
			issue := dbfx.Issue(t, "Source issue", testutil.Cols{"description": "Description of the source issue"})
			dbfx.Comment(t, issue, "Internal discussion text")
			dbfx.Comment(t, issue, "Removed message", testutil.Cols{"deleted_at": testutil.Raw("NOW()")})
			dbfx.InsertNoID(t, "mattermost_issue_thread", testutil.Cols{"installation_id": id, "channel_id": "dev", "root_id": "root", "issue_id": issue, "app_id": app}, "installation_id=$1", id)
			root := "root"
			if !tc.linkedIssue {
				root = ""
			}
			msg := channel.InboundMessage{MessageID: "input", EventID: "input", Type: channel.MsgTypeText, Text: "What changed?", AddressedToBot: true,
				Source: channel.Source{ChannelType: mattermost.TypeMattermost, ChatType: channel.ChatTypeGroup, ChatID: "dev", ThreadID: root, SenderID: "outside"},
				Raw:    []byte(fmt.Sprintf(`{"app_id":%q,"sender_name":"Alex"}`, app))}
			if tc.linkedIssue {
				msg.Raw = []byte(fmt.Sprintf(`{"app_id":%q,"sender_name":"Alex","bot_root":"Build ready for review"}`, app))
			}
			h := testHandler
			r := engine.NewRouter(h.IssueService, h.TaskService, h.Queries, engine.RouterConfig{})
			r.Register(mattermost.TypeMattermost, mattermost.NewMattermostResolverSet(h.Queries, dbfx.Pool, nil, nil))
			dbfx.Cleanup(t, "DELETE FROM chat_session WHERE agent_id=$1", agent)
			dbfx.Cleanup(t, "DELETE FROM chat_message WHERE chat_session_id IN (SELECT id FROM chat_session WHERE agent_id=$1)", agent)
			dbfx.Cleanup(t, "DELETE FROM channel_chat_context_generation WHERE chat_session_id IN (SELECT id FROM chat_session WHERE agent_id=$1)", agent)
			dbfx.Cleanup(t, "DELETE FROM channel_chat_session_binding WHERE installation_id=$1", id)
			dbfx.Cleanup(t, testutil.DeleteTasksWhere("agent_id=$1"), agent)
			dbfx.Cleanup(t, "DELETE FROM channel_task_delivery WHERE installation_id=$1", id)
			dbfx.Cleanup(t, "DELETE FROM channel_inbound_message_dedup WHERE installation_id=$1", id)
			// A pre-upgrade policy can grant both sends and already have a
			// linked member. Neither grants the right to start a conversation.
			dbfx.Insert(t, "channel_user_binding", testutil.Cols{
				"workspace_id": testWorkspaceID, "multica_user_id": testUserID, "installation_id": id,
				"channel_type": "mattermost", "channel_user_id": "linked",
			})
			legacy := fmt.Sprintf(`{"app_id":%q,"channel_policy":[{"channel_id":"dev","allow_thread_replies":true,"allow_channel_posts":true}]}`, app)
			dbfx.Exec(t, "UPDATE channel_installation SET config=$1 WHERE id=$2", []byte(legacy), id)
			for _, kind := range []channel.ChatType{channel.ChatTypeP2P, channel.ChatTypeGroup} {
				disabled := msg
				disabled.Source.SenderID = "linked"
				disabled.Source.ChatType = kind
				disabled.MessageID = "disabled-" + string(kind)
				if err := r.Handle(t.Context(), disabled); err != nil {
					t.Fatal(err)
				}
			}
			if got := dbfx.Count(t, "SELECT count(*) FROM chat_session WHERE agent_id=$1", agent); got != 0 {
				t.Fatalf("disabled channel or DM opened %d sessions", got)
			}
			dbfx.Exec(t, "UPDATE channel_installation SET config=$1 WHERE id=$2", []byte(config), id)
			for range 2 {
				if err := r.Handle(t.Context(), msg); err != nil {
					t.Fatal(err)
				}
			}
			r.Drain(t.Context())
			if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue t JOIN channel_task_delivery d ON t.id=d.task_id
				WHERE t.agent_id=$1 AND t.originator_user_id=$2 AND t.initiator_user_id IS NULL AND t.originator_source='trigger_owner'
				AND d.channel_sender_id='outside'`, agent, testUserID); got != 1 {
				t.Fatalf("want exactly one channel-triggered run, got %d", got)
			}
			req := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/", nil), "runtimeId", runtime)
			if tc.revoke {
				dbfx.Exec(t, "UPDATE channel_installation SET config=$1 WHERE id=$2", []byte(legacy), id)
			}
			var claim struct{ Task *AgentTaskResponse }
			testutil.Call(t, h.ClaimTaskByRuntime, req).Want(http.StatusOK).JSON(&claim)
			if tc.revoke {
				if claim.Task != nil || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1 AND status='cancelled'", agent) != 1 {
					t.Fatal("revoked task was not cancelled")
				}
				return
			}
			if claim.Task == nil {
				t.Fatal("missing chat task")
			}
			prompt := claim.Task.ChatMessage
			for _, text := range []string{"What changed?", "Alex", "outside", "[[MULTICA_SILENT]]"} {
				if !strings.Contains(prompt, text) {
					t.Fatalf("missing %q in prompt: %s", text, prompt)
				}
			}
			for _, text := range []string{issue, "Build ready for review", "Internal discussion text", "Source issue", "Description of the source issue"} {
				if strings.Contains(prompt, text) != tc.linkedIssue {
					t.Fatalf("wrong issue context: %q", prompt)
				}
			}
			if strings.Contains(prompt, "Removed message") {
				t.Fatal("deleted comment reached the agent")
			}
		})
	}
}
