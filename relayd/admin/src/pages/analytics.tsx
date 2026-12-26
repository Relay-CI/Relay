import { getAnalytics, type AppTarget } from "../lib/api.ts";
import { compactNumber, formatBytes, laneName } from "../lib/format.ts";
import { prefetch, useQuery } from "../lib/query.ts";
import { setSearch, useLocation } from "../lib/router.tsx";
import { BarList, LineChart } from "../ui/charts.tsx";
import { Empty, Figures, LoadError, Page, Section, Segmented, Skeleton } from "../ui/kit.tsx";
import { WithLane } from "../ui/lane-page.tsx";

interface Count {
  key: string;
  count: number;
}
interface Analytics {
  total_requests: number;
  page_views: number;
  visitors: number;
  server_errors: number;
  server_error_rate: number;
  bandwidth_bytes: number;
  bot_requests: number;
  latency: { samples: number; p50_ms: number; p95_ms: number; p99_ms: number };
  by_country: { code: string; name: string; count: number }[] | null;
  by_status: { status: number; count: number }[] | null;
  by_hour: { ts: number; count: number; page_views: number; errors: number }[] | null;
  by_host: { host: string; count: number }[] | null;
  top_pages: Count[] | null;
  top_referrers: Count[] | null;
  error_paths: Count[] | null;
  by_kind: Count[] | null;
  by_variant: { variant: string; requests: number; server_errors: number; page_views: number; visitors: number }[] | null;
}

export const PERIODS = [
  { value: "24h", label: "24 hours" },
  { value: "7d", label: "7 days" },
  { value: "30d", label: "30 days" },
];
const KINDS: Record<string, string> = { page: "Page views", asset: "Static files", api: "API calls", bot: "Bots and crawlers", other: "Other", unknown: "Not classified" };

const keyOf = (t: AppTarget, period: string) => `analytics/${t.app}/${t.env}/${t.branch}/${period}`;

export function preload(lane: AppTarget) {
  prefetch(keyOf(lane, "7d"), () => getAnalytics(lane.app, lane.env, lane.branch, "7d"));
}

function flag(code: string): string {
  return /^[a-z]{2}$/i.test(code) ? String.fromCodePoint(...[...code.toUpperCase()].map((c) => 0x1f1a5 + c.charCodeAt(0))) : "";
}

const bars = (list: Count[] | null) => (list ?? []).map((c) => ({ key: c.key, label: <span title={c.key}>{c.key || "/"}</span>, value: c.count }));

export default function AnalyticsPage() {
  const period = useLocation().search.get("period") ?? "7d";
  return <WithLane title="Analytics">{({ lane }) => <Report lane={lane} period={period} />}</WithLane>;
}

