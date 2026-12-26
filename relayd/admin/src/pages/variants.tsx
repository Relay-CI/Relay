import { useState } from "preact/hooks";
import { ExternalLink, Shuffle, ThumbsDown, ThumbsUp } from "lucide-preact";
import { getVariants, variantAction, type AppTarget, type VariantMetrics } from "../lib/api.ts";
import { formatDateTime, laneName } from "../lib/format.ts";
import { prefetch, useQuery } from "../lib/query.ts";
import { setSearch, useLocation } from "../lib/router.tsx";
import { refresh } from "../lib/store.ts";
import { laneURL } from "../shell/lane.tsx";
import { Button, Code, Empty, Input, LoadError, Menu, Note, Page, Section, Segmented, Skeleton, Status, confirm, useAction } from "../ui/kit.tsx";
import { WithLane, type LaneContext } from "../ui/lane-page.tsx";
import { PERIODS } from "./analytics.tsx";

const COLORS = ["var(--relay-muted)", "var(--relay-accent)", "var(--relay-teal)", "var(--relay-warn)", "var(--relay-success)", "var(--relay-danger)", "var(--relay-accent-bright)", "var(--relay-line-strong)"];
const keyOf = (t: AppTarget, period: string) => `variants/${t.app}/${t.env}/${t.branch}/${period}`;

export function preload(lane: AppTarget) {
  prefetch(keyOf(lane, "7d"), () => getVariants(lane, "7d"));
}

const percent = (n: number) => `${n % 1 ? n.toFixed(1) : n}%`;
const tagOf = (image?: string) => (image ? (image.split(":").pop() ?? image) : "no image");

export default function Variants() {
  return <WithLane title="Variants">{(ctx) => <VariantList ctx={ctx} />}</WithLane>;
}

