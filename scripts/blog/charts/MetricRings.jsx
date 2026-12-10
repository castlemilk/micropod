// Bklit-inspired MetricRings (Concentric Radial Gauges for Order-of-Magnitude Drops)
// Solves linear bar collapse when a metric drops 15x–154x by encoding the
// remaining fraction on a crisp Cobalt inner ring against the 100% baseline outer ring.

import { createElement as h } from "react";
import { SERIES_PALETTE, ChartShell, uid } from "./shared.jsx";

export function MetricRings({
  title,
  subtitle,
  footer,
  items = [],
  fadedOpacity = 0.35,
}) {
  const cobalt = SERIES_PALETTE[0];
  const slate = SERIES_PALETTE[1];
  const idPrefix = uid("bc-ring", `${title}-${items.length}`);

  const legend = [
    { label: "Optimized (remaining %)", color: cobalt.solid },
    { label: "Baseline v0.20.0 (100%)", color: slate.solid },
  ];

  const size = 140;
  const cx = size / 2;
  const cy = size / 2;
  const rOuter = 58;
  const rInner = 45;
  const cOuter = 2 * Math.PI * rOuter;
  const cInner = 2 * Math.PI * rInner;

  return h(
    ChartShell,
    { title, subtitle, legend, footer, chartType: "rings", fadedOpacity },
    h(
      "div",
      { className: "bc-ring-grid" },
      items.map((item, idx) => {
        const before = Number(item.before ?? 100);
        const after = Number(item.after ?? 0);
        // Fraction remaining relative to baseline (clamped so 0.6% still draws a crisp Cobalt jewel arc)
        const rawFrac = before > 0 ? Math.min(1, Math.max(0, after / before)) : 0;
        const visualFrac = Math.max(0.035, rawFrac);
        const dashOffset = cInner * (1 - visualFrac);

        const pctSaved = before > 0 ? ((before - after) / before) * 100 : 0;
        const tipPayload = JSON.stringify({
          title: item.label,
          sub: item.detail || `${pctSaved.toFixed(1)}% reduction`,
          badge: item.delta,
          badgeTone: "win",
          rows: [
            { label: "Optimized", color: cobalt.solid, value: item.afterLabel, win: true },
            { label: "Baseline", color: slate.solid, value: item.beforeLabel, win: false },
          ],
        });

        return h(
          "div",
          {
            key: idx,
            className: "bc-group bc-ring-card",
            tabIndex: 0,
            "data-group": String(idx),
            "data-tooltip": tipPayload,
            "data-anchor-x": String((idx + 0.5) / Math.max(items.length, 1)),
            "data-anchor-y": "0.18",
          },
          h(
            "svg",
            {
              className: "bc-ring-svg",
              viewBox: `0 0 ${size} ${size}`,
              role: "img",
              "aria-label": `${item.label}: ${item.beforeLabel} to ${item.afterLabel} (${item.delta})`,
            },
            h(
              "defs",
              null,
              h(
                "linearGradient",
                { id: `${idPrefix}-g${idx}`, x1: "0", y1: "0", x2: "1", y2: "1" },
                h("stop", { offset: "0%", stopColor: cobalt.from }),
                h("stop", { offset: "100%", stopColor: cobalt.to })
              )
            ),
            // Outer ring: baseline 100%
            h("circle", {
              cx,
              cy,
              r: rOuter,
              fill: "none",
              stroke: slate.solid,
              strokeWidth: 7,
              opacity: 0.42,
            }),
            // Inner track
            h("circle", {
              cx,
              cy,
              r: rInner,
              fill: "none",
              stroke: "var(--color-paper-3)",
              strokeWidth: 8,
            }),
            // Inner active arc: remaining fraction after optimization
            h("circle", {
              cx,
              cy,
              r: rInner,
              fill: "none",
              stroke: `url(#${idPrefix}-g${idx})`,
              strokeWidth: 7,
              strokeLinecap: "round",
              strokeDasharray: `${cInner.toFixed(2)}`,
              strokeDashoffset: `${dashOffset.toFixed(2)}`,
              transform: `rotate(-90 ${cx} ${cy})`,
              className: "bc-ring-arc",
              style: {
                "--bc-ring-circ": `${cInner.toFixed(2)}`,
                "--bc-ring-off": `${dashOffset.toFixed(2)}`,
                "--bc-delay": `${idx * 80}ms`,
              },
            }),
            // Center headline multiplier (scales cleanly for 5–6 char values like -20.4%)
            h(
              "text",
              {
                x: cx,
                y: cy - 1,
                textAnchor: "middle",
                className: "bc-ring-val",
                style: String(item.delta ?? "").length >= 5 ? { fontSize: "17.5px" } : undefined,
              },
              item.delta
            ),
            item.deltaSub &&
              h(
                "text",
                {
                  x: cx,
                  y: cy + 15,
                  textAnchor: "middle",
                  className: "bc-ring-sub",
                },
                item.deltaSub
              )
          ),
          h("div", { className: "bc-ring-title" }, item.label),
          h(
            "div",
            { className: "bc-ring-nums" },
            h("span", { className: "bc-ring-before" }, item.beforeLabel),
            h("span", { className: "bc-ring-arrow", "aria-hidden": "true" }, "→"),
            h("span", { className: "bc-ring-after" }, item.afterLabel)
          )
        );
      })
    )
  );
}
