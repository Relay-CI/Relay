import { useState } from "preact/hooks";
import { RefreshCw, Search } from "lucide-preact";
import { getAuditLog } from "../lib/api.ts";
import { ago, formatDateTime, plural } from "../lib/format.ts";
import { prefetch, useQuery } from "../lib/query.ts";
import { Button, Empty, Input, LoadError, Page, Skeleton, useAction, useNow } from "../ui/kit.tsx";
import { OwnerOnly } from "../ui/owner-page.tsx";

const MAX = 500;

export const warm = () => prefetch("audit/100", () => getAuditLog(100));

export default function Audit() {
  return (
    <OwnerOnly title="Audit log">
      <Log />
    </OwnerOnly>
  );
}

function Log() {
  const [limit, setLimit] = useState(100);
  const query = useQuery(`audit/${limit}`, () => getAuditLog(limit), { poll: 30_000 });
  const [text, setText] = useState("");
  const { busy, run } = useAction();
  useNow(30_000);
  const all = query.data ?? [];
  const q = text.trim().toLowerCase();
  const list = all.filter((e) => !q || [e.action, e.actor, e.target, e.detail].some((v) => v?.toLowerCase().includes(q)));
  return (
    <Page
      title="Audit log"
      wide
      intro="Who changed what on this server, newest first."
      actions={
        <Button icon={<RefreshCw size={14} />} busy={busy !== ""} onClick={() => void run("refresh", query.refresh)}>
          Refresh
        </Button>
      }
    >
      {query.error && <LoadError what="the audit log" error={query.error} retry={query.refresh} />}
      {query.loading && <Skeleton rows={8} />}
      {query.data && !all.length && <Empty title="Nothing recorded yet">Sign-ins, deployments and changes to settings are listed here.</Empty>}
      {all.length > 0 && (
        <div class="stack">
          <div class="filters">
            <span class="search">
              <Search size={14} />
              <Input type="search" aria-label="Search the audit log" placeholder="Person, action or project" value={text} onInput={setText} />
            </span>
            <span class="quiet num">{plural(list.length, "entry", "entries")}</span>
          </div>
          {list.length ? (
            <div class="table-box">
              <table class="table stack-table">
                <thead>
                  <tr>
                    <th>Action</th>
                    <th>Target</th>
                    <th>By</th>
                    <th>Details</th>
                    <th class="right">When</th>
                  </tr>
                </thead>
                <tbody>
                  {list.map((e) => {
                    const at = e.ts ?? e.created_at;
                    return (
                      <tr key={e.id}>
                        <td>
                          <code>{e.action}</code>
                        </td>
                        <td class="name">{e.target}</td>
                        <td data-label="By" style={{ whiteSpace: "nowrap" }}>{e.actor}</td>
                        <td class="quiet" style={{ maxWidth: "480px", overflowWrap: "anywhere" }}>
                          {e.detail}
                        </td>
                        <td class="right quiet" title={formatDateTime(at)} style={{ whiteSpace: "nowrap" }}>
                          {ago(at)}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          ) : (
            <Empty title="No entry matches" action={<Button onClick={() => setText("")}>Clear search</Button>} />
          )}
          {all.length >= limit && limit < MAX && <Button onClick={() => setLimit(MAX)}>Load older entries</Button>}
        </div>
      )}
    </Page>
  );
}
