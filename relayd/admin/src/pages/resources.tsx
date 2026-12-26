import { useState } from "preact/hooks";
import { Minus, Plus } from "lucide-preact";
import { saveAppConfig, scaleLane } from "../lib/api.ts";
import { laneName, plural } from "../lib/format.ts";
import { refresh, type Lane } from "../lib/store.ts";
import { laneState, useLaneActions } from "../shell/lane.tsx";
import { Button, Field, IconButton, Input, Page, Section, Segmented, Status, toast, useAction } from "../ui/kit.tsx";
import { WithLane } from "../ui/lane-page.tsx";

const CPU = ["0.25", "0.5", "1", "2", "4"];
const MEMORY = [["128m", "128 MB"], ["256m", "256 MB"], ["512m", "512 MB"], ["1g", "1 GB"], ["2g", "2 GB"], ["4g", "4 GB"]];

export default function Resources() {
  return (
    <WithLane title="Resources">
      {({ lane, lanes, canDeploy }) => (
        <Page title="Resources" intro="How many copies of the app run, and how much CPU and memory each may use. Limits apply the next time the lane starts.">
          <LaneLimits key={laneName(lane)} lane={lane} canDeploy={canDeploy} />
          {lanes.length > 1 && (
            <Section title="Other lanes">
              <div>
                {lanes
                  .filter((l) => laneName(l) !== laneName(lane))
                  .map((l) => (
                    <details key={laneName(l)} class="fold">
                      <summary>
                        <span class="name">{laneName(l)}</span>
                        <span class="quiet num">{summary(l)}</span>
                      </summary>
                      <div>
                        <LaneLimits lane={l} canDeploy={l.access_role ? ["owner", "admin", "deployer"].includes(l.access_role) : canDeploy} />
                      </div>
                    </details>
                  ))}
              </div>
            </Section>
          )}
        </Page>
      )}
    </WithLane>
  );
}

function summary(lane: Lane): string {
  const count = plural(lane.replicas || 1, "replica");
  if (lane.resource_mode === "auto" || (!lane.cpu_limit && !lane.mem_limit)) return `${count}, no limits`;
  return [count, lane.cpu_limit && `${lane.cpu_limit} CPU`, lane.mem_limit && `${lane.mem_limit} memory`].filter(Boolean).join(", ");
}

