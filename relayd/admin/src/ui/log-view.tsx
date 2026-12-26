import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import { ArrowDown } from "lucide-preact";
import { Button } from "./kit.tsx";

export interface LogRow {
  text: string;
  tone?: string;
  time?: string;
}

const ROW = 20;
const OVERSCAN = 20;

/** Draws only the visible rows. Follows new lines until you scroll up. */
export function LogView({ rows, empty, label }: { rows: LogRow[]; empty: string; label: string }) {
  const box = useRef<HTMLDivElement>(null);
  const [view, setView] = useState({ top: 0, height: 600 });
  const [follow, setFollow] = useState(true);
  const lastTop = useRef(0);

  useEffect(() => {
    const el = box.current!;
    const measure = () => setView({ top: el.scrollTop, height: el.clientHeight });
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, []);

  useLayoutEffect(() => {
    const el = box.current!;
    if (follow) el.scrollTop = el.scrollHeight;
  }, [rows, follow, view.height]);

  const first = Math.max(0, Math.floor(view.top / ROW) - OVERSCAN);
  const last = Math.min(rows.length, Math.ceil((view.top + view.height) / ROW) + OVERSCAN);
  return (
    <div class="log">
      <div
        ref={box}
        class="log-scroll"
        tabIndex={0}
        role="log"
        aria-label={label}
        aria-live="off"
        onScroll={(e) => {
          const el = e.currentTarget;
          setView({ top: el.scrollTop, height: el.clientHeight });
          // Lines can arrive before this event does, so only a move up stops following.
          const atEnd = el.scrollHeight - el.scrollTop - el.clientHeight < ROW * 2;
          if (atEnd) setFollow(true);
          else if (el.scrollTop < lastTop.current) setFollow(false);
          lastTop.current = el.scrollTop;
        }}
      >
        {rows.length === 0 ? (
          <p class="log-empty">{empty}</p>
        ) : (
          <div class="log-rows" style={{ height: `${rows.length * ROW}px` }}>
            <div style={{ transform: `translateY(${first * ROW}px)` }}>
              {rows.slice(first, last).map((row, i) => (
                <div key={first + i} class={row.tone ? `log-row log-${row.tone}` : "log-row"}>
                  <span class="log-gutter">{row.time ?? first + i + 1}</span>
                  <span>{row.text || " "}</span>
                </div>
              ))}
            </div>
          </div>
        )}
      </div>
      {!follow && (
        <Button small class="log-jump" icon={<ArrowDown size={14} />} onClick={() => setFollow(true)}>
          Latest
        </Button>
      )}
    </div>
  );
}
