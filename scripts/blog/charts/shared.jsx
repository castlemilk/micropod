// Shared math, Cobalt series tokens, SVG primitives, and figure shell
// for Bklit-inspired composable MDX charts.

import { createElement as h } from "react";

export const SERIES_PALETTE = [
  {
    name: "cobalt",
    from: "oklch(60% 0.18 255)",
    to: "oklch(46% 0.20 262)",
    solid: "oklch(52% 0.19 258)",
    stroke: "oklch(42% 0.20 262)",
    areaFrom: "oklch(56% 0.18 258 / 0.24)",
    areaTo: "oklch(56% 0.18 258 / 0.01)",
  },
  {
    name: "slate",
    from: "oklch(78% 0.013 254)",
    to: "oklch(68% 0.017 255)",
    solid: "oklch(71% 0.016 254)",
    stroke: "oklch(56% 0.020 256)",
    areaFrom: "oklch(71% 0.016 254 / 0.18)",
    areaTo: "oklch(71% 0.016 254 / 0.01)",
  },
  {
    name: "emerald",
    from: "oklch(62% 0.13 158)",
    to: "oklch(49% 0.13 162)",
    solid: "oklch(54% 0.13 160)",
    stroke: "oklch(43% 0.13 162)",
    areaFrom: "oklch(54% 0.13 160 / 0.20)",
    areaTo: "oklch(54% 0.13 160 / 0.01)",
  },
  {
    name: "ochre",
    from: "oklch(70% 0.14 70)",
    to: "oklch(57% 0.14 65)",
    solid: "oklch(63% 0.14 68)",
    stroke: "oklch(49% 0.14 64)",
    areaFrom: "oklch(63% 0.14 68 / 0.20)",
    areaTo: "oklch(63% 0.14 68 / 0.01)",
  },
];

export const ALERT_COLOR = {
  solid: "oklch(54% 0.19 27)",
  stroke: "oklch(45% 0.19 27)",
  wash: "oklch(95% 0.04 27)",
};

export const WIN_COLOR = {
  solid: "oklch(48% 0.14 156)",
  wash: "oklch(94% 0.035 156)",
};

// Deterministic short hash for SVG <defs> IDs (safe across SSR + multiple charts).
export function uid(prefix, seed) {
  let hash = 2166136261;
  const s = String(seed ?? "");
  for (let i = 0; i < s.length; i++) {
    hash ^= s.charCodeAt(i);
    hash = Math.imul(hash, 16777619);
  }
  return `${prefix}-${(hash >>> 0).toString(36)}`;
}

// Compute crisp, human-rounded axis ticks from 0 to >= maxVal.
export function niceTicks(maxVal, targetCount = 4) {
  if (!Number.isFinite(maxVal) || maxVal <= 0) {
    return { max: 1, ticks: [0, 1] };
  }
  const roughStep = maxVal / targetCount;
  const mag = Math.pow(10, Math.floor(Math.log10(roughStep)));
  const norm = roughStep / mag;
  let step;
  if (norm <= 1) step = 1 * mag;
  else if (norm <= 2) step = 2 * mag;
  else if (norm <= 2.5) step = 2.5 * mag;
  else if (norm <= 5) step = 5 * mag;
  else step = 10 * mag;

  const niceMax = Math.ceil(maxVal / step) * step;
  const ticks = [];
  for (let v = 0; v <= niceMax + step * 1e-6; v += step) {
    ticks.push(Number(v.toPrecision(10)));
  }
  return { max: niceMax, ticks };
}

export function fmtNum(n, { compact = false } = {}) {
  if (typeof n !== "number" || !Number.isFinite(n)) return String(n ?? "");
  if (compact) {
    if (Math.abs(n) >= 1_000_000) return `${(n / 1_000_000).toFixed(1).replace(/\.0$/, "")}M`;
    if (Math.abs(n) >= 10_000) return `${(n / 1_000).toFixed(1).replace(/\.0$/, "")}k`;
    if (Math.abs(n) >= 1_000) return n.toLocaleString("en-US", { maximumFractionDigits: 1 });
  }
  if (Math.abs(n) >= 1000) {
    return n.toLocaleString("en-US", {
      maximumFractionDigits: Number.isInteger(n) ? 0 : 1,
    });
  }
  if (Number.isInteger(n)) return String(n);
  if (Math.abs(n) < 1) return n.toFixed(3).replace(/0+$/, "").replace(/\.$/, "");
  if (Math.abs(n) < 10) return n.toFixed(2).replace(/\.?0+$/, "");
  return n.toFixed(1).replace(/\.0$/, "");
}

export function fmtVal(n, unit = "", opts = {}) {
  const s = fmtNum(n, opts);
  return unit ? `${s} ${unit}` : s;
}