function Report({ lane, period }: { lane: AppTarget; period: string }) {
  const query = useQuery(keyOf(lane, period), () => getAnalytics(lane.app, lane.env, lane.branch, period) as Promise<Analytics>, { poll: 30_000 });
  const data = query.data;
  const total = data?.total_requests ?? 0;
  const status = (from: number) => (data?.by_status ?? []).filter((s) => s.status >= from && s.status < from + 100).reduce((sum, s) => sum + s.count, 0);
  const time = (ts: number) => {
    const d = new Date(ts * 1000);
    return period === "24h" ? d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : period === "30d" ? d.toLocaleDateString([], { month: "short", day: "numeric" }) : d.toLocaleString([], { month: "short", day: "numeric", hour: "2-digit" });
  };
  const hours = data?.by_hour ?? [];
  const variants = (data?.by_variant ?? []).filter((v) => v.requests > 0);
  return (
    <Page title="Analytics" wide intro={`Traffic to ${laneName(lane)}, counted where requests enter. No cookies: a visitor counts once per day.`} actions={<Segmented label="Period" value={period} options={PERIODS} onChange={(v) => setSearch({ period: v === "7d" ? null : v })} />}>
      {query.error && <LoadError what="analytics" error={query.error} retry={query.refresh} />}
      {query.loading && <Skeleton rows={8} />}
      {data && total === 0 && <Empty title="No visits in this period">Open the app's address and the request shows up here within seconds.</Empty>}
      {data && total > 0 && (
        <>
          <Figures
            items={[
              { label: "Visitors", value: compactNumber(data.visitors), note: "unique per day" },
              { label: "Page views", value: compactNumber(data.page_views), note: `${compactNumber(total)} requests` },
              { label: "Server errors", value: `${data.server_error_rate.toFixed(data.server_error_rate >= 10 ? 0 : 2)}%`, note: `${data.server_errors.toLocaleString()} responses`, tone: data.server_error_rate >= 1 ? "danger" : undefined },
              { label: "Typical response", value: data.latency.samples ? `${data.latency.p50_ms} ms` : "–", note: "median, pages and API" },
              { label: "Slowest 5%", value: data.latency.samples ? `${data.latency.p95_ms} ms` : "–", note: data.latency.samples ? `slowest 1%: ${data.latency.p99_ms} ms` : "no samples", tone: data.latency.p95_ms > 1500 ? "warn" : undefined },
              { label: "Bandwidth", value: formatBytes(data.bandwidth_bytes), note: `${compactNumber(data.bot_requests)} bot requests` },
            ]}
          />
          {hours.length > 1 && (
            <LineChart
              label="Requests, page views and server errors over time"
              labels={hours.map((h) => time(h.ts))}
              series={[
                { name: "Requests", color: "var(--relay-accent)", values: hours.map((h) => h.count) },
                { name: "Page views", color: "var(--relay-teal)", values: hours.map((h) => h.page_views) },
                { name: "Server errors", color: "var(--relay-danger)", values: hours.map((h) => h.errors) },
              ]}
              height={260}
            />
          )}
          {(variants.length > 1 || (variants[0] && variants[0].variant !== "control")) && (
            <Section title="By variant">
              <div class="table-box">
                <table class="table">
                  <thead>
                    <tr>
                      <th>Variant</th>
                      <th class="right">Visitors</th>
                      <th class="right">Page views</th>
                      <th class="right">Requests</th>
                      <th class="right">Server errors</th>
                    </tr>
                  </thead>
                  <tbody>
                    {variants.map((v) => (
                      <tr key={v.variant}>
                        <td class="name">{v.variant}</td>
                        <td class="right">{v.visitors.toLocaleString()}</td>
                        <td class="right">{v.page_views.toLocaleString()}</td>
                        <td class="right">{v.requests.toLocaleString()}</td>
                        <td class="right">{((v.server_errors / v.requests) * 100).toFixed(2)}%</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </Section>
          )}
          <div class="columns">
            <Section title="Pages">
              <BarList items={bars(data.top_pages)} empty="No page views yet." />
            </Section>
            <Section title="Referrers">
              <BarList items={bars(data.top_referrers)} empty="All visits came directly." />
            </Section>
            <Section title="Countries">
              <BarList items={(data.by_country ?? []).slice(0, 12).map((c) => ({ key: c.code, label: `${flag(c.code)} ${c.name || c.code || "Unknown"}`.trim(), value: c.count }))} />
            </Section>
            <Section title="Responses">
              <BarList
                items={[
                  { key: "2", label: "2xx Success", value: status(200) },
                  { key: "3", label: "3xx Redirect", value: status(300) },
                  { key: "4", label: "4xx Client error", value: status(400) },
                  { key: "5", label: "5xx Server error", value: status(500) },
                ]}
              />
            </Section>
            <Section title="Request types">
              <BarList items={(data.by_kind ?? []).map((k) => ({ key: k.key, label: KINDS[k.key] ?? k.key, value: k.count }))} />
            </Section>
            <Section title="Paths with server errors">
              <BarList items={bars(data.error_paths)} empty="None in this period." tone="danger" />
            </Section>
            {(data.by_host ?? []).length > 1 && (
              <Section title="Hosts">
                <BarList items={bars((data.by_host ?? []).map((h) => ({ key: h.host, count: h.count })))} />
              </Section>
            )}
          </div>
        </>
      )}
    </Page>
  );
}
