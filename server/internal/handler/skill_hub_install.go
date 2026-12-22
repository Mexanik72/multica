package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

var errSkillHubPackageInstalled = errors.New("this Harness Hub package is already installed; use Update from source on one of its skills")

type skillHubInstalledMember struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type skillHubImportResponse struct {
	PackageName string                    `json:"package_name,omitempty"`
	Skills      []skillHubInstalledMember `json:"skills,omitempty"`
	Skill       *SkillWithFilesResponse   `json:"skill,omitempty"`
}

func (h *Handler) ImportSkillHub(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	member, ok := h.requireWorkspaceRole(w, r, workspaceID, "workspace not found", "owner", "admin", "member")
	if !ok {
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid import request")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), importFetchTimeout)
	defer cancel()

	bundle, err := skillHubFromEnv().fetch(ctx, &http.Client{Timeout: 30 * time.Second}, req.URL, "")
	if err != nil {
		writeSkillHubError(w, ctx, err)
		return
	}
	result, err := h.applySkillHubImport(r.Context(), member, bundle, pgtype.UUID{})
	if err != nil {
		writeSkillHubApplyError(w, err)
		return
	}
	h.publishSkillHubResult(r, member, result)
	var response skillHubImportResponse
	if bundle.manifest == nil {
		response.Skill = &result[0].SkillWithFilesResponse
	} else {
		response.PackageName = bundle.manifest.Name
		response.Skills = make([]skillHubInstalledMember, 0, len(result))
		for _, skill := range result {
			response.Skills = append(response.Skills, skillHubInstalledMember{ID: skill.ID, Name: skill.Name})
		}
	}
	writeJSON(w, http.StatusCreated, response)
}

type appliedSkillHubMember struct {
	SkillWithFilesResponse
	created   bool
	unchanged bool
}

func (h *Handler) applySkillHubImport(ctx context.Context, member db.Member, bundle *skillHubImport, trigger pgtype.UUID) ([]appliedSkillHubMember, error) {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	existing := map[string]db.ListSkillSummariesByWorkspaceRow{}
	creatorID := member.UserID
	if bundle.manifest != nil {
		// Serialize installations and refreshes targeting this package in the
		// same workspace, including the case where no skill exists yet.
		key := uuidToString(member.WorkspaceID) + ":skill_hub_package:" + bundle.source
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))", key); err != nil {
			return nil, err
		}
		rows, err := qtx.ListSkillSummariesByWorkspace(ctx, member.WorkspaceID)
		if err != nil {
			return nil, err
		}
		triggerFound := false
		for _, row := range rows {
			origin, ok := parseSkillOrigin(row.Config)
			if !ok || origin.Type != skillHubOriginType || origin.SourceURL != bundle.source || origin.PackageID == "" {
				continue
			}
			if !trigger.Valid {
				return nil, errSkillHubPackageInstalled
			}
			if origin.PackageID != bundle.manifest.ID || origin.MemberID == "" {
				return nil, errSkillHubPackageChanged
			}
			if _, duplicate := existing[origin.MemberID]; duplicate {
				return nil, errSkillHubPackageChanged
			}
			existing[origin.MemberID] = row
			if row.ID == trigger {
				triggerFound = true
				if row.CreatedBy.Valid {
					creatorID = row.CreatedBy
				}
			}
		}
		if trigger.Valid && !triggerFound {
			return nil, errSkillHubPackageChanged
		}
	}

	userID := uuidToString(member.UserID)
	admin := roleAllowed(member.Role, "owner", "admin")
	out := make([]appliedSkillHubMember, 0, len(bundle.skills))
	for i, skill := range bundle.skills {
		name := sanitizeNullBytes(skill.name)
		files := importedSkillFileRequests(skill)
		var current db.ListSkillSummariesByWorkspaceRow
		if bundle.manifest != nil {
			current = existing[bundle.manifest.Skills[i].ID]
		}
		if !current.ID.Valid {
			created, err := createSkillWithFilesInTx(ctx, qtx, skillCreateInput{
				WorkspaceID: member.WorkspaceID, CreatorID: creatorID, Name: name, Description: skill.description,
				Content: skill.content, Config: map[string]any{"origin": skill.origin}, Files: files,
				VersionSource: skillVersionSourceImport,
			})
			if isUniqueViolation(err) {
				return nil, fmt.Errorf("%w: %q", errSkillOverwriteNameConflict, name)
			}
			if err != nil {
				return nil, err
			}
			out = append(out, appliedSkillHubMember{SkillWithFilesResponse: created, created: true})
			continue
		}
		locked, err := qtx.LockSkillForVersioning(ctx, current.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errSkillHubPackageChanged
		}
		if err != nil {
			return nil, err
		}
		origin, ok := parseSkillOrigin(locked.Config)
		if !ok || locked.WorkspaceID != member.WorkspaceID || locked.PluginInstallationID.Valid ||
			origin.Type != skillHubOriginType || origin.SourceURL != bundle.source ||
			origin.PackageID != bundle.manifest.ID || origin.MemberID != bundle.manifest.Skills[i].ID {
			return nil, errSkillHubPackageChanged
		}
		updated, err := overwriteSkillWithFilesInTx(ctx, qtx, skillOverwriteInput{
			WorkspaceID: member.WorkspaceID, TargetSkillID: current.ID, UserID: userID, NewName: name,
			Description: skill.description, Content: skill.content, Files: files,
			Config: mergeSkillConfigOrigin(locked.Config, skill.origin), VersionSource: skillVersionSourceRefresh,
			AllowOverwrite: func(uid string, s db.Skill) bool { return admin || canOverwriteSkillByLocalImport(uid, s) },
		})
		if err != nil {
			return nil, err
		}
		out = append(out, appliedSkillHubMember{SkillWithFilesResponse: updated})
	}

	// The initiating skill may have been removed from the manifest. Return
	// its installed state without emitting an update event for it.
	if trigger.Valid {
		found := false
		for _, skill := range out {
			found = found || skill.ID == uuidToString(trigger)
		}
		if !found {
			current, err := qtx.GetSkillInWorkspace(ctx, db.GetSkillInWorkspaceParams{
				ID: trigger, WorkspaceID: member.WorkspaceID,
			})
			if err != nil {
				return nil, err
			}
			resp, err := skillWithFilesInTx(ctx, qtx, current)
			if err != nil {
				return nil, err
			}
			out = append(out, appliedSkillHubMember{SkillWithFilesResponse: resp, unchanged: true})
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (h *Handler) publishSkillHubResult(r *http.Request, member db.Member, result []appliedSkillHubMember) {
	workspaceID := uuidToString(member.WorkspaceID)
	actorType, actorID := h.resolveActor(r, uuidToString(member.UserID), workspaceID)
	for _, skill := range result {
		if skill.unchanged {
			continue
		}
		event := protocol.EventSkillUpdated
		if skill.created {
			event = protocol.EventSkillCreated
		}
		h.publishSkillChanged(event, workspaceID, actorType, actorID, skill.SkillResponse)
	}
}

func writeSkillHubError(w http.ResponseWriter, ctx context.Context, err error) {
	if errors.Is(err, errSkillHubSource) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, errSkillHubPackageChanged) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	status, msg := importFetchErrorResponse(ctx, err)
	writeError(w, status, msg)
}

func writeSkillHubApplyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errSkillHubPackageInstalled), errors.Is(err, errSkillHubPackageChanged),
		errors.Is(err, errSkillOverwriteNotFound), errors.Is(err, errSkillOverwriteNameConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errSkillOverwriteForbidden):
		writeError(w, http.StatusForbidden, "only a workspace administrator or the creator of the skills can update this package")
	default:
		slog.Warn("could not save Harness Hub skills", "error", err)
		writeError(w, http.StatusInternalServerError, "could not save Harness Hub skills")
	}
}

func (h *Handler) refreshSkillHubPackage(w http.ResponseWriter, r *http.Request, member db.Member, skill db.Skill, origin skillOriginRef) {
	hub := skillHubFromEnv()
	_, _, isPackage, err := hub.resolve(origin.SourceURL)
	if err != nil || !isPackage || !skillHubSlugPattern.MatchString(origin.PackageID) || !skillHubSlugPattern.MatchString(origin.MemberID) {
		writeError(w, http.StatusUnprocessableEntity, errSkillNotRefreshable.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), importFetchTimeout)
	defer cancel()
	bundle, err := hub.fetch(ctx, &http.Client{Timeout: 30 * time.Second}, origin.SourceURL, origin.PackageID)
	if err != nil {
		writeSkillHubError(w, ctx, err)
		return
	}
	result, err := h.applySkillHubImport(r.Context(), member, bundle, skill.ID)
	if err != nil {
		writeSkillHubApplyError(w, err)
		return
	}
	h.publishSkillHubResult(r, member, result)
	for _, updated := range result {
		if updated.ID == uuidToString(skill.ID) {
			writeJSON(w, http.StatusOK, updated.SkillWithFilesResponse)
			return
		}
	}
}
