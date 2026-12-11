// Interactive Icicle FlameChart MDX component for Micropod static blog posts.
// SSRs the initial profile SVG cleanly so there is zero layout shift; charts-client.js
// hydrates profile comparison tabs, Proportional-CPU scaling, click-to-zoom,
// live frame search, and floating graphite tooltips.

import { createElement as h } from "react";
import { uid } from "./shared.jsx";
import FLAME_DATA from "./flamechart-data.json";

export const FLAME_CATS = {
  net: { label: "VirtioNet", fill: "oklch(55% 0.16 256)", stroke: "oklch(44% 0.17 260)" },
  fs: { label: "VirtioFs", fill: "oklch(54% 0.13 160)", stroke: "oklch(43% 0.13 162)" },
  hvf: { label: "HVF / vCPU", fill: "oklch(52% 0.12 282)", stroke: "oklch(42% 0.13 284)" },
  cache: { label: "Caches", fill: "oklch(62% 0.14 68)", stroke: "oklch(48% 0.14 64)" },
  runtime: { label: "Lock / Mem / GC", fill: "oklch(57% 0.16 25)", stroke: "oklch(45% 0.16 25)" },
  kernel: { label: "Kernel / Syscall", fill: "oklch(56% 0.08 232)", stroke: "oklch(44% 0.08 234)" },
  other: { label: "Other", fill: "oklch(64% 0.018 254)", stroke: "oklch(50% 0.020 255)" },
};

function maxDepthOf(node, depth = 0) {
  const kids = node?.k;
  if (!kids || !kids.length) return depth;
  let best = depth;
  for (const ch of kids) {
    const d = maxDepthOf(ch, depth + 1);
    if (d > best) best = d;
  }
  return best;
}

function collectCats(node, out) {
  if (!node) return;
  if (node.c && FLAME_CATS[node.c]) out.add(node.c);
  if (node.k) {
    for (const ch of node.k) collectCats(ch, out);
  }
}

function layoutFrames(node, totalVal, width, rowH, gap) {
  const rects = [];
  function walk(n, x, depth) {
    const w = totalVal > 0 ? (n.v / totalVal) * width : 0;
    if (w < 1.2) return;
    rects.push({
      n: n.n,
      v: n.v,
      s: n.s || 0,
      c: n.c || "other",
      x,
      y: depth * (rowH + gap),
      w,
      depth,
    });
    if (n.k && n.k.length) {
      let cx = x;
      for (const ch of n.k) {
        const cw = totalVal > 0 ? (ch.v / totalVal) * width : 0;
        walk(ch, cx, depth + 1);
        cx += cw;
      }
    }
  }
  walk(node, 0, 0);
  return rects;
}

function shortLabel(name, widthPx) {
  const maxChars = Math.floor((widthPx - 10) / 6.3);
  if (maxChars < 4) return "";
  if (name.length <= maxChars) return name;
  return name.slice(0, maxChars - 1) + "\u2026";
}

