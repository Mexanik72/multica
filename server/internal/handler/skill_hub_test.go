package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestSkillHubPublicConfig(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const catalog = "https://hub.example/catalog"
	t.Setenv("MULTICA_SKILL_HUB_URL", catalog)
	t.Setenv("MULTICA_SKILL_HUB_TOKEN", "fixture-token")
	for _, tc := range []struct {
		api, want string
	}{
		{"", ""},
		{"http://downloads.example/api", ""},
		{"https://downloads.example/api", catalog},
	} {
		t.Setenv("MULTICA_SKILL_HUB_DOWNLOAD_BASE_URL", tc.api)
		req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
		var cfg map[string]any
		testutil.Call(t, testHandler.GetConfig, req).Want(http.StatusOK).JSON(&cfg)
		got, present := cfg["skill_hub_url"]
		if present != (tc.want != "") || (present && got != tc.want) {
			t.Errorf("catalog for API %q = %v, want %q", tc.api, got, tc.want)
		}
		body, err := json.Marshal(cfg)
		if err != nil || bytes.Contains(body, []byte("fixture-token")) || bytes.Contains(body, []byte("downloads.example")) {
			t.Fatal("public config must expose only the catalog URL")
		}
	}
}

func TestSkillHubSingleSkillFetch(t *testing.T) {
	hub := skillHubConfig{
		browse:  parseSkillHubHTTPSURL("https://hub.example/catalog"),
		apiBase: parseSkillHubHTTPSURL("https://hub.example/api"),
	}
	source := "https://hub.example/skills/team/review"
	archive := buildTestZip(t, map[string]string{"SKILL.md": testSkillMd})
	client := &http.Client{Transport: skillHubTestTransport(func(req *http.Request) *http.Response {
		if got := req.URL.String(); got != "https://hub.example/api/skills/team/review/download" {
			t.Errorf("unexpected download URL: %s", got)
		}
		return skillHubTestResponse("application/zip", archive)
	})}
	out, err := hub.fetch(t.Context(), client, source+"/", "")
	if err != nil {
		t.Fatal(err)
	}
	if out.manifest != nil || len(out.skills) != 1 || out.skills[0].content != testSkillMd ||
		out.skills[0].origin["source_url"] != source {
		t.Fatalf("unexpected single skill import: %+v", out)
	}

	archive = buildTestZip(t, map[string]string{
		"SKILL.md":                testSkillMd,
		"references/oversized.md": strings.Repeat("x", maxImportFileSize+1),
	})
	if _, err := hub.fetch(t.Context(), client, source, ""); !errors.Is(err, errImportCapExceeded) {
		t.Fatalf("expected oversized supporting file to reject the whole download, got %v", err)
	}
}

func TestSkillHubPackageFetch(t *testing.T) {
	hub := skillHubConfig{
		browse:  parseSkillHubHTTPSURL("https://hub.example/skills"),
		apiBase: parseSkillHubHTTPSURL("https://downloads.example/api/"),
		token:   "fixture-token",
	}
	source := "https://hub.example/packages/example"
	manifest := skillHubManifest{
		ID: "example", Name: "Example", Version: "1",
		Skills: []skillHubPackageEntry{
			{ID: "review", DownloadURL: "/api/skills/example/review/download"},
		},
	}
	archive := buildTestZip(t, map[string]string{"SKILL.md": testSkillMd, "notes.md": "notes"})
	var requests []string
	client := &http.Client{Transport: skillHubTestTransport(func(req *http.Request) *http.Response {
		requests = append(requests, req.URL.String())
		if req.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Errorf("request to %s did not carry the hub credential", req.URL)
		}
		if req.URL.Path == "/api/packages/example" {
			data, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			return skillHubTestResponse("application/json", data)
		}
		return skillHubTestResponse("application/zip", archive)
	})}
	out, err := hub.fetch(t.Context(), client, source, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(out.skills) != 1 || out.skills[0].origin["member_id"] != "review" || out.skills[0].origin["source_url"] != source ||
		strings.Join(requests, ",") != "https://downloads.example/api/packages/example,https://downloads.example/api/skills/example/review/download" {
		t.Fatalf("unexpected package result or request paths: %+v, %v", out, requests)
	}

	for _, bad := range []string{
		"https://other.example/api/skills/example/download",
		"//downloads.example/api/skills/example/download",
		"/api/skills/../example/download",
		"/api/skills/example/download?redirect=elsewhere",
	} {
		manifest.Skills[0].DownloadURL = bad
		requests = nil
		if _, err := hub.fetch(t.Context(), client, source, "example"); err == nil || len(requests) != 1 {
			t.Fatalf("download_url %q should fail before any archive request, got %v with %v", bad, err, requests)
		}
	}
}

type skillHubTestTransport func(*http.Request) *http.Response

func (transport skillHubTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req), nil
}

func skillHubTestResponse(media string, data []byte) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{media}},
		Body:       io.NopCloser(bytes.NewReader(data)),
	}
}

