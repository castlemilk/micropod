// Bklit-inspired ComparisonChart (Paired Dumbbell + Individual Trial Dots)
// Visualizes paired A/B benchmarks with medians, directional improvement rails,
// and raw per-pair trial samples plotted transparently on the real axis.

import { createElement as h } from "react";
import {
  SERIES_PALETTE,
  ChartShell,
  uid,
  niceTicks,
  fmtNum,
  fmtVal,
  computeDelta,
} from "./shared.jsx";

export function ComparisonChart({
  title,
  subtitle,
  footer,
  unit = "ms",
  higherIsBetter = false,
  seriesLabels = ["Micropod HVF", "Baseline"],
  rows = [],
  scale = "global",
  fadedOpacity = 0.28,
}) {
  const optColor = SERIES_PALETTE[0];
  const baseColor = SERIES_PALETTE[1];
  const idPrefix = uid("bc-cmp", `${title}-${rows.length}`);

  const W = 740;
  const labelW = 186;
  const deltaW = 90;
  const pad = { top: 30, right: 16, bottom: scale === "global" ? 32 : 16, left: 16 };
  const plotX = pad.left + labelW + 12;
  const plotW = W - plotX - deltaW - pad.right;
  const rowH = 62;
  const H = pad.top + rows.length * rowH + pad.bottom;

  const allVals = rows.flatMap((r) => [
    r.baseline,
    r.optimized,
    ...(r.baselineRuns ?? []),
    ...(r.optimizedRuns ?? []),
  ]);
  const { max: globalMax, ticks } = niceTicks(Math.max(...allVals, 1), 5);

  const legend = [
    { label: seriesLabels[0], color: optColor.solid },
    { label: seriesLabels[1], color: baseColor.solid },
  ];

  return h(
    ChartShell,
    { title, subtitle, legend, footer, chartType: "comparison", fadedOpacity },
    h(
      "svg",
      {
        className: "bc-svg",
        viewBox: `0 0 ${W} ${H}`,
        role: "img",
        "aria-label": title || "Paired benchmark comparison",
      },
      h(
        "defs",
        null,
        h(
          "linearGradient",
          { id: `${idPrefix}-rail`, x1: "0", y1: "0", x2: "1", y2: "0" },
          h("stop", { offset: "0%", stopColor: optColor.solid }),
          h("stop", { offset: "100%", stopColor: baseColor.solid })
        )
      ),
      // 1. Vertical gridlines (global axis OR clean normalized guide header for row scale)
      scale === "global"
        ? h(
            "g",
            { className: "bc-grid" },
            ticks.map((t, ti) => {
              const gx = plotX + (t / globalMax) * plotW;
              return h(
                "g",
                { key: ti },
                h("line", {
                  x1: gx,
                  y1: pad.top - 4,
                  x2: gx,
                  y2: H - pad.bottom + 4,
                  className: t === 0 ? "bc-axis-line" : "bc-grid-line",
                }),
                h(
                  "text",
                  {
                    x: gx,
                    y: H - 10,
                    textAnchor: ti === 0 ? "start" : ti === ticks.length - 1 ? "end" : "middle",
                    className: "bc-tick",
                  },
                  `${fmtNum(t, { compact: true })}${ti === ticks.length - 1 && unit ? ` ${unit}` : ""}`
                )
              );
            }),
            h(
              "text",
              {
                x: plotX + plotW,
                y: pad.top - 10,
                textAnchor: "end",
                className: "bc-unit-lbl",
              },
              higherIsBetter ? "higher is better →" : "← lower is better (dots = individual trials)"
            )
          )
        : h(
            "g",
            { className: "bc-grid" },
            [0, 0.25, 0.5, 0.75, 1].map((f, ti) =>
              h("line", {
                key: ti,
                x1: plotX + f * plotW,
                y1: pad.top - 2,
                x2: plotX + f * plotW,
                y2: H - pad.bottom + 2,
                className: ti === 0 ? "bc-axis-line" : "bc-grid-line",
              })
            ),
            h(
              "text",
              { x: plotX, y: pad.top - 10, textAnchor: "start", className: "bc-unit-lbl" },
              "0 (per-row scale)"
            ),
            h(
              "text",
              { x: plotX + plotW, y: pad.top - 10, textAnchor: "end", className: "bc-unit-lbl" },
              higherIsBetter ? "higher wins → · dots = trials" : "← lower wins · dots = trials"
            )
          ),
      // 2. Rows
      rows.map((row, ri) => {
        const ry = pad.top + ri * rowH;
        const cy = ry + rowH / 2 + 2;
        const rowVals = [
          row.baseline,
          row.optimized,
          ...(row.baselineRuns ?? []),
          ...(row.optimizedRuns ?? []),
        ];
        const rowMax = scale === "global" ? globalMax : Math.max(...rowVals, 1) * 1.15;
        const xOf = (v) => plotX + (Math.max(0, v) / rowMax) * plotW;

        const xOpt = xOf(row.optimized);
        const xBase = xOf(row.baseline);
        const leftX = Math.min(xOpt, xBase);
        const rightX = Math.max(xOpt, xBase);
        const crowded = Math.abs(xBase - xOpt) < 52;
        const optIsLeft = xOpt <= xBase;
        const rowUnit = row.unit ?? unit;

        const delta =
          row.badge !== undefined
            ? { text: row.badge, better: !row.neutral, neutral: !!row.neutral }
            : computeDelta(row.optimized, row.baseline, higherIsBetter);

        const tipRows = [
          {
            label: `${seriesLabels[0]} median`,
            color: optColor.solid,
            value: fmtVal(row.optimized, rowUnit),
            win: delta.better,
          },
          {
            label: `${seriesLabels[1]} median`,
            color: baseColor.solid,
            value: fmtVal(row.baseline, rowUnit),
            win: !delta.better && !delta.neutral,
          },
        ];
        if (row.optimizedRuns?.length) {
          tipRows.push({
            label: `${seriesLabels[0]} runs`,
            color: "transparent",
            value: row.optimizedRuns.map((v) => fmtNum(v)).join(", "),
            meta: true,
          });
        }
        if (row.baselineRuns?.length) {
          tipRows.push({
            label: `${seriesLabels[1]} runs`,
            color: "transparent",
            value: row.baselineRuns.map((v) => fmtNum(v)).join(", "),
            meta: true,
          });
        }

        const tipPayload = JSON.stringify({
          title: row.label,
          sub: row.sublabel || null,
          badge: delta.text || null,
          badgeTone: delta.neutral ? "neutral" : delta.better ? "win" : "muted",
          rows: tipRows,
        });

        return h(
          "g",
          {
            key: ri,
            className: "bc-group",
            tabIndex: 0,
            "data-group": String(ri),
            "data-tooltip": tipPayload,
            "data-anchor-x": String(((xOpt + xBase) / 2) / W),
            "data-anchor-y": String((ry + 12) / H),
          },
          h("rect", {
            x: 6,
            y: ry + 3,
            width: W - 12,
            height: rowH - 6,
            rx: 6,
            className: "bc-hover-band",
          }),
          ri < rows.length - 1 &&
            h("line", {
              x1: 14,
              y1: ry + rowH,
              x2: W - 14,
              y2: ry + rowH,
              className: "bc-row-sep",
            }),
          // Row label + sublabel
          h(
            "text",
            { x: pad.left, y: row.sublabel ? cy - 4 : cy + 4, className: "bc-h-lbl" },
            row.label
          ),
          row.sublabel &&
            h("text", { x: pad.left, y: cy + 12, className: "bc-sub-lbl" }, row.sublabel),
          // Faint baseline guide line
          h("line", {
            x1: plotX,
            y1: cy,
            x2: plotX + plotW,
            y2: cy,
            className: "bc-dumbbell-track",
          }),
          // Individual raw trial dots (baseline)
          (row.baselineRuns ?? []).map((v, di) =>
            h("circle", {
              key: `b${di}`,
              cx: xOf(v),
              cy: cy + ((di % 2 === 0 ? -1 : 1) * 7),
              r: 3,
              fill: baseColor.solid,
              opacity: 0.45,
              "data-series": "1",
            })
          ),
          // Individual raw trial dots (optimized)
          (row.optimizedRuns ?? []).map((v, di) =>
            h("circle", {
              key: `o${di}`,
              cx: xOf(v),
              cy: cy + ((di % 2 === 0 ? -1 : 1) * 7),
              r: 3,
              fill: optColor.solid,
              opacity: 0.45,
              "data-series": "0",
            })
          ),
          // Connecting gradient rail between baseline and optimized medians
          h("line", {
            x1: leftX,
            y1: cy,
            x2: rightX,
            y2: cy,
            stroke: `url(#${idPrefix}-rail)`,
            strokeWidth: 4,
            strokeLinecap: "round",
            className: "bc-dumbbell-rail",
          }),
          // Baseline hollow ring marker + collision-free label
          h(
            "g",
            { "data-series": "1" },
            h("circle", {
              cx: xBase,
              cy,
              r: 5.5,
              fill: "var(--color-paper)",
              stroke: baseColor.stroke,
              strokeWidth: 2.5,
            }),
            h(
              "text",
              {
                x: crowded ? (optIsLeft ? xBase + 11 : xBase - 11) : xBase,
                y: crowded ? cy + 4 : cy - 12,
                textAnchor: crowded ? (optIsLeft ? "start" : "end") : "middle",
                className: "bc-val-lbl",
              },
              fmtVal(row.baseline, scale === "row" ? rowUnit : "")
            )
          ),
          // Optimized solid Cobalt marker + halo + collision-free label
          h(
            "g",
            { "data-series": "0" },
            h("circle", {
              cx: xOpt,
              cy,
              r: 10,
              fill: optColor.solid,
              opacity: 0.14,
            }),
            h("circle", {
              cx: xOpt,
              cy,
              r: 6,
              fill: optColor.solid,
              stroke: "var(--color-paper)",
              strokeWidth: 2,
            }),
            h(
              "text",
              {
                x: crowded ? (optIsLeft ? xOpt - 11 : xOpt + 11) : xOpt,
                y: crowded ? cy + 4 : cy - 12,
                textAnchor: crowded ? (optIsLeft ? "end" : "start") : "middle",
                className: "bc-val-lbl bc-val-lbl--win",
              },
              fmtVal(row.optimized, scale === "row" ? rowUnit : "")
            )
          ),
          // Right delta badge
          delta.text &&
            h(
              "g",
              { className: "bc-delta-tag" },
              h("rect", {
                x: W - pad.right - deltaW + 8,
                y: cy - 11,
                width: deltaW - 8,
                height: 22,
                rx: 11,
                className: delta.neutral
                  ? "bc-pill bc-pill--neutral"
                  : delta.better
                    ? "bc-pill bc-pill--win"
                    : "bc-pill bc-pill--muted",
              }),
              h(
                "text",
                {
                  x: W - pad.right - (deltaW - 8) / 2,
                  y: cy + 3.5,
                  textAnchor: "middle",
                  className: delta.neutral
                    ? "bc-pill-txt bc-pill-txt--neutral"
                    : delta.better
                      ? "bc-pill-txt bc-pill-txt--win"
                      : "bc-pill-txt bc-pill-txt--muted",
                },
                delta.text
              )
            ),
          h("rect", {
            x: 6,
            y: ry,
            width: W - 12,
            height: rowH,
            fill: "transparent",
            className: "bc-hit",
          })
        );
      })
    )
  );
}
