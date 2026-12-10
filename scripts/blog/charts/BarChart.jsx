// Bklit-inspired BarChart (vertical grouped OR horizontal comparison)
// Renders instant SSR SVG with Cobalt gradient fills, rounded outer caps,
// hairline dashed gridlines, delta pills, sibling hover dimming, and tooltip data.

import { createElement as h } from "react";
import {
  SERIES_PALETTE,
  ChartShell,
  uid,
  niceTicks,
  fmtNum,
  fmtVal,
  computeDelta,
  roundedTopRect,
  roundedRightRect,
} from "./shared.jsx";

export function BarChart({
  title,
  subtitle,
  footer,
  data = [],
  xKey = "label",
  series = [],
  unit = "",
  orientation = "vertical",
  higherIsBetter = true,
  scale = "global",
  lineCap = 5,
  fadedOpacity = 0.28,
  showValues = true,
  height,
}) {
  const palette = series.map((s, i) => {
    const base = SERIES_PALETTE[i % SERIES_PALETTE.length];
    return {
      ...s,
      from: s.from ?? s.color ?? base.from,
      to: s.to ?? s.color ?? base.to,
      solid: s.color ?? base.solid,
      stroke: s.stroke ?? base.stroke,
    };
  });

  const idPrefix = uid("bc-bar", `${title}-${orientation}-${data.length}-${series.length}`);
  const legend = palette.map((s) => ({ label: s.label, color: s.solid }));

  if (orientation === "horizontal") {
    return renderHorizontal({
      title,
      subtitle,
      footer,
      data,
      xKey,
      palette,
      unit,
      higherIsBetter,
      scale,
      lineCap,
      fadedOpacity,
      showValues,
      idPrefix,
      legend,
    });
  }

  return renderVertical({
    title,
    subtitle,
    footer,
    data,
    xKey,
    palette,
    unit,
    higherIsBetter,
    lineCap,
    fadedOpacity,
    showValues,
    height,
    idPrefix,
    legend,
  });
}