func TestSkillHubPackageInstallAndRefresh(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	first := "harness-hub-first"
	second := "harness-hub-second"
	added := "harness-hub-added"
	conflict := "harness-hub-conflict"
	archives := map[string][]byte{}
	for _, name := range []string{first, second, added, conflict} {
		archives[name] = buildTestZip(t, map[string]string{"SKILL.md": "---\nname: " + name + "\n---\n\n# " + name})
	}
	renamed := buildTestZip(t, map[string]string{"SKILL.md": "---\nname: " + first + "-renamed\n---\n\n# updated"})
	createImportTargetSkillWithConfig(t, conflict, testUserID, "{}", nil)
	var stage atomic.Int32
	manifest := func(names ...string) skillHubManifest {
		out := skillHubManifest{ID: "example", Name: "Example", Version: fmt.Sprint(stage.Load())}
		for _, name := range names {
			out.Skills = append(out.Skills, skillHubPackageEntry{ID: name, DownloadURL: "/api/skills/" + name + "/download"})
		}
		return out
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/packages/example" {
			if stage.Load() == 0 {
				writeJSON(w, 200, manifest(first, second))
			} else if stage.Load() == 1 {
				writeJSON(w, 200, manifest(first, added, conflict))
			} else {
				writeJSON(w, 200, manifest(first, added))
			}
			return
		}
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/skills/"), "/download")
		archive := archives[name]
		if stage.Load() > 0 && name == first {
			archive = renamed
		}
		if archive == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(archive)
	}))
	defer server.Close()
	hub := skillHubConfig{browse: parseSkillHubHTTPSURL(server.URL), apiBase: parseSkillHubHTTPSURL(server.URL + "/api")}
	source := server.URL + "/packages/example"
	// Use the TLS fixture client for upstream reads and real transactions for
	// package writes. The public refresh route shares this persistence path.
	member, err := testHandler.getWorkspaceMember(t.Context(), testUserID, testWorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	fetchPackage := func(expectedID string) *skillHubImport {
		t.Helper()
		out, err := hub.fetch(t.Context(), server.Client(), source, expectedID)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	installed, err := testHandler.applySkillHubImport(t.Context(), member, fetchPackage(""), pgtype.UUID{})
	if err != nil || len(installed) != 2 {
		t.Fatalf("install: %v, %v", installed, err)
	}
	for _, row := range installed {
		t.Cleanup(func() {
			testutil.Call(t, testHandler.DeleteSkill, withURLParams(newRequestAsUser(testUserID, "DELETE", "/api/skills/"+row.ID, nil), "id", row.ID)).Want(http.StatusNoContent)
		})
	}
	bindAgentToSkill(t, installed[0].ID)
	listed := skillAccessMember(t, "hub-reader")
	updateSkillAs(t, testUserID, installed[0].ID, map[string]any{
		"visibility": "members", "visible_to": []string{listed},
	}).Want(http.StatusOK)
	reader, err := testHandler.getWorkspaceMember(t.Context(), listed, testWorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testHandler.applySkillHubImport(t.Context(), reader, fetchPackage("example"), parseUUID(installed[0].ID)); !errors.Is(err, errSkillOverwriteForbidden) {
		t.Fatalf("read access must not grant package refresh: %v", err)
	}
	stage.Store(1)
	if _, err := testHandler.applySkillHubImport(t.Context(), member, fetchPackage("example"), parseUUID(installed[0].ID)); !errors.Is(err, errSkillOverwriteNameConflict) {
		t.Fatalf("expected name conflict, got %v", err)
	}
	if countSkillsByName(t, first+"-renamed") != 0 || countSkillsByName(t, added) != 0 {
		t.Fatal("conflicting refresh changed installed skills")
	}
	stage.Store(2)
	updated, err := testHandler.applySkillHubImport(t.Context(), member, fetchPackage("example"), parseUUID(installed[0].ID))
	if err != nil || len(updated) != 2 {
		t.Fatalf("refresh: %v, %v", updated, err)
	}
	t.Cleanup(func() {
		id := updated[1].ID
		testutil.Call(t, testHandler.DeleteSkill, withURLParams(newRequestAsUser(testUserID, "DELETE", "/api/skills/"+id, nil), "id", id)).Want(http.StatusNoContent)
	})
	if visibility, visibleTo := storedSkillAccess(t, installed[0].ID); visibility != "members" || len(visibleTo) != 1 || visibleTo[0] != listed {
		t.Fatalf("refresh changed access: %s %v", visibility, visibleTo)
	}
	if updated[0].ID != installed[0].ID || updated[0].Name != first+"-renamed" || !updated[1].created ||
		countSkillsByName(t, second) != 1 || countAgentSkillBindings(t, updated[0].ID) != 1 {
		t.Fatalf("refresh didn't preserve identity/bindings, keep removed skills, and add new skills: %+v", updated)
	}
}
