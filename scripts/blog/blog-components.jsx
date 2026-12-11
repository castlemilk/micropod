// Blog figures — Bklit-inspired composable MDX chart components & structured figures.
// All charts SSR to crisp responsive SVG with Cobalt tokens; charts-client.js adds
// hover dimming (fadedOpacity), floating graphite tooltips, crosshairs, and legend filters.

import { createElement as h } from "react";
import { BarChart } from "./charts/BarChart.jsx";
import { ComparisonChart } from "./charts/ComparisonChart.jsx";
import { ProgressionChart } from "./charts/ProgressionChart.jsx";
import { MetricRings } from "./charts/MetricRings.jsx";
import { FlameChart } from "./charts/FlameChart.jsx";

export { BarChart, ComparisonChart, ProgressionChart, MetricRings, FlameChart };

/* ------------------------------------------------------------------ */
/* DataTable — bordered table that fills its column and scrolls on     */
/* narrow screens.                                                     */
/* ------------------------------------------------------------------ */
export function DataTable({ title, columns, rows, align = [], footer }) {
  const alignFor = (i) => align[i] ?? "left";
  return h(
    "figure",
    { className: "fig dt" },
    title && h("figcaption", { className: "fig-title" }, title),
    h(
      "div",
      { className: "dt-scroll" },
      h(
        "table",
        null,
        h(
          "thead",
          null,
          h(
            "tr",
            null,
            columns.map((c, i) =>
              h("th", { key: i, style: { textAlign: alignFor(i) } }, c)
            )
          )
        ),
        h(
          "tbody",
          null,
          rows.map((r, i) =>
            h(
              "tr",
              { key: i },
              r.map((c, j) =>
                h("td", { key: j, style: { textAlign: alignFor(j) } }, c)
              )
            )
          )
        ),
        footer &&
          h(
            "tfoot",
            null,
            h(
              "tr",
              null,
              footer.map((c, i) =>
                h("td", { key: i, style: { textAlign: alignFor(i) } }, c)
              )
            )
          )
      )
    )
  );
}

/* ------------------------------------------------------------------ */
/* PerfChart — backward-compatible wrapper backed by our Bklit-style   */
/* horizontal BarChart so every existing MDX post upgrades cleanly.    */
/* ------------------------------------------------------------------ */
export function PerfChart({
  title,
  subtitle,
  footer,
  unit = "ms",
  columns = [],
  rows = [],
  scale = "row",
  higherIsBetter = false,
}) {
  const series = columns.map((label, idx) => ({
    key: `s${idx}`,
    label,
  }));
  const data = rows.map(({ label, values = [], note, badge, sub, unit: rowUnit }) => {
    const obj = { label, note, badge, sub, unit: rowUnit };
    values.forEach((v, idx) => {
      obj[`s${idx}`] = v;
    });
    return obj;
  });

  return h(BarChart, {
    title,
    subtitle,
    footer,
    data,
    xKey: "label",
    series,
    unit,
    orientation: "horizontal",
    scale,
    higherIsBetter,
    lineCap: 4,
  });
}

/* ------------------------------------------------------------------ */
/* StatGrid — headline numbers.                                        */
/* ------------------------------------------------------------------ */
export function StatGrid({ title, items }) {
  return h(
    "figure",
    { className: "fig sg" },
    title && h("figcaption", { className: "fig-title" }, title),
    h(
      "div",
      { className: "sg-grid" },
      items.map(({ value, label }, i) =>
        h(
          "div",
          { className: "sg-item", key: i },
          h("span", { className: "sg-value" }, value),
          h("span", { className: "sg-label" }, label)
        )
      )
    )
  );
}

/* ------------------------------------------------------------------ */
/* Flow — lanes of steps joined by arrows. accent marks the hot node.  */
/* ------------------------------------------------------------------ */
export function Flow({ title, lanes }) {
  return h(
    "figure",
    { className: "fig flow" },
    title && h("figcaption", { className: "fig-title" }, title),
    h(
      "div",
      { className: "flow-lanes" },
      lanes.map(({ steps, accent }, i) =>
        h(
          "div",
          { className: "flow-lane", key: i },
          steps.map((s, j) =>
            h(
              "span",
              { className: "flow-seg", key: j },
              h("span", { className: `flow-node${j === accent ? " accent" : ""}` }, s),
              j < steps.length - 1 && h("span", { className: "flow-arrow" }, "→")
            )
          )
        )
      )
    )
  );
}

/* ------------------------------------------------------------------ */
/* Callout — title + markdown body, left accent bar.                   */
/* ------------------------------------------------------------------ */
export function Callout({ title = "note", tone = "note", children }) {
  return h(
    "aside",
    { className: `callout callout-${tone}` },
    h("span", { className: "callout-title" }, `[ ${title} ]`),
    h("div", { className: "callout-body" }, children)
  );
}