function VariantList({ ctx: { lane, canDeploy } }: { ctx: LaneContext }) {
  const period = useLocation().search.get("period") ?? "7d";
  const query = useQuery(keyOf(lane, period), () => getVariants(lane, period), { poll: 15_000 });
  const [drafts, setDrafts] = useState<Record<string, string>>({});
  const { busy, run } = useAction();
  const report = query.data;
  const variants = report?.variants ?? [];
  const running = variants.filter((v) => v.status === "running");
  const colorOf = (name: string) => COLORS[(running.findIndex((v) => v.name === name) + 1) % COLORS.length];
  const url = laneURL(lane);
  const act = async (action: Parameters<typeof variantAction>[1], done: string, name?: string, weight?: number) => {
    if (!(await run(`${action}/${name ?? ""}`, () => variantAction(lane, action, name, weight), done))) return;
    if (name) setDrafts(({ [name]: _, ...rest }) => rest);
    void query.refresh().catch(() => {});
    if (action === "promote") void refresh().catch(() => {});
  };
  return (
    <Page
      title="Variants"
      wide
      intro="Run other builds next to the live release and compare how visitors respond. Each visitor keeps the version they first got."
      actions={<Segmented label="Period" value={period} options={PERIODS} onChange={(v) => setSearch({ period: v === "7d" ? null : v })} />}
    >
      {query.error && <LoadError what="variants" error={query.error} retry={query.refresh} />}
      {query.loading && <Skeleton rows={5} />}
      {report && !report.supported && <Note tone="warn" title="Not available on this lane">{report.unsupported}</Note>}
      {report && (
        <>
          <Section
            title="New visitors"
            actions={
              canDeploy &&
              running.length > 0 && (
                <Button
                  small
                  icon={<Shuffle size={14} />}
                  busy={busy.startsWith("reshuffle")}
                  onClick={async () => {
                    if (await confirm({ title: "Assign every visitor again?", body: "Visitors who already have a version may get a different one, according to the current shares.", action: "Assign again", tone: "primary" })) void act("reshuffle", "Visitors are assigned again on their next request");
                  }}
                >
                  Assign everyone again
                </Button>
              )
            }
          >
            <div class="traffic" role="img" aria-label={[`control ${percent(report.control.weight)}`, ...running.map((v) => `${v.name} ${percent(v.weight)}`)].join(", ")}>
              {[{ name: "control", weight: report.control.weight }, ...running].map((s) => (
                <i key={s.name} title={`${s.name}: ${percent(s.weight)}`} style={{ flex: `${s.weight} 0 0`, "--c": s.name === "control" ? COLORS[0] : colorOf(s.name) }} />
              ))}
            </div>
            <div class="table-box">
              <table class="table">
                <thead>
                  <tr>
                    <th>Version</th>
                    <th>Share</th>
                    <th class="right">Visitors</th>
                    <th class="right">Page views</th>
                    <th class="right">Requests</th>
                    <th class="right">Server errors</th>
                    <th class="right">Slowest 5%</th>
                    <th>Feedback</th>
                    <th />
                  </tr>
                </thead>
                <tbody>
                  <tr>
                    <td>
                      <Name color={COLORS[0]} name="control" sub={`Live release, ${tagOf(report.control.image)}`} />
                    </td>
                    <td class="num">{percent(report.control.weight)}</td>
                    <Metrics m={report.control.metrics} />
                    <td class="end">{url && <Preview url={url} name="control" />}</td>
                  </tr>
                  {variants.map((v) => {
                    const live = v.status === "running";
                    const draft = drafts[v.name] ?? String(v.weight);
                    const number = Number(draft);
                    const valid = draft.trim() !== "" && number >= 0 && number <= 100;
                    return (
                      <tr key={v.name}>
                        <td>
                          <Name color={live ? colorOf(v.name) : "transparent"} name={v.name} sub={`${tagOf(v.image)}${v.replicas > 1 ? `, ${v.replicas} replicas` : ""}${v.description ? `. ${v.description}` : ""}`} />
                          {!live && <Status tone={v.status === "failed" ? "danger" : "busy"}>{v.status}</Status>}
                        </td>
                        <td>
                          {canDeploy && live ? (
                            <form
                              class="row"
                              style={{ flexWrap: "nowrap", gap: "6px" }}
                              onSubmit={(e) => {
                                e.preventDefault();
                                if (valid) void act("weight", `${v.name} gets ${percent(number)} of new visitors`, v.name, number);
                              }}
                            >
                              <Input aria-label={`Share for ${v.name}, percent`} inputmode="decimal" style={{ width: "62px" }} value={draft} onInput={(value) => setDrafts({ ...drafts, [v.name]: value })} />
                              <span class="quiet">%</span>
                              {number !== v.weight && (
                                <Button small type="submit" disabled={!valid} busy={busy === `weight/${v.name}`}>
                                  Set
                                </Button>
                              )}
                            </form>
                          ) : (
                            <span class="num">{percent(v.weight)}</span>
                          )}
                          {v.weight === 0 && <small>Preview only</small>}
                        </td>
                        <Metrics m={v.metrics} />
                        <td class="end">
                          <span class="row" style={{ flexWrap: "nowrap", justifyContent: "flex-end", gap: "4px" }}>
                            {url && live && <Preview url={url} name={v.name} />}
                            {canDeploy && live && (
                              <Menu
                                label={`Actions for ${v.name}`}
                                items={[
                                  {
                                    label: "Make it the live release",
                                    onSelect: async () => {
                                      if (await confirm({ title: `Release ${v.name} to everyone?`, body: "Relay rolls out this build as the live release, then retires the variant.", action: "Release", tone: "primary" })) void act("promote", `${v.name} is rolling out to everyone`, v.name);
                                    },
                                  },
                                  {
                                    label: "Remove",
                                    danger: true,
                                    onSelect: async () => {
                                      if (await confirm({ title: `Remove ${v.name}?`, body: "Its visitors get the live release on their next request.", action: "Remove variant" })) void act("remove", `${v.name} removed`, v.name);
                                    },
                                  },
                                ]}
                              />
                            )}
                          </span>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          </Section>
          <div class="columns">
            <Section title="Add a variant" intro="Deploy the project under a variant name. It starts next to the live release and gets its share once it is ready. Deploying the same name again updates it. A share of 0 makes it preview only.">
              <Code block>{`relay deploy ${lane.env} --variant checkout-v2 --weight 10`}</Code>
              <Code block>relay variants</Code>
            </Section>
            <Section
              title="Ask for feedback"
              intro={
                <>
                  Post from any page of your app. Relay records which version the visitor saw. Your server also gets an <code>X-Relay-Variant</code> header and a <code>RELAY_VARIANT</code> variable.
                </>
              }
            >
              <Code block>{`fetch("/__relay/feedback", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ vote: "up", rating: 5, comment: "Love it", page: location.pathname }),
});`}</Code>
            </Section>
          </div>
          <Section title="Recent feedback">
            {report.feedback?.length ? (
              <ul class="list">
                {report.feedback.map((f) => (
                  <li key={`${f.ts}/${f.variant}/${f.comment}`}>
                    {f.vote > 0 ? <ThumbsUp size={16} aria-label="Liked" color="var(--relay-success)" /> : f.vote < 0 ? <ThumbsDown size={16} aria-label="Disliked" color="var(--relay-danger)" /> : null}
                    <div class="grow">
                      {f.comment || <span class="quiet">No comment</span>}
                      <span class="sub">
                        {f.variant}
                        {f.rating ? `, ${f.rating} of 5` : ""}
                        {f.page ? `, on ${f.page}` : ""}
                      </span>
                    </div>
                    <time class="quiet num">{formatDateTime(new Date(f.ts).toISOString())}</time>
                  </li>
                ))}
              </ul>
            ) : (
              <Empty title="No feedback yet">Votes, ratings and comments from {laneName(lane)} are listed here.</Empty>
            )}
          </Section>
        </>
      )}
    </Page>
  );
}

function Name({ color, name, sub }: { color: string; name: string; sub: string }) {
  return (
    <span class="row" style={{ flexWrap: "nowrap" }}>
      <i style={{ width: "10px", height: "10px", flex: "none", borderRadius: "3px", background: color }} />
      <span>
        <span class="name">{name}</span>
        <span class="sub">{sub}</span>
      </span>
    </span>
  );
}

function Preview({ url, name }: { url: string; name: string }) {
  return (
    <a class="icon-btn" href={`${url.replace(/\/$/, "")}/?__relay_variant=${encodeURIComponent(name)}`} target="_blank" rel="noreferrer" title={`Open ${name}`} aria-label={`Open ${name}`}>
      <ExternalLink size={15} />
    </a>
  );
}

function Metrics({ m }: { m: VariantMetrics }) {
  return (
    <>
      <td class="right">{m.visitors.toLocaleString()}</td>
      <td class="right">{m.page_views.toLocaleString()}</td>
      <td class="right">{m.requests.toLocaleString()}</td>
      <td class="right" style={m.error_rate >= 1 ? { color: "var(--relay-danger)" } : undefined}>
        {m.requests ? `${m.error_rate.toFixed(2)}%` : "–"}
      </td>
      <td class="right">{m.p95_ms ? `${m.p95_ms} ms` : "–"}</td>
      <td class="num" style={{ whiteSpace: "nowrap" }}>
        {m.feedback ? (
          <>
            {m.thumbs_up} liked, {m.thumbs_down} not
            {m.avg_rating ? <small>{m.avg_rating.toFixed(1)} of 5</small> : null}
          </>
        ) : (
          "–"
        )}
      </td>
    </>
  );
}
