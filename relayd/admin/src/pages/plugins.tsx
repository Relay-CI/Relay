import type { JSX } from "preact";
import { useState } from "preact/hooks";
import { Search } from "lucide-preact";
import {
  getBuildpackPlugins, getPluginCatalog, getServerConfig, installBuildpackPlugin, installBuildpackPluginFromURL, installCatalogPlugin, removeBuildpackPlugin,
  type BuildpackPlugin,
} from "../lib/api.ts";
import { useQuery } from "../lib/query.ts";
import { Button, Code, Empty, Field, Input, LoadError, Note, Page, Section, Segmented, Skeleton, TextArea, confirm, useAction, useField } from "../ui/kit.tsx";
import { OwnerOnly } from "../ui/owner-page.tsx";

const EXAMPLE = '{"name":"my-plugin","detect":{"files_any":["foo.txt"]},"plan":{"dockerfile_template":"FROM nginx:alpine","service_port":80}}';

function detects({ detect }: BuildpackPlugin): string {
  const parts = [
    ["files", detect.files_any],
    ["packages", detect.package_deps_any],
    ["folders", detect.dirs_any],
    ["file types", detect.file_extensions_any],
  ] as const;
  return parts.filter(([, list]) => list?.length).map(([label, list]) => `${label} ${list!.join(", ")}`).join("; ") || "its own rules";
}

export default function Plugins() {
  return (
    <OwnerOnly title="Plugins">
      <Lists />
    </OwnerOnly>
  );
}

