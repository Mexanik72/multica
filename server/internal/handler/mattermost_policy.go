package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/integrations/mattermost"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type mattermostPolicyResponse struct {
	DirectMessages bool                           `json:"direct_messages"`
	Configured     bool                           `json:"configured"`
	Channels       []mattermost.ChannelPermission `json:"channels"`
	Available      []mattermost.MemberChannel     `json:"available"`
	Unreachable    bool                           `json:"unreachable"`
	LastRefusal    *mattermostRefusal             `json:"last_refusal,omitempty"`
}

type mattermostRefusal struct {
	ChannelID string    `json:"channel_id"`
	Reason    string    `json:"reason"`
	At        time.Time `json:"at"`
}

func (h *Handler) MattermostPolicy(w http.ResponseWriter, r *http.Request) {
	if h.MattermostInstall == nil {
		writeError(w, 503, "mattermost integration not configured")
		return
	}
	ws, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "workspace id")
	if !ok {
		return
	}
	id, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "installationId"), "installation id")
	if !ok {
		return
	}
	ctx := r.Context()
	row, err := h.MattermostInstall.GetInWorkspace(ctx, id, ws)
	if err != nil || row.Status != "active" {
		writeError(w, 404, "active Mattermost installation not found")
		return
	}
	permissions, err := mattermost.ReadPolicy(row.Config)
	if err != nil {
		writeError(w, 500, "cannot read channel permissions")
		return
	}
	var lastRefusal *mattermostRefusal
	refusal, err := h.Queries.LatestMattermostRefusal(ctx, db.LatestMattermostRefusalParams{ID: id, WorkspaceID: ws})
	if err == nil {
		lastRefusal = &mattermostRefusal{ChannelID: refusal.ChannelChatID.String, Reason: refusal.DropReason, At: refusal.ReceivedAt.Time}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 500, "cannot read Mattermost delivery history")
		return
	}
	available, lookupErr := h.MattermostInstall.MemberChannels(ctx, row)
	direct := mattermost.DecodePublicConfig(row.Config).DirectMessages
	if r.Method == http.MethodPut {
		var input struct {
			DirectMessages *bool                          `json:"direct_messages"`
			Channels       []mattermost.ChannelPermission `json:"channels"`
		}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		d.DisallowUnknownFields()
		if d.Decode(&input) != nil || input.Channels == nil {
			writeError(w, 400, "expected a list of channels")
			return
		}
		previous := map[string]mattermost.ChannelPermission{}
		for _, p := range permissions {
			previous[p.ChannelID] = p
		}
		seen := map[string]bool{}
		if input.DirectMessages != nil {
			direct = *input.DirectMessages
		}
		for i, p := range input.Channels {
			if p.ChannelID == "" || seen[p.ChannelID] {
				writeError(w, 400, "invalid or duplicate channel")
				return
			}
			seen[p.ChannelID] = true
			old, exists := previous[p.ChannelID]
			switch p.Dialog {
			case "", mattermost.DialogOff:
				input.Channels[i].Dialog = mattermost.DialogOff
			case mattermost.DialogLinked:
				if !p.AllowThreadReplies && !p.AllowChannelPosts {
					writeError(w, 400, "linked discussions require a reply permission")
					return
				}
			case mattermost.DialogEveryone:
			default:
				writeError(w, 400, "unknown conversation mode")
				return
			}
			if p.Dialog == mattermost.DialogEveryone && !p.AllowThreadReplies {
				writeError(w, 400, "unlinked discussions require thread replies")
				return
			}
			if p.Dialog == mattermost.DialogEveryone && !mattermost.DiscussionOwner(row.Config, p.ChannelID).Valid {
				agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: row.AgentID, WorkspaceID: ws})
				if err != nil || agent.ArchivedAt.Valid || !h.canInvokeAgent(ctx, agent, "member", requestUserID(r), "", uuidToString(ws)) {
					writeError(w, 403, "enabling unlinked discussions requires permission to run this agent")
					return
				}
			}
			// Removing or narrowing access must work even during a Mattermost outage.
			narrow := p.Dialog == "" || p.Dialog == mattermost.DialogOff || p.Dialog == old.Dialog || old.Dialog == mattermost.DialogEveryone
			if exists && (!p.AllowChannelPosts || old.AllowChannelPosts) && (!p.AllowThreadReplies || old.AllowThreadReplies) && narrow {
				continue
			}
			if lookupErr != nil {
				writeError(w, 503, "cannot verify Mattermost membership")
				return
			}
			if !slices.ContainsFunc(available, func(c mattermost.MemberChannel) bool { return c.ID == p.ChannelID }) {
				writeError(w, 400, "bot is not a member of this channel")
				return
			}
		}
		data, err := mattermost.EncodePolicy(row.Config, input.Channels, requestUserID(r))
		if err != nil {
			writeError(w, 500, "cannot encode channel permissions")
			return
		}
		_, err = h.Queries.SetMattermostPolicy(ctx, db.SetMattermostPolicyParams{ID: id, WorkspaceID: ws, Policy: data, DirectMessages: direct, AppID: mattermost.DecodePublicConfig(row.Config).AppID})
		if err != nil {
			writeError(w, 409, "cannot save permissions; reload this installation")
			return
		}
		permissions = input.Channels
		h.publish(protocol.EventMattermostInstallationCreated, uuidToString(ws), "user", requestUserID(r), map[string]any{"id": uuidToString(id)})
	}
	out := mattermostPolicyResponse{DirectMessages: direct, LastRefusal: lastRefusal, Configured: permissions != nil, Channels: permissions, Available: available, Unreachable: lookupErr != nil}
	if out.Channels == nil {
		out.Channels = []mattermost.ChannelPermission{}
	}
	if out.Available == nil {
		out.Available = []mattermost.MemberChannel{}
	}
	member, _ := middleware.MemberFromContext(ctx)
	if isMachineCredentialActor(r) || (member.Role != "admin" && member.Role != "owner") {
		out.Available = slices.DeleteFunc(out.Available, func(c mattermost.MemberChannel) bool {
			return !slices.ContainsFunc(permissions, func(p mattermost.ChannelPermission) bool { return c.ID == p.ChannelID })
		})
	}
	writeJSON(w, http.StatusOK, out)
}