export function FlameChart({
  title,
  subtitle,
  footer,
  profiles = [],
  defaultIndex = 0,
  searchPlaceholder = "Filter frames (e.g. memmove, mutex, WalkDir)...",
}) {
  const resolved = profiles
    .map((p, idx) => {
      const entry = p.dataset ? FLAME_DATA[p.dataset] : null;
      const tree = p.tree ?? entry?.tree;
      const unit = p.unit ?? entry?.unit ?? "samples";
      if (!tree) return null;
      return {
        id: p.id ?? `p${idx}`,
        label: p.label ?? tree.n,
        badge: p.badge ?? "",
        badgeTone: p.badgeTone ?? "neutral",
        metric: p.metric ?? "",
        unit,
        tree,
      };
    })
    .filter(Boolean);

  if (!resolved.length) return null;

  const activeIdx = Math.min(Math.max(0, defaultIndex), resolved.length - 1);
  const active = resolved[activeIdx];
  const W = 740;
  const ROW_H = 22;
  const GAP = 2;
  const depth = Math.max(
    ...resolved.map((p) => maxDepthOf(p.tree, 0))
  );
  const svgH = (depth + 1) * (ROW_H + GAP) + 6;
  const rects = layoutFrames(active.tree, active.tree.v, W, ROW_H, GAP);
  const presentCats = new Set();
  for (const p of resolved) collectCats(p.tree, presentCats);
  const catList = ["net", "fs", "hvf", "cache", "runtime", "kernel", "other"].filter(
    (c) => presentCats.has(c)
  );

  const chartId = uid("fc", `${title}-${resolved.map((p) => p.id).join("-")}`);
  const payload = JSON.stringify({
    activeIdx,
    rowH: ROW_H,
    gap: GAP,
    width: W,
    svgH,
    profiles: resolved,
  });

  return h(
    "figure",
    {
      className: "fig bc fc",
      id: chartId,
      "data-bklit-flamechart": "true",
    },
    h(
      "figcaption",
      { className: "bc-head fc-head" },
      h(
        "div",
        { className: "bc-head-copy" },
        title && h("span", { className: "bc-title" }, title),
        subtitle && h("span", { className: "bc-subtitle" }, subtitle)
      ),
      resolved.length > 1 &&
        h(
          "div",
          { className: "fc-tabs", role: "tablist", "aria-label": "Profile snapshots" },
          resolved.map((p, i) =>
            h(
              "button",
              {
                key: p.id,
                type: "button",
                role: "tab",
                className: `fc-tab${i === activeIdx ? " is-active" : ""}`,
                "aria-selected": i === activeIdx ? "true" : "false",
                "data-fc-tab": String(i),
              },
              h("span", { className: "fc-tab-lbl" }, p.label),
              p.badge &&
                h(
                  "span",
                  { className: `fc-tab-badge fc-tab-badge--${p.badgeTone}` },
                  p.badge
                )
            )
          )
        )
    ),
    h(
      "div",
      { className: "fc-toolbar" },
      h(
        "div",
        { className: "fc-toolbar-left" },
        h("input", {
          type: "search",
          className: "fc-search",
          placeholder: searchPlaceholder,
          "aria-label": "Filter flamechart frames",
          "data-fc-search": "true",
        }),
        h("span", { className: "fc-match-pill", "data-fc-match": "true", hidden: true }),
        h(
          "button",
          {
            type: "button",
            className: "fc-btn fc-reset",
            "data-fc-reset": "true",
            hidden: true,
          },
          "Reset zoom"
        )
      ),
      h(
        "div",
        { className: "fc-toolbar-right" },
        resolved.length > 1 &&
          h(
            "button",
            {
              type: "button",
              className: "fc-btn fc-scale-btn",
              "data-fc-scale": "true",
              "aria-pressed": "false",
              title: "Scale bar width relative to baseline total CPU samples",
            },
            "Scale: Fill 100%"
          ),
        h(
          "span",
          { className: "fc-meta-readout", "data-fc-readout": "true" },
          `${active.tree.v.toLocaleString("en-US")} ${active.unit}${active.metric ? ` \u00b7 ${active.metric}` : ""}`
        )
      )
    ),
    h(
      "div",
      { className: "bc-stage fc-stage" },
      h(
        "svg",
        {
          className: "fc-svg",
          viewBox: `0 0 ${W} ${svgH}`,
          role: "img",
          "aria-label": title || "CPU Flamechart",
          "data-fc-svg": "true",
        },
        rects.map((r, i) => {
          const cat = FLAME_CATS[r.c] || FLAME_CATS.other;
          const lbl = shortLabel(r.n, r.w);
          const pct = ((r.v / Math.max(active.tree.v, 1)) * 100).toFixed(1);
          return h(
            "g",
            { key: i, className: "fc-frame", "data-idx": String(i) },
            h("rect", {
              x: r.x.toFixed(1),
              y: r.y,
              width: Math.max(1, r.w - 1).toFixed(1),
              height: ROW_H,
              rx: 3,
              fill: cat.fill,
              stroke: cat.stroke,
              strokeWidth: 0.75,
            }),
            lbl &&
              h(
                "text",
                {
                  x: (r.x + 5).toFixed(1),
                  y: r.y + ROW_H / 2 + 3.5,
                  className: "fc-lbl",
                },
                lbl
              ),
            h("title", null, `${r.n} (${r.v} ${active.unit}, ${pct}%)`)
          );
        })
      ),
      h("div", {
        className: "bc-tooltip fc-tooltip",
        role: "status",
        "aria-live": "polite",
        hidden: true,
      })
    ),
    h(
      "div",
      { className: "fc-legend-row" },
      h(
        "div",
        { className: "fc-legend" },
        catList.map((key) =>
          h(
            "span",
            { key, className: "fc-cat-chip" },
            h("i", { className: "fc-cat-dot", style: { background: FLAME_CATS[key].fill } }),
            FLAME_CATS[key].label
          )
        )
      ),
      h("span", { className: "fc-hint" }, "Click any frame to zoom \u00b7 hover for self & inclusive %")
    ),
    footer && h("div", { className: "bc-footer" }, footer),
    h("script", {
      type: "application/json",
      className: "fc-data",
      dangerouslySetInnerHTML: { __html: payload.replace(/</g, "\\u003c") },
    })
  );
}
