import { useConfigStore } from "@multica/core/config";
import type { Skill, SkillSummary } from "@multica/core/types";

/**
 * Discriminated view over `Skill.config.origin` — the JSONB blob the backend
 * writes when a skill was imported from outside (local runtime, ClawHub,
 * Skills.sh, GitHub). Manual creates have no origin, so we synthesize
 * `{ type: "manual" }` for them to keep the consumer code uniform.
 */
export type OriginInfo = {
  type: "runtime_local" | "clawhub" | "skills_sh" | "github" | "skill_hub" | "manual";
  provider?: string;
  runtime_id?: string;
  source_path?: string;
  source_url?: string;
  owner?: string;
  repo?: string;
  ref?: string;
  path?: string;
  skill?: string;
  slug?: string;
  package_id?: string;
  package_name?: string;
};

export function readOrigin(skill: SkillSummary): OriginInfo {
  const raw = (skill.config?.origin ?? null) as
    | (OriginInfo & Record<string, unknown>)
    | null;
  if (raw?.type === "runtime_local") return raw;
  if (raw?.type === "clawhub") return raw;
  if (raw?.type === "skills_sh") return raw;
  if (raw?.type === "github") return raw;
  if (raw?.type === "skill_hub") {
    return {
      type: raw.type,
      source_url: typeof raw.source_url === "string" ? raw.source_url : undefined,
      package_id: typeof raw.package_id === "string" ? raw.package_id : undefined,
      package_name: typeof raw.package_name === "string" ? raw.package_name : undefined,
    };
  }
  return { type: "manual" };
}

/**
 * Whether the skill can be re-downloaded from where it was imported. Only
 * hosted sources qualify: runtime-local copies re-import through the daemon,
 * and manual / archive-uploaded skills have no upstream at all. The server
 * enforces the same rule on `POST /api/skills/:id/refresh`.
 */
export function isRefreshableOrigin(origin: OriginInfo): boolean {
  return (
    (origin.type === "github" || origin.type === "skills_sh" || origin.type === "clawhub" || origin.type === "skill_hub") &&
    typeof origin.source_url === "string" &&
    origin.source_url.length > 0
  );
}

// Hosts each hosted origin type may legitimately point at — the client-side
// mirror of the server's `detectImportSource` allowlist (skill.go). Keyed by
// origin type so a hand-edited config can't dress an arbitrary host up as a
// GitHub / Skills.sh / ClawHub link.
const ORIGIN_SOURCE_HOSTS: Partial<Record<OriginInfo["type"], readonly string[]>> = {
  github: ["github.com", "www.github.com"],
  skills_sh: ["skills.sh", "www.skills.sh"],
  clawhub: ["clawhub.ai", "www.clawhub.ai"],
};

export function isSkillHubLink(raw: string, hubUrl: string): boolean {
  if (!hubUrl) return false;
  try {
    const link = new URL(raw);
    return (
      link.protocol === "https:" &&
      !link.username &&
      !link.password &&
      link.origin === new URL(hubUrl).origin
    );
  } catch {
    return false;
  }
}

export function useOriginSourceUrl(origin: OriginInfo | null): string | null {
  const hubUrl = useConfigStore((state) => state.skillHubUrl);
  return originSourceUrl(origin, hubUrl);
}

// Persisted provenance is editable. Validate the link before it becomes an
// href, using the configured HTTPS origin for Harness Hub.
export function originSourceUrl(origin: OriginInfo | null, hubUrl = ""): string | null {
  if (!origin) return null;

  if (typeof origin.source_url !== "string" || origin.source_url.length === 0) {
    return null;
  }
  if (origin.type === "skill_hub") {
    return isSkillHubLink(origin.source_url, hubUrl) ? origin.source_url : null;
  }
  const hosts = ORIGIN_SOURCE_HOSTS[origin.type];
  if (!hosts) return null;
  let parsed: URL;
  try {
    parsed = new URL(origin.source_url);
  } catch {
    return null;
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") return null;
  if (!hosts.includes(parsed.hostname.toLowerCase())) return null;
  return origin.source_url;
}

/**
 * SKILL.md is always present plus any additional attached files. Accepts a
 * `SkillSummary` because list endpoints don't return the `files` array — in
 * that case we only know the body exists, so the count falls back to 1.
 */
export function totalFileCount(skill: Skill | SkillSummary): number {
  const files = (skill as Skill).files;
  return (files?.length ?? 0) + 1;
}
