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
	Configured  bool                           `json:"configured"`
	Channels    []mattermost.ChannelPermission `json:"channels"`
	Available   []mattermost.MemberChannel     `json:"available"`
	Unreachable bool                           `json:"unreachable"`
	LastRefusal *mattermostRefusal             `json:"last_refusal,omitempty"`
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
	if r.Method == http.MethodPut {
		var input struct {
			Channels []mattermost.ChannelPermission `json:"channels"`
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
		for _, p := range input.Channels {
			if p.ChannelID == "" || seen[p.ChannelID] {
				writeError(w, 400, "invalid or duplicate channel")
				return
			}
			seen[p.ChannelID] = true
			old, exists := previous[p.ChannelID]
			// Removing or narrowing access must work even during a Mattermost outage.
			if exists && (!p.AllowChannelPosts || old.AllowChannelPosts) && (!p.AllowThreadReplies || old.AllowThreadReplies) {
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
		data, _ := json.Marshal(input.Channels)
		_, err = h.Queries.SetMattermostPolicy(ctx, db.SetMattermostPolicyParams{ID: id, WorkspaceID: ws, Policy: data, AppID: mattermost.DecodePublicConfig(row.Config).AppID})
		if err != nil {
			writeError(w, 409, "cannot save permissions; reload this installation")
			return
		}
		permissions = input.Channels
		h.publish(protocol.EventMattermostInstallationCreated, uuidToString(ws), "user", requestUserID(r), map[string]any{"id": uuidToString(id)})
	}
	out := mattermostPolicyResponse{LastRefusal: lastRefusal, Configured: permissions != nil, Channels: permissions, Available: available, Unreachable: lookupErr != nil}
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
