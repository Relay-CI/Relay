// Which page an address opens. Every page is its own chunk.
import type { ComponentType } from "preact";
import type { AppTarget } from "./api.ts";

export interface PageModule {
  default: ComponentType;
  /** Starts the page's requests before it is opened. */
  preload?: (lane: AppTarget) => void;
  /** The same for pages that belong to no project. */
  warm?: () => void;
}

const loaders = {
  projects: () => import("../pages/projects.tsx"),
  overview: () => import("../pages/overview.tsx"),
  deployments: () => import("../pages/deployments.tsx"),
  deployment: () => import("../pages/deployment.tsx"),
  logs: () => import("../pages/logs.tsx"),
  analytics: () => import("../pages/analytics.tsx"),
  variants: () => import("../pages/variants.tsx"),
  lanes: () => import("../pages/lanes.tsx"),
  services: () => import("../pages/services.tsx"),
  secrets: () => import("../pages/secrets.tsx"),
  resources: () => import("../pages/resources.tsx"),
  github: () => import("../pages/github.tsx"),
  settings: () => import("../pages/settings.tsx"),
  operations: () => import("../pages/operations.tsx"),
  server: () => import("../pages/server.tsx"),
  users: () => import("../pages/users.tsx"),
  audit: () => import("../pages/audit.tsx"),
  plugins: () => import("../pages/plugins.tsx"),
  appearance: () => import("../pages/appearance.tsx"),
} satisfies Record<string, () => Promise<PageModule>>;

export type PageId = keyof typeof loaders | "missing";

const PROJECT_PAGES = new Set(["deployments", "logs", "analytics", "variants", "lanes", "services", "secrets", "resources", "github", "settings"]);
const SERVER_PAGES = new Set(["domains", "hosts", "security", "cleanup", "runtime"]);

export function pageFor(path: string): PageId {
  const [area, a, b, c, extra] = path.split("/").slice(1);
  if (area === "projects" && !a) return "projects";
  if (area === "appearance" && !a) return "appearance";
  if (area === "server" && !b) {
    if (!a) return "operations";
    if (a === "users" || a === "audit" || a === "plugins") return a;
    return SERVER_PAGES.has(a) ? "server" : "missing";
  }
  if (area === "p" && a && !extra) {
    if (!b) return "overview";
    if (b === "deployments" && c) return "deployment";
    if (PROJECT_PAGES.has(b) && (!c || b === "settings" || b === "logs")) return b as PageId;
  }
  return "missing";
}

const loaded = new Map<PageId, PageModule>();
const loading = new Map<PageId, Promise<PageModule>>();

export function loadedPage(id: PageId): PageModule | undefined {
  return loaded.get(id);
}

export function loadPage(id: PageId): Promise<PageModule> {
  if (id === "missing") return Promise.reject(new Error("No such page"));
  let flight = loading.get(id);
  if (!flight) {
    flight = (loaders[id]() as Promise<PageModule>).then((module) => {
      loaded.set(id, module);
      return module;
    });
    flight.catch(() => loading.delete(id));
    loading.set(id, flight);
  }
  return flight;
}

/** Fetches the remaining chunks while nothing else is going on. */
export function warmPages(): void {
  const idle = window.requestIdleCallback ?? ((fn: () => void) => setTimeout(fn, 300));
  const queue = Object.keys(loaders) as PageId[];
  const next = () => {
    const id = queue.shift();
    if (id) loadPage(id).then(() => idle(next), () => {});
  };
  idle(next);
}