function LaneLimits({ lane, canDeploy }: { lane: Lane; canDeploy: boolean }) {
  const saved = { mode: lane.resource_mode || "manual", cpu: lane.cpu_limit ?? "", memory: lane.mem_limit ?? "", replicas: lane.replicas || 1 };
  // Only what was changed here, so live updates still show in the rest.
  const [edit, setEdit] = useState<Partial<typeof saved>>({});
  const now = { ...saved, ...edit };
  const { busy, run } = useAction();
  const actions = useLaneActions();
  const limitsChanged = now.mode !== saved.mode || now.cpu !== saved.cpu || now.memory !== saved.memory;
  const docker = (lane.engine || "docker") === "docker";
  const { tone, label } = laneState(lane);
  const set = (patch: Partial<typeof saved>) => setEdit({ ...edit, ...patch });

  async function save(restart: boolean) {
    const ok = await run("save", () => saveAppConfig(lane, { cpu_limit: now.cpu.trim(), mem_limit: now.memory.trim(), resource_mode: now.mode as "manual" | "auto" }), restart ? undefined : "Limits saved. They apply when the lane next starts.");
    if (!ok) return;
    await refresh().catch(() => {});
    setEdit(({ replicas }) => (replicas ? { replicas } : {}));
    if (restart) void actions.restart(lane);
  }
  async function scale() {
    const ok = await run("scale", async () => {
      const result = await scaleLane(lane, now.replicas);
      toast(result.deploy_id ? `Rolling out ${plural(result.replicas, "replica")} without downtime` : `${plural(result.replicas, "replica")} saved for the next deployment`);
    });
    if (!ok) return;
    await refresh().catch(() => {});
    setEdit(({ replicas: _, ...rest }) => rest);
  }

  return (
    <Section
      title={laneName(lane)}
      actions={
        <Status tone={tone}>
          {label}
          {(lane.replicas ?? 1) > 1 ? `, ${lane.running_replicas ?? 0} of ${lane.replicas}` : ""}
        </Status>
      }
    >
      <div class="columns">
        <div class="field">
          <span class="field-label">Replicas</span>
          {docker ? (
            <>
              <div class="row">
                <span class="stepper">
                  <IconButton label={`Fewer replicas for ${laneName(lane)}`} disabled={!canDeploy || now.replicas <= 1} onClick={() => set({ replicas: now.replicas - 1 })}>
                    <Minus size={14} />
                  </IconButton>
                  <output>{now.replicas}</output>
                  <IconButton label={`More replicas for ${laneName(lane)}`} disabled={!canDeploy || now.replicas >= 16} onClick={() => set({ replicas: now.replicas + 1 })}>
                    <Plus size={14} />
                  </IconButton>
                </span>
                {now.replicas !== saved.replicas && (
                  <Button tone="primary" busy={busy === "scale"} onClick={() => void scale()}>
                    Scale to {now.replicas}
                  </Button>
                )}
              </div>
              <span class="field-hint">Relay spreads requests over identical copies. More than one survives a crash, and lets Node, Python and Ruby apps use more CPU cores. Limits count per replica.</span>
            </>
          ) : (
            <span class="field-hint">Replicas need the Docker engine.</span>
          )}
        </div>
        <div class="stack">
          <Segmented
            showLabel
            label="Limits"
            disabled={!canDeploy}
            value={now.mode}
            onChange={(mode) => set({ mode: mode as "manual" | "auto" })}
            options={[
              { value: "manual", label: "Fixed" },
              { value: "auto", label: "None", hint: "The lane runs without a CPU or memory cap. Your fixed values stay saved." },
            ]}
          />
          {now.mode === "manual" && (
            <>
              <Limit label="CPU cores" hint="Leave empty for no limit." placeholder="1.5" value={now.cpu} presets={CPU.map((v) => [v, v])} disabled={!canDeploy} onChange={(cpu) => set({ cpu })} />
              <Limit label="Memory" hint="A number with m or g, such as 768m. Leave empty for no limit." placeholder="768m" value={now.memory} presets={MEMORY} disabled={!canDeploy} onChange={(memory) => set({ memory })} />
            </>
          )}
          {limitsChanged && (
            <div class="actions">
              <Button tone="primary" busy={busy === "save"} onClick={() => void save(false)}>
                Save limits
              </Button>
              {!lane.stopped && (
                <Button disabled={busy !== ""} onClick={() => void save(true)}>
                  Save and restart
                </Button>
              )}
              <Button tone="quiet" onClick={() => setEdit(edit.replicas ? { replicas: edit.replicas } : {})}>
                Undo
              </Button>
            </div>
          )}
        </div>
      </div>
    </Section>
  );
}

function Limit({ label, hint, placeholder, value, presets, disabled, onChange }: { label: string; hint: string; placeholder: string; value: string; presets: string[][]; disabled: boolean; onChange: (value: string) => void }) {
  return (
    <div class="field">
      <Field label={label} hint={hint}>
        <Input value={value} onInput={onChange} placeholder={placeholder} disabled={disabled} style={{ maxWidth: "200px" }} />
      </Field>
      <div class="row" style={{ gap: "5px" }}>
        {presets.map(([preset, text]) => (
          <Button key={preset} small tone={value === preset ? "plain" : "quiet"} aria-pressed={value === preset} disabled={disabled} onClick={() => onChange(preset)}>
            {text}
          </Button>
        ))}
      </div>
    </div>
  );
}
