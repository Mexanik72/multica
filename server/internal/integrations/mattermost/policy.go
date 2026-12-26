package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	DialogOff      = "off"
	DialogLinked   = "linked"
	DialogEveryone = "everyone"
)

type ChannelPermission struct {
	ChannelID          string `json:"channel_id"`
	AllowThreadReplies bool   `json:"allow_thread_replies"`
	AllowChannelPosts  bool   `json:"allow_channel_posts"`
	Dialog             string `json:"dialog,omitempty"`
}

func allowsConversation(config []byte, kind channel.ChatType, channelID string) bool {
	if kind == channel.ChatTypeP2P {
		var cfg installConfig
		return json.Unmarshal(config, &cfg) == nil && cfg.DirectMessages
	}
	if kind != channel.ChatTypeGroup {
		return false
	}
	grants, err := ReadPolicy(config)
	if err != nil {
		return false
	}
	for _, g := range grants {
		if g.ChannelID != channelID {
			continue
		}
		return (g.Dialog == DialogLinked && (g.AllowThreadReplies || g.AllowChannelPosts)) ||
			(g.Dialog == DialogEveryone && DiscussionOwner(config, channelID).Valid)
	}
	return false
}

// Only the server records the human who armed the channel trigger. The
// public policy contains neither this identity nor a way to select it.
type storedGrant struct {
	ChannelPermission
	Owner string `json:"discussion_owner,omitempty"`
}

func DiscussionOwner(config []byte, channelID string) pgtype.UUID {
	var cfg struct {
		Policy []storedGrant `json:"channel_policy"`
	}
	if json.Unmarshal(config, &cfg) != nil {
		return pgtype.UUID{}
	}
	for _, g := range cfg.Policy {
		if g.ChannelID == channelID && g.AllowThreadReplies && g.Dialog == DialogEveryone {
			id, err := util.ParseUUID(g.Owner)
			if err == nil {
				return id
			}
		}
	}
	return pgtype.UUID{}
}

func EncodePolicy(config []byte, channels []ChannelPermission, actor string) ([]byte, error) {
	grants := make([]storedGrant, len(channels))
	for i, p := range channels {
		grants[i].ChannelPermission = p
		if p.Dialog == DialogEveryone {
			grants[i].Owner = actor
			if old := DiscussionOwner(config, p.ChannelID); old.Valid {
				grants[i].Owner = util.UUIDToString(old)
			}
		}
	}
	return json.Marshal(grants)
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
	errDialog  = errors.New("mattermost: conversation disabled")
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
// origin. Explicit sends cannot claim an inbound reply.
type replyOrigin struct {
	kind         channel.ChatType
	messageID    string
	triggerOwner string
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
		if origin.triggerOwner != "" && util.UUIDToString(DiscussionOwner(row.Config, channelID)) != origin.triggerOwner {
			return "", errThread
		}
		switch origin.kind {
		case channel.ChatTypeP2P:
			if !allowsConversation(row.Config, origin.kind, channelID) {
				return "", errDialog
			}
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
	if origin != nil && !allowsConversation(row.Config, origin.kind, channelID) {
		return "", errDialog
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
