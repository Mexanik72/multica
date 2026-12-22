package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
)

const (
	skillHubOriginType       = "skill_hub"
	maxSkillHubManifestSize  = 64 << 10
	maxSkillHubPackageSkills = 32
	maxSkillHubPackageBytes  = 32 << 20
)

var (
	skillHubSlugPattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,127}$`)
	errSkillHubSource         = errors.New("expected a Harness Hub link to a skill or package")
	errSkillHubPackageChanged = errors.New("the installed Harness Hub package has changed")
)

type skillHubConfig struct {
	browse, apiBase *url.URL
	token           string
}

func skillHubFromEnv() skillHubConfig {
	return skillHubConfig{
		browse:  parseSkillHubHTTPSURL(strings.TrimSpace(os.Getenv("MULTICA_SKILL_HUB_URL"))),
		apiBase: parseSkillHubHTTPSURL(strings.TrimSpace(os.Getenv("MULTICA_SKILL_HUB_DOWNLOAD_BASE_URL"))),
		token:   strings.TrimSpace(os.Getenv("MULTICA_SKILL_HUB_TOKEN")),
	}
}

func parseSkillHubHTTPSURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.Opaque != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.ContainsAny(raw, "#%") || strings.Contains(u.Path, "\\") ||
		(u.Path != "" && path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") && u.Path != "/") {
		return nil
	}
	return u
}

func sameSkillHubHost(a, b *url.URL) bool {
	return a != nil && b != nil && strings.EqualFold(a.Hostname(), b.Hostname()) &&
		(a.Port() == b.Port() || a.Port() == "" && b.Port() == "443" || a.Port() == "443" && b.Port() == "")
}

// Page paths are mapped onto the operator-configured API base. Only this
// configured server receives requests, including any server-side credentials.
func (hub skillHubConfig) resolve(raw string) (source, endpoint *url.URL, isPackage bool, err error) {
	source = parseSkillHubHTTPSURL(strings.TrimSuffix(strings.TrimSpace(raw), "/"))
	if hub.apiBase == nil || !sameSkillHubHost(hub.browse, source) {
		return nil, nil, false, errSkillHubSource
	}
	parts := strings.Split(strings.TrimPrefix(source.Path, "/"), "/")
	if len(parts) < 2 || (parts[0] != "skills" && parts[0] != "packages") ||
		(parts[0] == "packages" && len(parts) != 2) {
		return nil, nil, false, errSkillHubSource
	}
	for _, part := range parts[1:] {
		if !skillHubSlugPattern.MatchString(part) {
			return nil, nil, false, errSkillHubSource
		}
	}
	source.Host = hub.browse.Host
	endpoint = hub.apiBase.JoinPath(parts...)
	isPackage = parts[0] == "packages"
	if !isPackage {
		endpoint = endpoint.JoinPath("download")
	}
	return source, endpoint, isPackage, nil
}

func (hub skillHubConfig) get(ctx context.Context, client *http.Client, endpoint *url.URL, mediaType string, limit int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", mediaType)
	if hub.token != "" {
		req.Header.Set("Authorization", "Bearer "+hub.token)
	}
	noRedirects := *client
	noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirects.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach Harness Hub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Harness Hub returned HTTP %d for %s", resp.StatusCode, endpoint.Path)
	}
	if actual, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); actual != mediaType {
		return nil, fmt.Errorf("Harness Hub must return %s for %s", mediaType, endpoint.Path)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > limit {
		return nil, fmt.Errorf("%w: Harness Hub response for %s exceeds %d bytes", errImportCapExceeded, endpoint.Path, limit)
	}
	return body, nil
}

type skillHubPackageEntry struct {
	ID          string `json:"id"`
	DownloadURL string `json:"download_url"`
}

type skillHubManifest struct {
	ID      string                 `json:"id"`
	Name    string                 `json:"name"`
	Version string                 `json:"version"`
	Skills  []skillHubPackageEntry `json:"skills"`
}

type skillHubOrigin struct {
	PackageID string `json:"package_id"`
	MemberID  string `json:"member_id"`
}

type skillHubImport struct {
	source   string
	manifest *skillHubManifest
	skills   []*importedSkill
}

func (hub skillHubConfig) fetchSkill(ctx context.Context, client *http.Client, endpoint *url.URL, id string, limit int) (*importedSkill, int, error) {
	body, err := hub.get(ctx, client, endpoint, "application/zip", limit)
	if err != nil {
		return nil, 0, err
	}
	skill, err := parseSkillArchiveWithFilePolicy(body, id+".zip", true)
	if err != nil {
		return nil, 0, err
	}
	if strings.TrimSpace(sanitizeNullBytes(skill.name)) == "" {
		return nil, 0, errors.New("Harness Hub skill name is empty")
	}
	return skill, len(body), nil
}

func (hub skillHubConfig) memberEndpoint(raw string) *url.URL {
	// The manifest may refer to a root-relative path or a full API URL.
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		raw = "https://" + hub.apiBase.Host + raw
	}
	u := parseSkillHubHTTPSURL(raw)
	if !sameSkillHubHost(u, hub.apiBase) {
		return nil
	}
	prefix := strings.TrimSuffix(hub.apiBase.Path, "/") + "/skills/"
	if !strings.HasPrefix(u.Path, prefix) || !strings.HasSuffix(u.Path, "/download") {
		return nil
	}
	for _, part := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(u.Path, prefix), "/download"), "/") {
		if !skillHubSlugPattern.MatchString(part) {
			return nil
		}
	}
	u.Host = hub.apiBase.Host
	return u
}

func (hub skillHubConfig) fetch(ctx context.Context, client *http.Client, raw string, expectedPackageID string) (*skillHubImport, error) {
	source, endpoint, isPackage, err := hub.resolve(raw)
	if err != nil {
		return nil, err
	}
	id := path.Base(source.Path)
	if !isPackage {
		skill, _, err := hub.fetchSkill(ctx, client, endpoint, id, maxImportArchiveUploadSize)
		if err != nil {
			return nil, err
		}
		skill.origin = map[string]any{"type": skillHubOriginType, "source_url": source.String()}
		return &skillHubImport{source: source.String(), skills: []*importedSkill{skill}}, nil
	}

	rawManifest, err := hub.get(ctx, client, endpoint, "application/json", maxSkillHubManifestSize)
	if err != nil {
		return nil, err
	}
	var manifest skillHubManifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		return nil, errors.New("Harness Hub returned an invalid package manifest")
	}
	if !skillHubSlugPattern.MatchString(manifest.ID) || strings.TrimSpace(manifest.Name) == "" ||
		strings.TrimSpace(manifest.Version) == "" || len(manifest.Skills) == 0 {
		return nil, errors.New("Harness Hub package manifest requires id, name, version and at least one skill")
	}
	if expectedPackageID != "" && manifest.ID != expectedPackageID {
		return nil, errSkillHubPackageChanged
	}
	if len(manifest.Skills) > maxSkillHubPackageSkills {
		return nil, fmt.Errorf("%w: a Harness Hub package can contain up to %d skills", errImportCapExceeded, maxSkillHubPackageSkills)
	}

	endpoints := make([]*url.URL, len(manifest.Skills))
	ids := make(map[string]bool, len(endpoints))
	for i, entry := range manifest.Skills {
		if !skillHubSlugPattern.MatchString(entry.ID) || ids[entry.ID] {
			return nil, fmt.Errorf("invalid or duplicate Harness Hub package skill id %q", entry.ID)
		}
		ids[entry.ID] = true
		endpoints[i] = hub.memberEndpoint(entry.DownloadURL)
		if endpoints[i] == nil {
			return nil, fmt.Errorf("invalid download_url for Harness Hub package skill %q", entry.ID)
		}
	}

	out := &skillHubImport{source: source.String(), manifest: &manifest}
	names := make(map[string]bool, len(endpoints))
	compressed, unpacked := 0, 0
	for i, endpoint := range endpoints {
		entry := manifest.Skills[i]
		skill, size, err := hub.fetchSkill(ctx, client, endpoint, entry.ID, min(maxImportArchiveUploadSize, maxSkillHubPackageBytes-compressed))
		if err != nil {
			return nil, fmt.Errorf("Harness Hub package skill %q: %w", entry.ID, err)
		}
		compressed += size
		unpacked += len(skill.content) + skill.bundleSize
		if unpacked > maxSkillHubPackageBytes {
			return nil, fmt.Errorf("%w: Harness Hub package exceeds the unpacked size limit", errImportCapExceeded)
		}
		name := sanitizeNullBytes(skill.name)
		if names[name] {
			return nil, fmt.Errorf("Harness Hub package contains more than one skill named %q", name)
		}
		names[name] = true
		skill.origin = map[string]any{
			"type": skillHubOriginType, "source_url": out.source,
			"package_id": manifest.ID, "package_name": manifest.Name, "member_id": entry.ID,
			"package_version": manifest.Version,
		}
		out.skills = append(out.skills, skill)
	}
	return out, nil
}
