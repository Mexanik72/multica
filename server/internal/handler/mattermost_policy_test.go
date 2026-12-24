package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/integrations/mattermost"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestMattermostClaimOnlyAdvertisesActiveBot(t *testing.T) {
	previous := testHandler.MattermostInstall
	testHandler.MattermostInstall = &mattermost.InstallService{}
	t.Cleanup(func() { testHandler.MattermostInstall = previous })
	for _, status := range []string{"active", "revoked", "absent"} {
		t.Run(status, func(t *testing.T) {
			runtime := dbfx.Runtime(t, "hermes", testutil.Cols{"runtime_mode": "local", "provider": "hermes"})
			agent := dbfx.Agent(t, "bot", runtime, testutil.Cols{"runtime_mode": "local"})
			if status != "absent" {
				dbfx.Insert(t, "channel_installation", testutil.Cols{
					"workspace_id": testWorkspaceID, "agent_id": agent, "channel_type": "mattermost", "status": status, "installer_user_id": testUserID,
					"config": []byte(`{"app_id":"` + agent + `","access_token_encrypted":"private-ciphertext"}`),
				})
			}
			dbfx.Task(t, agent, testutil.Cols{"runtime_id": runtime, "issue_id": dbfx.Issue(t, "Mattermost tools")})
			req := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/", nil), "runtimeId", runtime)
			resp := testutil.Call(t, testHandler.ClaimTaskByRuntime, req).Want(http.StatusOK)
			var claim struct{ Task *AgentTaskResponse }
			resp.JSON(&claim)
			if claim.Task == nil || claim.Task.Agent == nil || claim.Task.Agent.MattermostMCP != (status == "active") {
				t.Fatal("wrong MCP capability")
			}
			if strings.Contains(resp.Body.String(), "private-ciphertext") {
				t.Fatal("credential included in task claim")
			}
		})
	}
}
