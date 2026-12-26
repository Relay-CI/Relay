import { useState } from "preact/hooks";
import { Trash2 } from "lucide-preact";
import { deleteSecret, getSecrets, setSecret, setSecretsRaw, type AppTarget } from "../lib/api.ts";
import { laneName, plural } from "../lib/format.ts";
import { prefetch, useQuery } from "../lib/query.ts";
import { Button, Checkbox, Empty, Field, IconButton, Input, LoadError, Note, Page, Section, Segmented, Skeleton, TextArea, confirm, toast, useAction } from "../ui/kit.tsx";
import { WithLane, type LaneContext } from "../ui/lane-page.tsx";

const keyOf = (t: AppTarget) => `secrets/${t.app}/${t.env}/${t.branch}`;

export function preload(lane: AppTarget) {
  prefetch(keyOf(lane), () => getSecrets(lane));
}

export default function Secrets() {
  return <WithLane title="Secrets">{(ctx) => <Editor key={keyOf(ctx.lane)} ctx={ctx} />}</WithLane>;
}

function Editor({ ctx: { lane, canDeploy } }: { ctx: LaneContext }) {
  const query = useQuery(canDeploy ? keyOf(lane) : null, () => getSecrets(lane));
  const [way, setWay] = useState("one");
  const [name, setName] = useState("");
  const [value, setValue] = useState("");
  const [raw, setRaw] = useState("");
  const [replace, setReplace] = useState(false);
  const { busy, run } = useAction();
  const list = [...(query.data ?? [])].sort((a, b) => a.key.localeCompare(b.key));
  const exists = list.some((s) => s.key === name.trim());

  async function addOne() {
    const key = name.trim();
    if (!(await run("add", () => setSecret(lane, key, value), `${key} saved. Restart the lane to use it.`))) return;
    setName("");
    setValue("");
    void query.refresh().catch(() => {});
  }
  async function addMany() {
    if (replace && list.length && !(await confirm({ title: `Replace all ${plural(list.length, "secret")}?`, body: `Relay deletes the current secrets of ${laneName(lane)} and saves the pasted ones.`, action: "Replace all" }))) return;
    const ok = await run("raw", async () => {
      const result = await setSecretsRaw(lane, raw, replace);
      toast(`${plural(result.count ?? 0, "secret")} saved. Restart the lane to use them.`);
    });
    if (!ok) return;
    setRaw("");
    setReplace(false);
    void query.refresh().catch(() => {});
  }
  async function remove(key: string) {
    if (!(await confirm({ title: `Delete ${key}?`, body: "The app loses this value the next time it starts.", action: "Delete secret" }))) return;
    if (await run(key, () => deleteSecret(lane, key), `${key} deleted`)) void query.refresh().catch(() => {});
  }

  return (
    <Page title="Secrets" intro={`Environment variables of ${laneName(lane)}. Values are write only: Relay gives them to the app and never shows them again.`}>
      {!canDeploy && <Note>Your account can read this lane, but its secrets need deploy access.</Note>}
      {canDeploy && (
        <Section>
          <Segmented
            label="How to add"
            value={way}
            onChange={setWay}
            options={[
              { value: "one", label: "Add one" },
              { value: "raw", label: "Paste .env" },
            ]}
          />
          {way === "one" ? (
            <form
              class="stack"
              onSubmit={(e) => {
                e.preventDefault();
                void addOne();
              }}
            >
              <div class="form">
                <Field label="Name" hint={exists ? "This name exists. Saving replaces its value." : undefined}>
                  <Input class="mono" value={name} onInput={setName} placeholder="DATABASE_URL" />
                </Field>
                <Field label="Value">
                  <Input type="password" autocomplete="new-password" value={value} onInput={setValue} />
                </Field>
              </div>
              <div class="actions">
                <Button type="submit" tone="primary" busy={busy === "add"} disabled={!name.trim() || !value}>
                  {exists ? "Replace value" : "Add secret"}
                </Button>
              </div>
            </form>
          ) : (
            <div class="stack">
              <Field label="File contents" hint="One NAME=value per line. Comments, quotes and a leading export are understood.">
                <TextArea rows={8} value={raw} onInput={setRaw} placeholder={"API_URL=https://api.example.com\nJWT_SECRET=change-me"} />
              </Field>
              <Checkbox checked={replace} onChange={setReplace}>
                Delete the current secrets first
              </Checkbox>
              <div class="actions">
                <Button tone="primary" busy={busy === "raw"} disabled={!raw.trim()} onClick={() => void addMany()}>
                  Save secrets
                </Button>
              </div>
            </div>
          )}
        </Section>
      )}
      {canDeploy && <Section title={list.length ? plural(list.length, "secret") : undefined}>
        {query.error && <LoadError what="secrets" error={query.error} retry={query.refresh} />}
        {query.loading && <Skeleton />}
        {query.data && !list.length && <Empty title="No secrets yet">Database addresses of Relay services are added for you. Put API keys and passwords here.</Empty>}
        {list.length > 0 && (
          <ul class="list">
            {list.map((s) => (
              <li key={s.key}>
                <code class="grow clip">{s.key}</code>
                <span class="quiet" aria-label="Hidden value">
                  ••••••••
                </span>
                {canDeploy && (
                  <>
                    <Button
                      small
                      onClick={() => {
                        setWay("one");
                        setName(s.key);
                        document.getElementById("main")?.scrollTo({ top: 0 });
                      }}
                    >
                      Replace
                    </Button>
                    <IconButton label={`Delete ${s.key}`} disabled={busy === s.key} onClick={() => void remove(s.key)}>
                      <Trash2 size={15} />
                    </IconButton>
                  </>
                )}
              </li>
            ))}
          </ul>
        )}
      </Section>}
    </Page>
  );
}
