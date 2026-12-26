package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

var mattermostID = regexp.MustCompile(`^[a-z0-9]{26}$`)

type ToolStore interface {
	PolicyStore
	RecordMattermostIssueThread(context.Context, db.RecordMattermostIssueThreadParams) error
}

func (s *InstallService) CallTool(ctx context.Context, store ToolStore, inst db.ChannelInstallation, taskID pgtype.UUID, name string, args map[string]string) (string, error) {
	permissions, err := ReadPolicy(inst.Config)
	if err != nil {
		return "", err
	}
	creds, err := decodeCredentials(inst.Config, s.box.Open)
	if err != nil || creds.AccessToken == "" {
		return "", errors.New("mattermost: cannot load bot credentials")
	}
	rest := newRESTClient(creds.ServerURL, creds.AccessToken, s.httpClient)
	invalid := errors.New("mattermost: invalid tool or arguments")
	if name == "list_channels" {
		if len(args) != 0 {
			return "", invalid
		}
		if permissions == nil {
			return `{"configured":false,"channels":[]}`, nil
		}
		members, err := rest.memberChannels(ctx)
		if err != nil {
			return "", err
		}
		names := map[string]string{}
		for _, c := range members {
			names[c.ID] = c.Name
		}
		type item struct {
			ChannelPermission
			Name   string `json:"name"`
			Member bool   `json:"member"`
		}
		rows := make([]item, 0, len(permissions))
		for _, p := range permissions {
			n, member := names[p.ChannelID]
			if !member {
				p.AllowThreadReplies = false
				p.AllowChannelPosts = false
				p.Dialog = DialogOff
			}
			rows = append(rows, item{p, n, member})
		}
		data, _ := json.Marshal(map[string]any{"configured": true, "channels": rows})
		return string(data), nil
	}
	if len(args) != 2 || strings.TrimSpace(args["message"]) == "" {
		return "", invalid
	}
	out := channel.OutboundMessage{Text: args["message"]}
	switch name {
	case "reply_in_thread":
		id := args["post_id"]
		if !mattermostID.MatchString(id) {
			return "", invalid
		}
		post, err := rest.GetPost(ctx, id)
		if err != nil || post.ID != id || post.DeleteAt != 0 || !mattermostID.MatchString(post.ChannelID) {
			return "", errors.New("mattermost: post not found or inaccessible")
		}
		out.ChatID = post.ChannelID
		out.ThreadID = replyRoot(post.RootID, post.ID)
		if !mattermostID.MatchString(out.ThreadID) || strings.Contains(out.ThreadID, creds.AccessToken) {
			return "", invalid
		}
	case "post_to_channel":
		out.ChatID = args["channel_id"]
		if !mattermostID.MatchString(out.ChatID) {
			return "", invalid
		}
	default:
		return "", invalid
	}
	members, err := rest.memberChannels(ctx)
	if err != nil {
		return "", err
	}
	member := false
	for _, c := range members {
		if c.ID == out.ChatID {
			member = true
			break
		}
	}
	if !member {
		return "", errUnknown
	}
	result, err := newSender(rest, policyFor(store, inst.ID, inst.Config)).Send(ctx, out)
	s.logger.InfoContext(ctx, "mattermost tool delivery", "task_id", util.UUIDToString(taskID), "installation_id", util.UUIDToString(inst.ID), "channel_id", out.ChatID, "root_id", out.ThreadID, "post_ids", result.MessageIDs, "success", err == nil)
	// A later chunk can fail after the root has already become visible.
	if name == "post_to_channel" && len(result.MessageIDs) > 0 && DiscussionOwner(inst.Config, out.ChatID).Valid {
		linkErr := store.RecordMattermostIssueThread(ctx, db.RecordMattermostIssueThreadParams{
			WorkspaceID: inst.WorkspaceID, InstallationID: inst.ID, AppID: DecodePublicConfig(inst.Config).AppID,
			ChannelID: out.ChatID, RootID: result.MessageIDs[0], TaskID: taskID,
		})
		if linkErr != nil {
			return "", errors.New("mattermost: post already published but its discussion could not be linked; do not retry")
		}
	}
	if err != nil {
		if len(result.MessageIDs) > 0 {
			return "", fmt.Errorf("mattermost: %d parts already posted; check delivery before retrying: %w", len(result.MessageIDs), err)
		}
		return "", err
	}
	data, _ := json.Marshal(map[string]any{"post_ids": result.MessageIDs, "channel_id": out.ChatID})
	return string(data), nil
}
