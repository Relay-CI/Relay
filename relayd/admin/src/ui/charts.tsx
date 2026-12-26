import type { ComponentChildren } from "preact";
import { useId, useRef, useState } from "preact/hooks";
import { compactNumber } from "../lib/format.ts";
import { useWidth } from "./kit.tsx";

export interface Series {
  name: string;
  color: string;
  values: number[];
}

function niceMax(value: number): number {
  if (value <= 4) return 4;
  const power = 10 ** Math.floor(Math.log10(value));
  return [1, 2, 2.5, 5, 10].map((n) => n * power).find((n) => n >= value)!;
}

/** Lines over time. Pointer or arrow keys read the values at one moment. */
export function LineChart({ labels, series, height = 220, format = compactNumber, label }: { labels: string[]; series: Series[]; height?: number; format?: (n: number) => string; label: string }) {
  const box = useRef<HTMLDivElement>(null);
  const width = useWidth(box);
  const [at, setAt] = useState<number | null>(null);
  const fill = useId();
  const left = 44;
  const top = 12;
  const bottom = 26;
  const count = labels.length;
  const max = niceMax(Math.max(0, ...series.flatMap((s) => s.values)));
  const x = (i: number) => left + (count < 2 ? 0 : (i / (count - 1)) * (width - left - 8));
  const y = (v: number) => top + (1 - v / max) * (height - top - bottom);
  const line = (values: number[]) => values.map((v, i) => `${i ? "L" : "M"}${x(i).toFixed(1)},${y(v).toFixed(1)}`).join("");
  const every = Math.max(1, Math.ceil(count / Math.max(2, Math.floor((width - left) / 130))));
  const move = (step: number) => setAt((old) => Math.max(0, Math.min(count - 1, (old ?? count - 1) + step)));
  return (
    <figure class="chart">
      {series.length > 1 && (
        <figcaption class="legend">
          {series.map((s) => (
            <span key={s.name}>
              <i style={{ background: s.color }} />
              {s.name}
            </span>
          ))}
        </figcaption>
      )}
      <div
        ref={box}
        class="chart-plot"
        tabIndex={0}
        role="group"
        aria-label={`${label}. Use the arrow keys to read values.`}
        onPointerMove={(e) => {
          const ratio = (e.clientX - e.currentTarget.getBoundingClientRect().left - left) / Math.max(1, width - left - 8);
          setAt(Math.max(0, Math.min(count - 1, Math.round(ratio * (count - 1)))));
        }}
        onPointerLeave={() => setAt(null)}
        onBlur={() => setAt(null)}
        onKeyDown={(e) => {
          if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
          e.preventDefault();
          move(e.key === "ArrowLeft" ? -1 : 1);
        }}
      >
        <svg width={width} height={height} aria-hidden>
          <defs>
            <linearGradient id={fill} x1="0" y1="0" x2="0" y2="1">
              <stop offset="0" stop-color={series[0]?.color} stop-opacity=".22" />
              <stop offset="1" stop-color={series[0]?.color} stop-opacity="0" />
            </linearGradient>
          </defs>
          {[0, 0.5, 1].map((part) => (
            <g key={part}>
              <line class="grid" x1={left} x2={width} y1={y(max * part)} y2={y(max * part)} />
              <text x={left - 8} y={y(max * part) + 4} text-anchor="end">
                {format(max * part)}
              </text>
            </g>
          ))}
          {labels.map((text, i) =>
            i % every === 0 && x(i) < width - 50 ? (
              <text key={i} x={x(i)} y={height - 6} text-anchor={i === 0 ? "start" : "middle"}>
                {text}
              </text>
            ) : null,
          )}
          {series[0] && count > 1 && <path d={`${line(series[0].values)}L${x(count - 1)},${y(0)}L${x(0)},${y(0)}Z`} fill={`url(#${fill})`} />}
          {series.map((s) => (
            <path key={s.name} d={line(s.values)} fill="none" stroke={s.color} stroke-width="2" stroke-linejoin="round" />
          ))}
          {at !== null && (
            <>
              <line class="cursor" x1={x(at)} x2={x(at)} y1={top} y2={height - bottom} />
              {series.map((s) => (
                <circle key={s.name} cx={x(at)} cy={y(s.values[at] ?? 0)} r="4" fill={s.color} class="dot" />
              ))}
            </>
          )}
        </svg>
        {at !== null && (
          <div class="chart-tip" role="status" style={x(at) > width / 2 ? { right: width - x(at) + 12 } : { left: x(at) + 12 }}>
            <b>{labels[at]}</b>
            {series.map((s) => (
              <span key={s.name}>
                <i style={{ background: s.color }} />
                {s.name}
                <em>{format(s.values[at] ?? 0)}</em>
              </span>
            ))}
          </div>
        )}
      </div>
    </figure>
  );
}

export function Sparkline({ values, label, color = "var(--relay-accent)" }: { values: number[]; label: string; color?: string }) {
  if (values.length < 2) return null;
  const max = Math.max(...values) || 1;
  const min = Math.min(...values, max * 0.9);
  const span = max - min || 1;
  const points = values.map((v, i) => `${((i / (values.length - 1)) * 200).toFixed(1)},${(38 - ((v - min) / span) * 36).toFixed(1)}`).join(" ");
  return (
    <svg class="sparkline" viewBox="0 0 200 40" preserveAspectRatio="none" role="img" aria-label={label}>
      <polyline points={points} fill="none" stroke={color} stroke-width="1.5" vector-effect="non-scaling-stroke" />
    </svg>
  );
}

export interface BarItem {
  key: string;
  label: ComponentChildren;
  value: number;
  shown?: string;
}

/** Ranked rows with the share drawn behind the label. */
export function BarList({ items, empty = "Nothing recorded in this period.", tone }: { items: BarItem[]; empty?: string; tone?: "danger" }) {
  if (!items.length) return <p class="quiet">{empty}</p>;
  const max = Math.max(...items.map((i) => i.value)) || 1;
  return (
    <ol class={tone ? `bars bars-${tone}` : "bars"}>
      {items.map((item) => (
        <li key={item.key} style={{ "--share": `${(item.value / max) * 100}%` }}>
          <span>{item.label}</span>
          <b>{item.shown ?? compactNumber(item.value)}</b>
        </li>
      ))}
    </ol>
  );
}

export function Meter({ percent, label, tone }: { percent: number; label: string; tone?: "warn" | "danger" }) {
  const value = Math.max(0, Math.min(100, percent || 0));
  return (
    <span class={`meter ${tone ? `tone-${tone}` : ""}`} role="meter" aria-label={label} aria-valuenow={Math.round(value)} aria-valuemin={0} aria-valuemax={100}>
      <i style={{ width: `${value}%` }} />
    </span>
  );
}