function renderVertical({
  title,
  subtitle,
  footer,
  data,
  xKey,
  palette,
  unit,
  higherIsBetter,
  lineCap,
  fadedOpacity,
  showValues,
  height,
  idPrefix,
  legend,
}) {
  const W = 740;
  const H = height ?? 316;
  const pad = { top: 52, right: 20, bottom: 54, left: 66 };
  const plotW = W - pad.left - pad.right;
  const plotH = H - pad.top - pad.bottom;

  const allVals = data.flatMap((d) => palette.map((s) => Number(d[s.key] ?? 0)));
  const rawMax = Math.max(...allVals, 1);
  const { max: yMax, ticks } = niceTicks(rawMax, 4);
  const yScale = (v) => pad.top + plotH - (Math.max(0, v) / yMax) * plotH;

  const nGroups = Math.max(data.length, 1);
  const nSeries = Math.max(palette.length, 1);
  const groupSpan = plotW / nGroups;
  const innerGroupW = Math.min(groupSpan * 0.72, nSeries * 44 + (nSeries - 1) * 6);
  const barGap = nSeries > 2 ? 4 : 6;
  const barW = Math.max(12, Math.min(44, (innerGroupW - barGap * (nSeries - 1)) / nSeries));
  const actualGroupW = barW * nSeries + barGap * (nSeries - 1);

  return h(
    ChartShell,
    { title, subtitle, legend, footer, chartType: "bar-v", fadedOpacity },
    h(
      "svg",
      {
        className: "bc-svg",
        viewBox: `0 0 ${W} ${H}`,
        role: "img",
        "aria-label": title || "Comparison bar chart",
      },
      h(
        "defs",
        null,
        palette.map((s, si) =>
          h(
            "linearGradient",
            { key: si, id: `${idPrefix}-g${si}`, x1: "0", y1: "0", x2: "0", y2: "1" },
            h("stop", { offset: "0%", stopColor: s.from }),
            h("stop", { offset: "100%", stopColor: s.to })
          )
        )
      ),
      // 1. Grid behind series (Bklit composition order)
      h(
        "g",
        { className: "bc-grid" },
        ticks.map((t, ti) => {
          const y = yScale(t);
          const isZero = t === 0;
          return h(
            "g",
            { key: ti },
            h("line", {
              x1: pad.left,
              y1: y,
              x2: W - pad.right,
              y2: y,
              className: isZero ? "bc-axis-line" : "bc-grid-line",
            }),
            h(
              "text",
              {
                x: pad.left - 10,
                y: y + 4,
                textAnchor: "end",
                className: "bc-tick",
              },
              fmtNum(t, { compact: true })
            )
          );
        }),
        unit &&
          h(
            "text",
            {
              x: pad.left - 10,
              y: pad.top - 18,
              textAnchor: "end",
              className: "bc-unit-lbl",
            },
            unit
          )
      ),
      // 2. Bar groups
      data.map((row, gi) => {
        const cx = pad.left + groupSpan * gi + groupSpan / 2;
        const startX = cx - actualGroupW / 2;
        const vals = palette.map((s) => Number(row[s.key] ?? 0));
        const bestVal = higherIsBetter ? Math.max(...vals) : Math.min(...vals);

        const delta =
          row.badge !== undefined
            ? { text: row.badge, better: !row.neutral, neutral: !!row.neutral }
            : palette.length >= 2
              ? computeDelta(vals[0], vals[1], higherIsBetter)
              : { text: "", better: false };

        const topY = Math.min(...vals.map((v) => yScale(v)));
        const tipPayload = JSON.stringify({
          title: row[xKey],
          sub: row.note || (higherIsBetter ? "Higher is better" : "Lower is better"),
          badge: delta.text || null,
          badgeTone: delta.neutral ? "neutral" : delta.better ? "win" : "muted",
          rows: palette.map((s, si) => ({
            label: s.label,
            color: s.solid,
            value: fmtVal(vals[si], row.unit ?? unit),
            win: vals[si] === bestVal,
          })),
        });

        // Wrap long x-axis labels across up to 2 lines cleanly
        const labelStr = String(row[xKey] ?? "");
        const lines = splitLabel(labelStr, nGroups >= 5 ? 14 : 18);

        return h(
          "g",
          {
            key: gi,
            className: "bc-group",
            tabIndex: 0,
            "data-group": String(gi),
            "data-tooltip": tipPayload,
            "data-anchor-x": String(cx / W),
            "data-anchor-y": String(Math.max(0.12, (topY - 8) / H)),
          },
          // Subtle hover highlight column
          h("rect", {
            x: pad.left + groupSpan * gi + 4,
            y: pad.top - 8,
            width: Math.max(0, groupSpan - 8),
            height: plotH + 8,
            rx: 6,
            className: "bc-hover-band",
          }),
          // Delta chip floating cleanly above the group's tallest bar + value label
          delta.text &&
            h(
              "g",
              { className: "bc-delta-tag" },
              h("rect", {
                x: cx - Math.max(24, delta.text.length * 3.7 + 10),
                y: Math.max(4, topY - 40),
                width: Math.max(48, delta.text.length * 7.4 + 20),
                height: 19,
                rx: 9.5,
                className: delta.neutral
                  ? "bc-pill bc-pill--neutral"
                  : delta.better
                    ? "bc-pill bc-pill--win"
                    : "bc-pill bc-pill--muted",
              }),
              h(
                "text",
                {
                  x: cx,
                  y: Math.max(4, topY - 40) + 13,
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
          // Bars inside the group
          palette.map((s, si) => {
            const v = vals[si];
            const bx = startX + si * (barW + barGap);
            const by = yScale(v);
            const bh = Math.max(2, pad.top + plotH - by);
            const isWin = v === bestVal;
            return h(
              "g",
              {
                key: si,
                className: "bc-bar-item",
                "data-series": String(si),
              },
              h("path", {
                d: roundedTopRect(bx, by, barW, bh, lineCap),
                fill: `url(#${idPrefix}-g${si})`,
                className: "bc-bar-path bc-anim-v",
                style: {
                  transformOrigin: `${bx + barW / 2}px ${pad.top + plotH}px`,
                  "--bc-delay": `${gi * 45 + si * 25}ms`,
                },
              }),
              showValues &&
                h(
                  "text",
                  {
                    x: bx + barW / 2,
                    y: by - 5,
                    textAnchor: "middle",
                    className: isWin ? "bc-val-lbl bc-val-lbl--win" : "bc-val-lbl",
                  },
                  fmtNum(v, { compact: true })
                )
            );
          }),
          // X-axis label
          h(
            "text",
            {
              x: cx,
              y: pad.top + plotH + 19,
              textAnchor: "middle",
              className: "bc-cat-lbl",
            },
            lines.map((ln, li) =>
              h("tspan", { key: li, x: cx, dy: li === 0 ? 0 : 14 }, ln)
            )
          ),
          // Transparent full-group hover hit target
          h("rect", {
            x: pad.left + groupSpan * gi,
            y: pad.top - 10,
            width: groupSpan,
            height: plotH + 46,
            fill: "transparent",
            className: "bc-hit",
          })
        );
      })
    )
  );
}

function renderHorizontal({
  title,
  subtitle,
  footer,
  data,
  xKey,
  palette,
  unit,
  higherIsBetter,
  scale,
  lineCap,
  fadedOpacity,
  showValues,
  idPrefix,
  legend,
}) {
  const nSeries = Math.max(palette.length, 1);
  const W = 740;
  const labelW = 162;
  const valColW = 92;
  const deltaColW = 68;
  const pad = { top: scale === "global" ? 28 : 14, right: 14, bottom: scale === "global" ? 28 : 12, left: 14 };
  const barX = pad.left + labelW + 10;
  const plotW = W - barX - valColW - deltaColW - pad.right;

  const barH = nSeries <= 2 ? 12 : 9;
  const barGap = 4;
  const innerH = nSeries * barH + (nSeries - 1) * barGap;
  const rowH = Math.max(44, innerH + 20);
  const H = pad.top + data.length * rowH + pad.bottom;

  const allVals = data.flatMap((d) => palette.map((s) => Number(d[s.key] ?? 0)));
  const globalMaxVal = Math.max(...allVals, 1);
  const { max: axisMax, ticks } = niceTicks(globalMaxVal, 4);

  return h(
    ChartShell,
    { title, subtitle, legend, footer, chartType: "bar-h", fadedOpacity },
    h(
      "svg",
      {
        className: "bc-svg",
        viewBox: `0 0 ${W} ${H}`,
        role: "img",
        "aria-label": title || "Horizontal comparison bar chart",
      },
      h(
        "defs",
        null,
        palette.map((s, si) =>
          h(
            "linearGradient",
            { key: si, id: `${idPrefix}-g${si}`, x1: "0", y1: "0", x2: "1", y2: "0" },
            h("stop", { offset: "0%", stopColor: s.to }),
            h("stop", { offset: "100%", stopColor: s.from })
          )
        )
      ),
      // 1. Vertical gridlines when global scale
      scale === "global" &&
        h(
          "g",
          { className: "bc-grid" },
          ticks.map((t, ti) => {
            const gx = barX + (t / axisMax) * plotW;
            return h(
              "g",
              { key: ti },
              h("line", {
                x1: gx,
                y1: pad.top - 4,
                x2: gx,
                y2: H - pad.bottom + 2,
                className: t === 0 ? "bc-axis-line" : "bc-grid-line",
              }),
              h(
                "text",
                {
                  x: gx,
                  y: H - 8,
                  textAnchor: ti === 0 ? "start" : ti === ticks.length - 1 ? "end" : "middle",
                  className: "bc-tick",
                },
                fmtNum(t, { compact: true })
              )
            );
          }),
          unit &&
            h(
              "text",
              {
                x: barX + plotW,
                y: pad.top - 10,
                textAnchor: "end",
                className: "bc-unit-lbl",
              },
              `${unit} (${higherIsBetter ? "higher wins" : "lower wins"})`
            )
        ),
      // 2. Rows
      data.map((row, ri) => {
        const ry = pad.top + ri * rowH;
        const vals = palette.map((s) => Number(row[s.key] ?? 0));
        const rowMax = scale === "global" ? axisMax : Math.max(...vals, 1e-9);
        const bestVal = higherIsBetter ? Math.max(...vals) : Math.min(...vals);
        const rowUnit = row.unit ?? unit;

        const delta =
          row.badge !== undefined
            ? { text: row.badge, better: !row.neutral, neutral: !!row.neutral }
            : row.note
              ? { text: row.note, better: true }
              : palette.length >= 2
                ? computeDelta(vals[0], vals[1], higherIsBetter)
                : { text: "", better: false };

        const tipPayload = JSON.stringify({
          title: row[xKey],
          sub: row.sub || (higherIsBetter ? "Higher is better" : "Lower is better"),
          badge: delta.text || null,
          badgeTone: delta.neutral ? "neutral" : delta.better ? "win" : "muted",
          rows: palette.map((s, si) => ({
            label: s.label,
            color: s.solid,
            value: fmtVal(vals[si], rowUnit),
            win: vals[si] === bestVal,
          })),
        });

        const barsTop = ry + (rowH - innerH) / 2;
        const lines = splitLabel(String(row[xKey] ?? ""), 22);

        return h(
          "g",
          {
            key: ri,
            className: "bc-group",
            tabIndex: 0,
            "data-group": String(ri),
            "data-tooltip": tipPayload,
            "data-anchor-x": String((barX + plotW * 0.55) / W),
            "data-anchor-y": String((ry + rowH * 0.35) / H),
          },
          // Row hover tint
          h("rect", {
            x: 6,
            y: ry + 2,
            width: W - 12,
            height: rowH - 4,
            rx: 6,
            className: "bc-hover-band",
          }),
          // Subtle row divider
          ri < data.length - 1 &&
            h("line", {
              x1: 14,
              y1: ry + rowH,
              x2: W - 14,
              y2: ry + rowH,
              className: "bc-row-sep",
            }),
          // Category label
          h(
            "text",
            {
              x: pad.left,
              y: lines.length > 1 ? ry + rowH / 2 - 4 : ry + rowH / 2 + 4,
              className: "bc-h-lbl",
            },
            lines.map((ln, li) =>
              h("tspan", { key: li, x: pad.left, dy: li === 0 ? 0 : 14 }, ln)
            )
          ),
          // Bars + track + values
          palette.map((s, si) => {
            const v = vals[si];
            const by = barsTop + si * (barH + barGap);
            const bw = Math.max(4, (Math.max(0, v) / rowMax) * plotW);
            const isWin = v === bestVal;
            return h(
              "g",
              { key: si, className: "bc-bar-item", "data-series": String(si) },
              h("rect", {
                x: barX,
                y: by,
                width: plotW,
                height: barH,
                rx: Math.min(lineCap, barH / 2),
                className: "bc-track",
              }),
              h("path", {
                d: roundedRightRect(barX, by, bw, barH, Math.min(lineCap, barH / 2)),
                fill: `url(#${idPrefix}-g${si})`,
                className: "bc-bar-path bc-anim-h",
                style: {
                  transformOrigin: `${barX}px ${by + barH / 2}px`,
                  "--bc-delay": `${ri * 35 + si * 20}ms`,
                },
              }),
              showValues &&
                h(
                  "text",
                  {
                    x: barX + plotW + valColW - 6,
                    y: by + barH - 2,
                    textAnchor: "end",
                    className: isWin ? "bc-h-val bc-h-val--win" : "bc-h-val",
                  },
                  fmtVal(v, rowUnit, { compact: v >= 10000 })
                )
            );
          }),
          // Right-hand delta pill
          delta.text &&
            h(
              "g",
              { className: "bc-delta-tag" },
              h("rect", {
                x: W - pad.right - deltaColW + 4,
                y: ry + rowH / 2 - 10,
                width: deltaColW - 4,
                height: 20,
                rx: 10,
                className: delta.neutral
                  ? "bc-pill bc-pill--neutral"
                  : delta.better
                    ? "bc-pill bc-pill--win"
                    : "bc-pill bc-pill--muted",
              }),
              h(
                "text",
                {
                  x: W - pad.right - deltaColW / 2 + 2,
                  y: ry + rowH / 2 + 3.5,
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
          // Hit target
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

function splitLabel(text, maxChars) {
  if (text.length <= maxChars) return [text];
  const words = text.split(/\s+/);
  const out = [];
  let cur = "";
  for (const w of words) {
    if (!cur) cur = w;
    else if (cur.length + 1 + w.length <= maxChars) cur += " " + w;
    else {
      out.push(cur);
      cur = w;
    }
  }
  if (cur) out.push(cur);
  if (out.length <= 2) return out;
  return [out[0], out.slice(1).join(" ")];
}