export function computeDelta(primary, reference, higherIsBetter) {
  if (!Number.isFinite(primary) || !Number.isFinite(reference) || reference === 0 || primary === 0) {
    return { text: "", better: false, ratio: 1 };
  }
  const better = higherIsBetter ? primary >= reference : primary <= reference;
  const ratio = higherIsBetter
    ? better
      ? primary / reference
      : reference / primary
    : better
      ? reference / primary
      : primary / reference;
  const pct = ((primary - reference) / reference) * 100;

  if (Math.abs(pct) < 2.5) {
    return { text: `${pct >= 0 ? "+" : ""}${pct.toFixed(1)}%`, better: false, neutral: true, ratio };
  }
  if (ratio >= 1.5) {
    const rText = ratio >= 10 ? `${ratio.toFixed(ratio >= 100 ? 0 : 1)}x` : `${ratio.toFixed(2).replace(/0$/, "")}x`;
    return {
      text: better ? rText : `${rText} slower`,
      better,
      ratio,
    };
  }
  return {
    text: `${pct > 0 ? "+" : ""}${pct.toFixed(1)}%`,
    better,
    ratio,
  };
}

// Rounded outer-top bar path (flat flush against the baseline y + h).
export function roundedTopRect(x, y, w, h, r = 5) {
  if (h <= 0 || w <= 0) return "";
  const rad = Math.min(r, w / 2, h);
  const x2 = x + w;
  const y2 = y + h;
  return `M${x},${y2} L${x},${y + rad} Q${x},${y} ${x + rad},${y} L${x2 - rad},${y} Q${x2},${y} ${x2},${y + rad} L${x2},${y2} Z`;
}

// Rounded outer-right bar path (flat flush against the left axis x).
export function roundedRightRect(x, y, w, h, r = 4) {
  if (w <= 0 || h <= 0) return "";
  const rad = Math.min(r, h / 2, w);
  const x2 = x + w;
  const y2 = y + h;
  return `M${x},${y} L${x2 - rad},${y} Q${x2},${y} ${x2},${y + rad} L${x2},${y2 - rad} Q${x2},${y2} ${x2 - rad},${y2} L${x},${y2} Z`;
}

// Fritsch-Carlson monotone cubic spline SVG path (smooth without false overshoot).
export function monotonePath(pts) {
  if (pts.length === 0) return "";
  if (pts.length === 1) return `M${pts[0].x},${pts[0].y}`;
  if (pts.length === 2) return `M${pts[0].x},${pts[0].y} L${pts[1].x},${pts[1].y}`;

  const n = pts.length;
  const dx = [];
  const dy = [];
  const slopes = [];
  for (let i = 0; i < n - 1; i++) {
    dx.push(pts[i + 1].x - pts[i].x);
    dy.push(pts[i + 1].y - pts[i].y);
    slopes.push(dx[i] === 0 ? 0 : dy[i] / dx[i]);
  }

  const m = new Array(n).fill(0);
  m[0] = slopes[0];
  m[n - 1] = slopes[n - 2];
  for (let i = 1; i < n - 1; i++) {
    if (slopes[i - 1] * slopes[i] <= 0) {
      m[i] = 0;
    } else {
      m[i] = (slopes[i - 1] + slopes[i]) / 2;
    }
  }
  for (let i = 0; i < n - 1; i++) {
    if (slopes[i] === 0) {
      m[i] = 0;
      m[i + 1] = 0;
    } else {
      const a = m[i] / slopes[i];
      const b = m[i + 1] / slopes[i];
      const s = a * a + b * b;
      if (s > 9) {
        const t = 3 / Math.sqrt(s);
        m[i] = t * a * slopes[i];
        m[i + 1] = t * b * slopes[i];
      }
    }
  }

  let d = `M${pts[0].x.toFixed(2)},${pts[0].y.toFixed(2)}`;
  for (let i = 0; i < n - 1; i++) {
    const p0 = pts[i];
    const p1 = pts[i + 1];
    const hStep = dx[i] / 3;
    const c1x = p0.x + hStep;
    const c1y = p0.y + m[i] * hStep;
    const c2x = p1.x - hStep;
    const c2y = p1.y - m[i + 1] * hStep;
    d += ` C${c1x.toFixed(2)},${c1y.toFixed(2)} ${c2x.toFixed(2)},${c2y.toFixed(2)} ${p1.x.toFixed(2)},${p1.y.toFixed(2)}`;
  }
  return d;
}

export function ChartShell({
  title,
  subtitle,
  legend = [],
  footer,
  chartType,
  fadedOpacity = 0.28,
  children,
}) {
  return h(
    "figure",
    {
      className: `fig bc bc--${chartType}`,
      "data-bklit-chart": chartType,
      style: { "--bc-faded": String(fadedOpacity) },
    },
    (title || legend.length > 0) &&
      h(
        "figcaption",
        { className: "bc-head" },
        h(
          "div",
          { className: "bc-head-copy" },
          title && h("span", { className: "bc-title" }, title),
          subtitle && h("span", { className: "bc-subtitle" }, subtitle)
        ),
        legend.length > 0 &&
          h(
            "div",
            { className: "bc-legend", role: "group", "aria-label": "Chart series" },
            legend.map((item, idx) =>
              h(
                "button",
                {
                  key: idx,
                  type: "button",
                  className: "bc-legend-btn",
                  "data-series-toggle": String(idx),
                  "aria-pressed": "false",
                },
                h("span", {
                  className: "bc-swatch",
                  style: { background: item.color },
                }),
                h("span", null, item.label)
              )
            )
          )
      ),
    h(
      "div",
      { className: "bc-stage" },
      children,
      h("div", {
        className: "bc-tooltip",
        role: "status",
        "aria-live": "polite",
        hidden: true,
      })
    ),
    footer && h("div", { className: "bc-footer" }, footer)
  );
}
