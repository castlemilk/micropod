// Bklit-inspired ProgressionChart (Area + Monotone Line + Crosshair + Annotations)
// Ideal for commit-by-commit optimization stories, highlighting regressions caught
// and reverted alongside the final win.

import { createElement as h } from "react";
import {
  SERIES_PALETTE,
  ALERT_COLOR,
  WIN_COLOR,
  ChartShell,
  uid,
  niceTicks,
  fmtNum,
  fmtVal,
  monotonePath,
} from "./shared.jsx";

export function ProgressionChart({
  title,
  subtitle,
  footer,
  unit = "ms",
  seriesLabel = "Measured",
  points = [],
  baselineLine,
  higherIsBetter = false,
  height = 285,
  fadedOpacity = 0.35,
}) {
  const primary = SERIES_PALETTE[0];
  const idPrefix = uid("bc-prog", `${title}-${points.length}`);

  const W = 740;
  const H = height;
  const pad = { top: 46, right: 32, bottom: 58, left: 60 };
  const xInset = 28;
  const plotW = W - pad.left - pad.right;
  const innerW = Math.max(40, plotW - xInset * 2);
  const plotH = H - pad.top - pad.bottom;

  const vals = points.map((p) => Number(p.value ?? 0));
  if (baselineLine) vals.push(Number(baselineLine.value));
  const { max: yMax, ticks } = niceTicks(Math.max(...vals, 1) * 1.08, 4);

  const n = Math.max(points.length, 1);
  const xOf = (i) =>
    n === 1 ? pad.left + plotW / 2 : pad.left + xInset + (i / (n - 1)) * innerW;
  const yOf = (v) => pad.top + plotH - (Math.max(0, v) / yMax) * plotH;

  const coords = points.map((p, i) => ({
    ...p,
    x: xOf(i),
    y: yOf(Number(p.value ?? 0)),
  }));

  const lineD = monotonePath(coords);
  const baseY = pad.top + plotH;
  const areaD =
    coords.length >= 2
      ? `${lineD} L${coords[coords.length - 1].x.toFixed(2)},${baseY.toFixed(2)} L${coords[0].x.toFixed(2)},${baseY.toFixed(2)} Z`
      : "";

  const legend = [{ label: seriesLabel, color: primary.solid }];
  if (baselineLine) {
    legend.push({ label: baselineLine.label, color: SERIES_PALETTE[1].solid });
  }

  const slotW = n > 1 ? plotW / (n - 1) : plotW;

  return h(
    ChartShell,
    { title, subtitle, legend, footer, chartType: "progression", fadedOpacity },
    h(
      "svg",
      {
        className: "bc-svg",
        viewBox: `0 0 ${W} ${H}`,
        role: "img",
        "aria-label": title || "Optimization progression chart",
      },
      h(
        "defs",
        null,
        h(
          "linearGradient",
          { id: `${idPrefix}-area`, x1: "0", y1: "0", x2: "0", y2: "1" },
          h("stop", { offset: "0%", stopColor: primary.areaFrom }),
          h("stop", { offset: "100%", stopColor: primary.areaTo })
        )
      ),
      // 1. Horizontal gridlines
      h(
        "g",
        { className: "bc-grid" },
        ticks.map((t, ti) => {
          const y = yOf(t);
          return h(
            "g",
            { key: ti },
            h("line", {
              x1: pad.left,
              y1: y,
              x2: W - pad.right,
              y2: y,
              className: t === 0 ? "bc-axis-line" : "bc-grid-line",
            }),
            h(
              "text",
              {
                x: pad.left - 10,
                y: y + 4,
                textAnchor: "end",
                className: "bc-tick",
              },
              fmtNum(t)
            )
          );
        }),
        unit &&
          h(
            "text",
            {
              x: pad.left - 10,
              y: pad.top - 16,
              textAnchor: "end",
              className: "bc-unit-lbl",
            },
            unit
          )
      ),
      // 2. Optional baseline reference dashed rule (label tucked cleanly below-left)
      baselineLine &&
        h(
          "g",
          { className: "bc-ref-line" },
          h("line", {
            x1: pad.left,
            y1: yOf(baselineLine.value),
            x2: W - pad.right,
            y2: yOf(baselineLine.value),
            stroke: SERIES_PALETTE[1].stroke,
            strokeWidth: 1.25,
            strokeDasharray: "5 4",
          }),
          h(
            "text",
            {
              x: pad.left + 8,
              y: Math.min(baseY - 6, yOf(baselineLine.value) + 15),
              textAnchor: "start",
              className: "bc-ref-lbl",
            },
            `${baselineLine.label}: ${fmtVal(baselineLine.value, unit)}`
          )
        ),
      // 3. Area fill + monotone curve
      areaD && h("path", { d: areaD, fill: `url(#${idPrefix}-area)`, className: "bc-area-fill" }),
      lineD &&
        h("path", {
          d: lineD,
          fill: "none",
          stroke: primary.solid,
          strokeWidth: 2.5,
          strokeLinecap: "round",
          strokeLinejoin: "round",
          className: "bc-line-path",
        }),
      // 4. Interactive crosshair (moved dynamically by charts-client.js)
      h("line", {
        x1: coords[0]?.x ?? pad.left,
        y1: pad.top - 4,
        x2: coords[0]?.x ?? pad.left,
        y2: baseY,
        className: "bc-crosshair",
        hidden: true,
      }),
      // 5. Data point groups, inline callout badges, and hit bands
      coords.map((pt, i) => {
        const isWarn = pt.tone === "warn";
        const isWin = pt.tone === "win";
        const dotColor = isWarn ? ALERT_COLOR.solid : isWin ? WIN_COLOR.solid : primary.solid;

        const baseVal = baselineLine?.value ?? points[0]?.value ?? pt.value;
        const pct = baseVal ? ((pt.value - baseVal) / baseVal) * 100 : 0;
        const pctStr =
          i === 0 && !baselineLine
            ? "baseline"
            : `${pct > 0 ? "+" : ""}${pct.toFixed(1)}% vs base`;

        const tipPayload = JSON.stringify({
          title: pt.label,
          sub: pt.commit ? `commit ${pt.commit}` : null,
          badge: pt.badge || pctStr,
          badgeTone: isWarn ? "warn" : isWin ? "win" : "neutral",
          rows: [
            {
              label: seriesLabel,
              color: dotColor,
              value: fmtVal(pt.value, unit),
              win: isWin,
            },
            ...(pt.note
              ? [{ label: "Note", color: "transparent", value: pt.note, meta: true }]
              : []),
          ],
        });

        const bandX = i === 0 ? pad.left - 16 : pt.x - slotW / 2;
        const bandW = i === 0 || i === n - 1 ? slotW / 2 + 16 : slotW;

        return h(
          "g",
          {
            key: i,
            className: "bc-group bc-point-group",
            tabIndex: 0,
            "data-group": String(i),
            "data-point-x": String(pt.x),
            "data-tooltip": tipPayload,
            "data-anchor-x": String(pt.x / W),
            "data-anchor-y": String(Math.max(0.14, (pt.y - 10) / H)),
          },
          // Outer glow ring
          h("circle", {
            cx: pt.x,
            cy: pt.y,
            r: isWarn || isWin ? 11 : 8,
            fill: dotColor,
            opacity: isWarn || isWin ? 0.18 : 0.12,
            className: "bc-pt-halo",
          }),
          // Core point dot
          h("circle", {
            cx: pt.x,
            cy: pt.y,
            r: isWarn || isWin ? 5.5 : 4.5,
            fill: dotColor,
            stroke: "var(--color-paper)",
            strokeWidth: 2,
            className: "bc-pt-dot",
          }),
          // Value label (or callout pill on warn/win points)
          pt.callout
            ? (() => {
                const pillW = pt.callout.length * 6.5 + 18;
                const pillX = Math.min(
                  W - pad.right - pillW,
                  Math.max(pad.left + 4, pt.x - pillW / 2)
                );
                const pillY = Math.max(4, pt.y - 34);
                return h(
                  "g",
                  { className: "bc-delta-tag" },
                  h("rect", {
                    x: pillX,
                    y: pillY,
                    width: pillW,
                    height: 20,
                    rx: 10,
                    className: isWarn ? "bc-pill bc-pill--warn" : "bc-pill bc-pill--win",
                  }),
                  h(
                    "text",
                    {
                      x: pillX + pillW / 2,
                      y: pillY + 13.5,
                      textAnchor: "middle",
                      className: isWarn ? "bc-pill-txt bc-pill-txt--warn" : "bc-pill-txt bc-pill-txt--win",
                    },
                    pt.callout
                  )
                );
              })()
            : h(
                "text",
                {
                  x: pt.x,
                  y: pt.y - 12,
                  textAnchor: "middle",
                  className: isWin ? "bc-val-lbl bc-val-lbl--win" : "bc-val-lbl",
                },
                fmtNum(pt.value)
              ),
          // X-axis label + commit hash
          h(
            "text",
            {
              x: pt.x,
              y: baseY + 19,
              textAnchor: "middle",
              className: "bc-cat-lbl",
            },
            pt.label
          ),
          pt.commit &&
            h(
              "text",
              {
                x: pt.x,
                y: baseY + 35,
                textAnchor: "middle",
                className: "bc-commit-lbl",
              },
              pt.commit
            ),
          // Full vertical hover hit column
          h("rect", {
            x: bandX,
            y: pad.top - 12,
            width: Math.max(24, bandW),
            height: plotH + 54,
            fill: "transparent",
            className: "bc-hit",
          })
        );
      })
    )
  );
}
