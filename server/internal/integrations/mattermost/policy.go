package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/channel"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Absent means legacy inbound replies only. A present empty array denies
// every group send. Invalid data must never select legacy behavior.
type ChannelPermission struct {
	ChannelID          string `json:"channel_id"`
	AllowThreadReplies bool   `json:"allow_thread_replies"`
	AllowChannelPosts  bool   `json:"allow_channel_posts"`
}

type MemberChannel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type PolicyStore interface {
	GetChannelInstallation(context.Context, db.GetChannelInstallationParams) (db.ChannelInstallation, error)
	RecordChannelInboundDrop(context.Context, db.RecordChannelInboundDropParams) error
}

type deliveryPolicy struct {
	store PolicyStore
	id    pgtype.UUID
	appID string
}

func policyFor(store PolicyStore, id pgtype.UUID, raw []byte) deliveryPolicy {
	var cfg installConfig
	_ = json.Unmarshal(raw, &cfg)
	return deliveryPolicy{store: store, id: id, appID: cfg.AppID}
}

var (
	errPolicy  = errors.New("mattermost: cannot verify channel permissions")
	errUnknown = errors.New("mattermost: channel not allowed")
	errThread  = errors.New("mattermost: thread replies are disabled")
	errPost    = errors.New("mattermost: new channel posts are disabled")
	errLong    = errors.New("mattermost: this message needs multiple posts but thread replies are disabled; shorten the message")
)

func ReadPolicy(raw []byte) ([]ChannelPermission, error) {
	var cfg struct {
		Policy json.RawMessage `json:"channel_policy"`
		AppID  string          `json:"app_id"`
	}
	if json.Unmarshal(raw, &cfg) != nil || cfg.AppID == "" {
		return nil, errPolicy
	}
	if len(cfg.Policy) == 0 {
		return nil, nil
	}
	var permissions []ChannelPermission
	if json.Unmarshal(cfg.Policy, &permissions) != nil || permissions == nil {
		return nil, errPolicy
	}
	seen := make(map[string]bool, len(permissions))
	for _, p := range permissions {
		if p.ChannelID == "" || seen[p.ChannelID] {
			return nil, errPolicy
		}
		seen[p.ChannelID] = true
	}
	return permissions, nil
}

// Only the normalized inbound event or its task delivery can supply an
// origin. Explicit sends cannot claim the DM or legacy reply exception.
type replyOrigin struct {
	kind      channel.ChatType
	messageID string
}

func (p deliveryPolicy) authorize(ctx context.Context, channelID, root string, origin *replyOrigin, multipart bool) (string, error) {
	if p.store == nil || p.appID == "" || channelID == "" {
		return "", errPolicy
	}
	row, err := p.store.GetChannelInstallation(ctx, db.GetChannelInstallationParams{ID: p.id, ChannelType: string(TypeMattermost)})
	if err != nil || row.Status != "active" || DecodePublicConfig(row.Config).AppID != p.appID {
		return "", errPolicy
	}
	if origin != nil {
		switch origin.kind {
		case channel.ChatTypeP2P:
			return root, nil
		case channel.ChatTypeGroup:
			if origin.messageID == "" || root == "" {
				return "", errUnknown
			}
		default:
			return "", errUnknown
		}
	}
	permissions, err := ReadPolicy(row.Config)
	if err != nil {
		return "", err
	}
	if permissions == nil && origin != nil {
		return root, nil
	}
	for _, grant := range permissions {
		if grant.ChannelID != channelID {
			continue
		}
		if root != "" && !grant.AllowThreadReplies {
			// Only a mention on the root itself may fall back to a new post.
			if origin == nil || root != origin.messageID || !grant.AllowChannelPosts {
				return "", errThread
			}
			root = ""
		}
		if root == "" && !grant.AllowChannelPosts {
			return "", errPost
		}
		if multipart && !grant.AllowThreadReplies {
			return "", errLong
		}
		return root, nil
	}
	return "", errUnknown
}

func (p deliveryPolicy) recordRefusal(ctx context.Context, channelID string, origin *replyOrigin, err error) {
	if p.store == nil || origin == nil {
		return
	}
	reason := "unavailable"
	switch err {
	case errThread:
		reason = "threads"
	case errPost:
		reason = "posts"
	case errLong:
		reason = "length"
	case errUnknown:
		reason = "channel"
	}
	_ = p.store.RecordChannelInboundDrop(ctx, db.RecordChannelInboundDropParams{
		InstallationID: p.id, ChannelType: string(TypeMattermost), ChannelChatID: nullText(channelID),
		ChannelMessageID: nullText(origin.messageID), EventType: "reply_denied", DropReason: reason,
	})
}

func (c *restClient) memberChannels(ctx context.Context) ([]MemberChannel, error) {
	var raw []struct {
		ID          string `json:"id"`
		Type        string `json:"type"`
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
		DeleteAt    int64  `json:"delete_at"`
	}
	if err := c.do(ctx, http.MethodGet, "/users/me/channels", nil, &raw); err != nil || raw == nil {
		return nil, errors.New("mattermost: cannot verify bot membership")
	}
	channels := make([]MemberChannel, 0, len(raw))
	for _, ch := range raw {
		if ch.DeleteAt != 0 || ch.ID == "" || (ch.Type != "O" && ch.Type != "P" && ch.Type != "G") {
			continue
		}
		name := strings.TrimSpace(ch.DisplayName)
		if name == "" {
			name = ch.Name
		}
		if name == "" || strings.Contains(name, c.token) || strings.Contains(ch.ID, c.token) {
			continue
		}
		channels = append(channels, MemberChannel{ID: ch.ID, Name: name})
	}
	return channels, nil
}

func (s *InstallService) MemberChannels(ctx context.Context, inst db.ChannelInstallation) ([]MemberChannel, error) {
	creds, err := decodeCredentials(inst.Config, s.box.Open)
	if err != nil || creds.AccessToken == "" {
		return nil, errors.New("mattermost: bot unavailable")
	}
	return newRESTClient(creds.ServerURL, creds.AccessToken, s.httpClient).memberChannels(ctx)
}