function Lists() {
  const installed = useQuery("plugins/installed", getBuildpackPlugins);
  const catalog = useQuery("plugins/catalog", getPluginCatalog);
  const config = useQuery("server/config", getServerConfig);
  const [text, setText] = useState("");
  const { busy, run } = useAction();
  const enabled = Boolean(config.data?.plugin_mutations_enabled);
  const reload = () => {
    void installed.refresh().catch(() => {});
    void catalog.refresh().catch(() => {});
  };
  const q = text.trim().toLowerCase();
  const items = (catalog.data ?? []).filter((i) => !q || [i.name, i.description, ...(i.tags ?? [])].join(" ").toLowerCase().includes(q));
  const remove = async (name: string) => {
    if (!(await confirm({ title: `Remove ${name}?`, body: "Projects that need it can no longer build. Running apps are not affected.", action: "Remove plugin" }))) return;
    if (await run(`remove/${name}`, () => removeBuildpackPlugin(name), `${name} removed`)) reload();
  };
  return (
    <Page title="Plugins" intro="Buildpacks teach Relay to build more kinds of projects without a Dockerfile.">
      {config.data && !enabled && (
        <Note title="Changes are turned off">
          Start relayd with <Code>RELAY_ENABLE_PLUGIN_MUTATIONS=true</Code> to add or remove plugins here.
        </Note>
      )}
      <Section title="Installed">
        {installed.error && <LoadError what="installed plugins" error={installed.error} retry={installed.refresh} />}
        {installed.loading && <Skeleton rows={2} />}
        {installed.data && !installed.data.length && <p class="quiet">None. Relay's built-in buildpacks work without plugins.</p>}
        {!!installed.data?.length && (
          <ul class="list">
            {installed.data.map((p) => (
              <li key={p.name}>
                <div class="grow">
                  <span class="name">{p.name}</span>
                  {p.description && <span class="sub">{p.description}</span>}
                  <span class="sub">Recognizes {detects(p)}</span>
                  <span class="sub">
                    Priority {p.priority ?? 0}, kind {p.plan.kind || p.name}, builds with {p.plan.build_image || "an automatic image"}, runs on {p.plan.run_image || "an automatic image"}
                  </span>
                </div>
                <Button small tone="danger" busy={busy === `remove/${p.name}`} disabled={!enabled} onClick={() => void remove(p.name)}>
                  Remove
                </Button>
              </li>
            ))}
          </ul>
        )}
      </Section>
      <Section
        title="Catalog"
        actions={
          <span class="search">
            <Search size={14} />
            <Input type="search" aria-label="Search the catalog" placeholder="Astro, docs, static" value={text} onInput={setText} />
          </span>
        }
      >
        {catalog.error && <LoadError what="the catalog" error={catalog.error} retry={catalog.refresh} />}
        {catalog.loading && <Skeleton />}
        {catalog.data && !items.length && <Empty title={q ? "Nothing in the catalog matches" : "The catalog is empty"} />}
        {items.length > 0 && (
          <ul class="list">
            {items.map((i) => (
              <li key={i.name}>
                <div class="grow">
                  <span class="name">{i.name}</span>
                  {i.description && <span class="sub">{i.description}</span>}
                  <span class="sub">
                    {i.tags?.join(", ")}
                    {i.homepage && (
                      <>
                        {" "}
                        <a href={i.homepage} target="_blank" rel="noreferrer">
                          Homepage
                        </a>
                      </>
                    )}
                    {i.source_url && (
                      <>
                        {" "}
                        <a href={i.source_url} target="_blank" rel="noreferrer">
                          Source
                        </a>
                      </>
                    )}
                  </span>
                </div>
                {i.installed ? (
                  <span class="quiet">Installed</span>
                ) : (
                  <Button
                    small
                    busy={busy === `catalog/${i.name}`}
                    disabled={!enabled}
                    onClick={async () => {
                      if (await run(`catalog/${i.name}`, () => installCatalogPlugin(i.name), `${i.name} installed`)) reload();
                    }}
                  >
                    Install
                  </Button>
                )}
              </li>
            ))}
          </ul>
        )}
      </Section>
      <Install enabled={enabled} onDone={reload} />
    </Page>
  );
}

function FileInput(props: Pick<JSX.IntrinsicElements["input"], "accept" | "disabled" | "onChange">) {
  return <input {...useField()} {...props} class="input" type="file" />;
}

function Install({ enabled, onDone }: { enabled: boolean; onDone: () => void }) {
  const [way, setWay] = useState("url");
  const [url, setURL] = useState("");
  const [sum, setSum] = useState("");
  const [json, setJSON] = useState("");
  const { busy, run } = useAction();
  const installJSON = async (raw: string, from: string) => {
    const ok = await run(
      "install",
      () => {
        let plugin: BuildpackPlugin;
        try {
          plugin = JSON.parse(raw) as BuildpackPlugin;
        } catch (error) {
          return Promise.reject(new Error(`${from} is not valid JSON: ${(error as Error).message}`));
        }
        return installBuildpackPlugin(plugin);
      },
      "Plugin installed",
    );
    if (ok) onDone();
    return ok;
  };
  return (
    <Section title="Install your own">
      <Segmented
        label="Source"
        value={way}
        onChange={setWay}
        options={[
          { value: "url", label: "From a URL" },
          { value: "file", label: "From a file" },
          { value: "json", label: "Paste JSON" },
        ]}
      />
      {way === "url" && (
        <form
          class="stack"
          onSubmit={async (e) => {
            e.preventDefault();
            if (!(await run("install", () => installBuildpackPluginFromURL(url.trim(), sum.trim() || undefined), "Plugin installed"))) return;
            setURL("");
            setSum("");
            onDone();
          }}
        >
          <div class="form">
            <Field label="Address" hint="HTTPS only.">
              <Input type="url" value={url} onInput={setURL} placeholder="https://example.com/my-plugin.json" disabled={!enabled} />
            </Field>
            <Field label="SHA-256" hint="Optional. Relay then refuses any other file.">
              <Input class="mono" value={sum} onInput={setSum} disabled={!enabled} />
            </Field>
          </div>
          <div class="actions">
            <Button type="submit" busy={busy !== ""} disabled={!enabled || !url.trim()}>
              Install plugin
            </Button>
          </div>
        </form>
      )}
      {way === "file" && (
        <Field label="Plugin file" hint="A .json file. It is installed as soon as you choose it.">
          <FileInput
            accept=".json,application/json"
            disabled={!enabled || busy !== ""}
            onChange={async (e) => {
              const input = e.currentTarget;
              const file = input.files?.[0];
              if (file) await installJSON(await file.text(), file.name);
              input.value = "";
            }}
          />
        </Field>
      )}
      {way === "json" && (
        <div class="stack">
          <Field label="Plugin JSON">
            <TextArea rows={6} value={json} onInput={setJSON} placeholder={EXAMPLE} disabled={!enabled} />
          </Field>
          <div class="actions">
            <Button busy={busy !== ""} disabled={!enabled || !json.trim()} onClick={async () => (await installJSON(json, "The text")) && setJSON("")}>
              Install plugin
            </Button>
          </div>
        </div>
      )}
    </Section>
  );
}
