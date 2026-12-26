import type { AppConfig } from "./api.ts";

export function uniqueHosts(values: string[]): string[] {
  return [...new Set(values.map((v) => v.trim().toLowerCase()).filter(Boolean))];
}

/** Reads typed or pasted hosts. A bare domain also brings its www address. */
export function hostsWithPairs(raw: string): string[] {
  const hosts = raw.split(/[\s,;]+/).map((h) => h.replace(/^https?:\/\//i, "").replace(/\/.*$/, ""));
  return uniqueHosts(hosts).flatMap((host) => {
    const labels = host.split(".");
    if (labels[0] === "www") return labels.length === 3 ? [host, labels.slice(1).join(".")] : [host];
    return labels.length === 2 ? [host, `www.${host}`] : [host];
  });
}

const same = (a: unknown, b: unknown) => JSON.stringify(a ?? "") === JSON.stringify(b ?? "") || (!a && !b);

/** Only what differs is sent, so a save never rewrites settings you did not touch. */
export function changesOf(saved: AppConfig, draft: Partial<AppConfig>): Partial<AppConfig> {
  const out: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(draft)) {
    if (value === undefined) continue;
    const before = saved[key as keyof AppConfig];
    if (key === "git_token") {
      if (value !== "" || saved.git_token_set) out[key] = value;
    } else if (!same(before, value) && !(Array.isArray(value) && !value.length && !(before as unknown[])?.length)) out[key] = value;
  }
  return out as Partial<AppConfig>;
}
