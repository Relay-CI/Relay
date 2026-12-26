"use client";

import { useEffect, useState } from "react";
import { exportSecrets, getSecretLanes, type SecretLane } from "@/lib/api";

function laneLabel(lane: SecretLane): string {
  return `${lane.app} / ${lane.env || "all environments"} / ${lane.branch || "all branches"}`;
}

function download(name: string, text: string) {
  const url = URL.createObjectURL(new Blob([text], { type: "text/plain" }));
  const link = document.createElement("a");
  link.href = url;
  link.download = name;
  link.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

function count(n: number): string {
  return `${n} secret${n === 1 ? "" : "s"}`;
}

export function SecretExport() {
  const [lanes, setLanes] = useState<SecretLane[] | null>(null);
  const [selected, setSelected] = useState("all");
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState<{ ok: boolean; text: string } | null>(null);

  useEffect(() => {
    getSecretLanes()
      .then(setLanes)
      .catch((err) =>
        setMessage({ ok: false, text: err instanceof Error ? err.message : "Could not load the list of secrets" }),
      );
  }, []);

  async function handleExport() {
    const lane = selected === "all" ? null : (lanes?.[Number(selected)] ?? null);
    setBusy(true);
    setMessage(null);
    try {
      const text = await exportSecrets(lane);
      const scope = lane ? [lane.app, lane.env, lane.branch].filter(Boolean).join("-") : "all";
      const name = `relay-secrets-${scope.replace(/[^A-Za-z0-9._-]+/g, "-")}.env`;
      download(name, text);
      setMessage({ ok: true, text: `Exported to ${name}. Delete the file when you no longer need it.` });
    } catch (err) {
      setMessage({ ok: false, text: `Export failed: ${err instanceof Error ? err.message : "unknown error"}` });
    } finally {
      setBusy(false);
    }
  }

  const total = lanes?.reduce((sum, lane) => sum + lane.count, 0) ?? 0;

  return (
    <section
      aria-labelledby="secret-export-title"
      className="bg-white/[0.02] border border-white/[0.06] rounded-xl p-5 space-y-4"
    >
      <div>
        <h2 id="secret-export-title" className="text-base font-semibold text-white">
          Export app secrets
        </h2>
        <p id="secret-export-help" className="text-xs text-white/40 mt-1 max-w-2xl">
          Downloads a .env file with the real values, not encrypted. To import a
          lane again, paste its part into Paste Raw .env in the app&apos;s settings.
          Each export is recorded in the audit log.
        </p>
      </div>

      {lanes && total === 0 ? (
        <p className="text-sm text-white/40">No app secrets are saved yet.</p>
      ) : (
        <div className="grid grid-cols-1 sm:grid-cols-[1fr_auto] gap-3 items-end">
          <label className="block min-w-0">
            <span className="mb-1.5 block text-xs text-white/40">Secrets to export</span>
            <select
              className="text-input"
              value={selected}
              onChange={(e) => setSelected(e.target.value)}
              disabled={!lanes || busy}
            >
              <option value="all">
                {lanes ? `All apps (${count(total)})` : "Loading…"}
              </option>
              {lanes?.map((lane, i) => (
                <option key={laneLabel(lane)} value={i}>
                  {`${laneLabel(lane)} (${count(lane.count)})`}
                </option>
              ))}
            </select>
          </label>
          <button
            type="button"
            className="primary-btn"
            onClick={handleExport}
            disabled={!lanes || busy}
            aria-describedby="secret-export-help"
          >
            {busy ? "Exporting..." : "Export .env"}
          </button>
        </div>
      )}

      <p
        role="status"
        className={message ? `text-xs break-words ${message.ok ? "text-emerald-400" : "text-red-400"}` : "sr-only"}
      >
        {message?.text}
      </p>
    </section>
  );
}
