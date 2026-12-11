// Interactive Bklit-style chart runtime for Micropod static blog posts.
// Handles sibling hover dimming (fadedOpacity), floating graphite tooltips,
// progression crosshairs, interactive series legend toggles, and scroll reveal.
(function () {
  var charts = document.querySelectorAll("[data-bklit-chart]");
  var flameChartsAll = document.querySelectorAll("[data-bklit-flamechart]");
  if (!charts.length && !flameChartsAll.length) return;

  function esc(s) {
    return String(s)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function renderTooltipHtml(data) {
    var badge = data.badge
      ? '<span class="bc-tip-badge bc-tip-badge--' +
        esc(data.badgeTone || "win") +
        '">' +
        esc(data.badge) +
        "</span>"
      : "";
    var sub = data.sub
      ? '<div class="bc-tip-sub">' + esc(data.sub) + "</div>"
      : "";
    var rows = (data.rows || [])
      .map(function (r) {
        if (r.meta) {
          return (
            '<div class="bc-tip-meta"><span>' +
            esc(r.label) +
            "</span><span>" +
            esc(r.value) +
            "</span></div>"
          );
        }
        return (
          '<div class="bc-tip-row' +
          (r.win ? " bc-tip-row--win" : "") +
          '">' +
          '<span class="bc-tip-key"><i class="bc-tip-dot" style="background:' +
          esc(r.color) +
          '"></i>' +
          esc(r.label) +
          "</span>" +
          '<span class="bc-tip-val">' +
          esc(r.value) +
          "</span></div>"
        );
      })
      .join("");
    return (
      '<div class="bc-tip-head"><span class="bc-tip-title">' +
      esc(data.title || "") +
      "</span>" +
      badge +
      "</div>" +
      sub +
      '<div class="bc-tip-rows">' +
      rows +
      "</div>"
    );
  }

  function positionTooltip(stage, tip, ax, ay) {
    tip.hidden = false;
    var sw = stage.clientWidth || 1;
    var sh = stage.clientHeight || 1;
    var tw = tip.offsetWidth || 210;
    var th = tip.offsetHeight || 84;
    var px = ax * sw;
    var py = ay * sh;

    // Prefer placing tooltip cleanly beside or above the active item without clipping
    var left = px - tw / 2;
    if (left < 10) left = 10;
    if (left + tw > sw - 10) left = Math.max(10, sw - tw - 10);

    var top = py - th - 14;
    if (top < 8) {
      top = Math.min(sh - th - 8, py + 22);
    }
    if (top < 8) top = 8;

    tip.style.transform =
      "translate3d(" + Math.round(left) + "px," + Math.round(top) + "px,0)";
  }

  charts.forEach(function (chart) {
    var stage = chart.querySelector(".bc-stage");
    var tip = chart.querySelector(".bc-tooltip");
    var groups = Array.prototype.slice.call(chart.querySelectorAll(".bc-group"));
    var crosshair = chart.querySelector(".bc-crosshair");
    var legendBtns = Array.prototype.slice.call(
      chart.querySelectorAll("[data-series-toggle]")
    );
    var activeIdx = -1;
    var pinnedSeries = -1;

    function clearActive() {
      activeIdx = -1;
      chart.removeAttribute("data-has-active");
      groups.forEach(function (g) {
        g.removeAttribute("data-active");
      });
      if (crosshair) crosshair.setAttribute("hidden", "");
      if (tip) tip.hidden = true;
    }

    function setActive(idx) {
      if (idx === activeIdx) return;
      activeIdx = idx;
      chart.setAttribute("data-has-active", "true");
      groups.forEach(function (g, i) {
        if (i === idx) g.setAttribute("data-active", "true");
        else g.removeAttribute("data-active");
      });
      var g = groups[idx];
      if (!g) return;

      if (crosshair && g.hasAttribute("data-point-x")) {
        var x = g.getAttribute("data-point-x");
        crosshair.setAttribute("x1", x);
        crosshair.setAttribute("x2", x);
        crosshair.removeAttribute("hidden");
      }

      if (tip && stage && g.hasAttribute("data-tooltip")) {
        try {
          var payload = JSON.parse(g.getAttribute("data-tooltip"));
          tip.innerHTML = renderTooltipHtml(payload);
          var ax = parseFloat(g.getAttribute("data-anchor-x") || "0.5");
          var ay = parseFloat(g.getAttribute("data-anchor-y") || "0.2");
          positionTooltip(stage, tip, ax, ay);
        } catch (e) {
          tip.hidden = true;
        }
      }
    }

    groups.forEach(function (g, idx) {
      g.addEventListener("pointerenter", function () {
        setActive(idx);
      });
      g.addEventListener("focus", function () {
        setActive(idx);
      });
      g.addEventListener("click", function () {
        if (activeIdx === idx) clearActive();
        else setActive(idx);
      });
    });

    if (stage) {
      stage.addEventListener("pointerleave", clearActive);
    }
    chart.addEventListener("focusout", function (e) {
      if (!chart.contains(e.relatedTarget)) clearActive();
    });

    // Interactive legend isolation
    legendBtns.forEach(function (btn) {
      btn.addEventListener("click", function () {
        var idx = parseInt(btn.getAttribute("data-series-toggle"), 10);
        pinnedSeries = pinnedSeries === idx ? -1 : idx;
        legendBtns.forEach(function (b) {
          var bi = parseInt(b.getAttribute("data-series-toggle"), 10);
          var active = pinnedSeries === bi;
          b.setAttribute("aria-pressed", active ? "true" : "false");
          b.classList.toggle("bc-legend-btn--dim", pinnedSeries !== -1 && !active);
        });
        if (pinnedSeries === -1) {
          chart.removeAttribute("data-pin-series");
        } else {
          chart.setAttribute("data-pin-series", String(pinnedSeries));
        }
        chart.querySelectorAll("[data-series]").forEach(function (el) {
          var si = parseInt(el.getAttribute("data-series"), 10);
          el.classList.toggle(
            "bc-series-dim",
            pinnedSeries !== -1 && si !== pinnedSeries
          );
        });
      });
    });
  });

  // One-shot calm entrance reveal when scrolled into view
  var reduced =
    window.matchMedia &&
    window.matchMedia("(prefers-reduced-motion: reduce)").matches;
  if (reduced || !("IntersectionObserver" in window)) {
    charts.forEach(function (c) {
      c.classList.add("bc--entered");
    });
  } else {
    var io = new IntersectionObserver(
      function (entries) {
        entries.forEach(function (entry) {
          if (entry.isIntersecting) {
            entry.target.classList.add("bc--entered");
            io.unobserve(entry.target);
          }
        });
      },
      { threshold: 0.14 }
    );
    charts.forEach(function (c) {
      c.classList.add("bc--will-enter");
      io.observe(c);
    });
  }

  /* ---------------------------------------------------------------- */
  /* Interactive Icicle FlameChart runtime ([data-bklit-flamechart])  */
  /* ---------------------------------------------------------------- */
  var flameCharts = document.querySelectorAll("[data-bklit-flamechart]");
  if (!flameCharts.length) return;

  var FC_CATS = {
    net: { label: "VirtioNet", fill: "oklch(55% 0.16 256)", stroke: "oklch(44% 0.17 260)" },
    fs: { label: "VirtioFs", fill: "oklch(54% 0.13 160)", stroke: "oklch(43% 0.13 162)" },
    hvf: { label: "HVF / vCPU", fill: "oklch(52% 0.12 282)", stroke: "oklch(42% 0.13 284)" },
    cache: { label: "Caches", fill: "oklch(62% 0.14 68)", stroke: "oklch(48% 0.14 64)" },
    runtime: { label: "Lock / Mem / GC", fill: "oklch(57% 0.16 25)", stroke: "oklch(45% 0.16 25)" },
    kernel: { label: "Kernel / Syscall", fill: "oklch(56% 0.08 232)", stroke: "oklch(44% 0.08 234)" },
    other: { label: "Other", fill: "oklch(64% 0.018 254)", stroke: "oklch(50% 0.020 255)" },
  };
  var SVG_NS = "http://www.w3.org/2000/svg";

  function shortLbl(name, w) {
    var maxChars = Math.floor((w - 10) / 6.3);
    if (maxChars < 4) return "";
    if (name.length <= maxChars) return name;
    return name.slice(0, maxChars - 1) + "\u2026";
  }

  function maxDepthOf(node, d) {
    var kids = node && node.k;
    if (!kids || !kids.length) return d;
    var best = d;
    for (var i = 0; i < kids.length; i++) {
      var cd = maxDepthOf(kids[i], d + 1);
      if (cd > best) best = cd;
    }
    return best;
  }

  flameCharts.forEach(function (fig) {
    var dataEl = fig.querySelector(".fc-data");
    var svg = fig.querySelector("[data-fc-svg]");
    var stage = fig.querySelector(".fc-stage");
    var tip = fig.querySelector(".fc-tooltip");
    var searchInput = fig.querySelector("[data-fc-search]");
    var matchPill = fig.querySelector("[data-fc-match]");
    var resetBtn = fig.querySelector("[data-fc-reset]");
    var scaleBtn = fig.querySelector("[data-fc-scale]");
    var readout = fig.querySelector("[data-fc-readout]");
    var tabs = Array.prototype.slice.call(fig.querySelectorAll("[data-fc-tab]"));
    if (!dataEl || !svg) return;

    var cfg;
    try {
      cfg = JSON.parse(dataEl.textContent || "{}");
    } catch (e) {
      return;
    }
    var profiles = cfg.profiles || [];
    if (!profiles.length) return;

    var state = {
      profileIdx: cfg.activeIdx || 0,
      zoomNode: null,
      query: "",
      proportional: false,
    };
    var baselineTotal = profiles[0].tree.v || 1;

    function layout(rootNode, denom, W, rowH, gap) {
      var out = [];
      function walk(n, x, depth) {
        var w = denom > 0 ? (n.v / denom) * W : 0;
        if (w < 1.2) return;
        out.push({ node: n, x: x, y: depth * (rowH + gap), w: w, depth: depth });
        if (n.k && n.k.length) {
          var cx = x;
          for (var i = 0; i < n.k.length; i++) {
            var ch = n.k[i];
            var cw = denom > 0 ? (ch.v / denom) * W : 0;
            walk(ch, cx, depth + 1);
            cx += cw;
          }
        }
      }
      walk(rootNode, 0, 0);
      return out;
    }

    function sumMatched(node, q) {
      if (node.n.toLowerCase().indexOf(q) !== -1) return node.v;
      var s = 0;
      if (node.k) {
        for (var i = 0; i < node.k.length; i++) s += sumMatched(node.k[i], q);
      }
      return s;
    }

    function render() {
      var prof = profiles[state.profileIdx];
      var root = state.zoomNode || prof.tree;
      var profileTotal = prof.tree.v || 1;
      var denom = state.zoomNode
        ? root.v
        : state.proportional
          ? Math.max(baselineTotal, profileTotal)
          : profileTotal;
      var W = cfg.width || 740;
      var rowH = cfg.rowH || 22;
      var gap = cfg.gap || 2;
      var d = maxDepthOf(root, 0);
      var svgH = Math.max(cfg.svgH || 140, (d + 1) * (rowH + gap) + 6);
      svg.setAttribute("viewBox", "0 0 " + W + " " + svgH);

      var items = layout(root, denom, W, rowH, gap);
      var q = state.query.trim().toLowerCase();

      while (svg.firstChild) svg.removeChild(svg.firstChild);

      // Background baseline rail when proportional mode shrinks width
      if (state.proportional && !state.zoomNode && profileTotal < denom) {
        var rail = document.createElementNS(SVG_NS, "rect");
        rail.setAttribute("x", "0");
        rail.setAttribute("y", "0");
        rail.setAttribute("width", String(W));
        rail.setAttribute("height", String(rowH));
        rail.setAttribute("rx", "3");
        rail.setAttribute("fill", "var(--color-paper-2)");
        rail.setAttribute("stroke", "var(--color-rule)");
        rail.setAttribute("stroke-dasharray", "3 3");
        svg.appendChild(rail);
      }

      items.forEach(function (it) {
        var n = it.node;
        var cat = FC_CATS[n.c] || FC_CATS.other;
        var matched = q ? n.n.toLowerCase().indexOf(q) !== -1 : false;

        var g = document.createElementNS(SVG_NS, "g");
        g.setAttribute(
          "class",
          "fc-frame" + (q ? (matched ? " is-match" : " is-dim") : "")
        );

        var rect = document.createElementNS(SVG_NS, "rect");
        rect.setAttribute("x", it.x.toFixed(1));
        rect.setAttribute("y", String(it.y));
        rect.setAttribute("width", Math.max(1, it.w - 1).toFixed(1));
        rect.setAttribute("height", String(rowH));
        rect.setAttribute("rx", "3");
        rect.setAttribute("fill", cat.fill);
        rect.setAttribute("stroke", cat.stroke);
        rect.setAttribute("stroke-width", "0.75");
        g.appendChild(rect);

        var lbl = shortLbl(n.n, it.w);
        if (lbl) {
          var txt = document.createElementNS(SVG_NS, "text");
          txt.setAttribute("x", (it.x + 5).toFixed(1));
          txt.setAttribute("y", String(it.y + rowH / 2 + 3.5));
          txt.setAttribute("class", "fc-lbl");
          txt.textContent = lbl;
          g.appendChild(txt);
        }

        g.addEventListener("pointerenter", function () {
          if (!tip || !stage) return;
          var pctTotal = ((n.v / profileTotal) * 100).toFixed(1);
          var selfPct = ((n.s / profileTotal) * 100).toFixed(1);
          var rows = [
            { color: cat.fill, label: "Inclusive", value: n.v.toLocaleString("en-US") + " " + prof.unit + " (" + pctTotal + "%)", win: true },
            { color: "oklch(75% 0.015 254)", label: "Self (exclusive)", value: (n.s || 0).toLocaleString("en-US") + " " + prof.unit + " (" + selfPct + "%)" },
          ];
          if (state.zoomNode) {
            rows.push({ meta: true, label: "Share of zoom", value: ((n.v / Math.max(root.v, 1)) * 100).toFixed(1) + "%" });
          }
          rows.push({ meta: true, label: "Category", value: cat.label + " \u00b7 click to zoom" });
          tip.innerHTML = renderTooltipHtml({
            title: n.n,
            badge: pctTotal + "%",
            badgeTone: n.c === "runtime" ? "warn" : "win",
            rows: rows,
          });
          var ax = (it.x + it.w / 2) / W;
          var ay = (it.y + rowH / 2) / svgH;
          positionTooltip(stage, tip, ax, ay);
        });

        g.addEventListener("click", function () {
          state.zoomNode = n === prof.tree ? null : n;
          if (tip) tip.hidden = true;
          render();
        });

        svg.appendChild(g);
      });

      if (resetBtn) resetBtn.hidden = !state.zoomNode;
      if (readout) {
        var extra = prof.metric ? " \u00b7 " + prof.metric : "";
        var zTxt = state.zoomNode
          ? "Zoom: " + ((root.v / profileTotal) * 100).toFixed(1) + "% of "
          : "";
        readout.textContent =
          zTxt + profileTotal.toLocaleString("en-US") + " " + prof.unit + extra;
      }
      if (matchPill) {
        if (q) {
          var mv = sumMatched(root, q);
          matchPill.textContent = "Matched: " + ((mv / profileTotal) * 100).toFixed(1) + "%";
          matchPill.hidden = false;
        } else {
          matchPill.hidden = true;
        }
      }
      tabs.forEach(function (t, i) {
        var on = i === state.profileIdx;
        t.classList.toggle("is-active", on);
        t.setAttribute("aria-selected", on ? "true" : "false");
      });
      if (scaleBtn) {
        scaleBtn.setAttribute("aria-pressed", state.proportional ? "true" : "false");
        scaleBtn.textContent = state.proportional
          ? "Scale: Proportional CPU"
          : "Scale: Fill 100%";
      }
    }

    if (stage) {
      stage.addEventListener("pointerleave", function () {
        if (tip) tip.hidden = true;
      });
    }
    tabs.forEach(function (t) {
      t.addEventListener("click", function () {
        state.profileIdx = parseInt(t.getAttribute("data-fc-tab"), 10) || 0;
        state.zoomNode = null;
        render();
      });
    });
    if (resetBtn) {
      resetBtn.addEventListener("click", function () {
        state.zoomNode = null;
        render();
      });
    }
    if (scaleBtn) {
      scaleBtn.addEventListener("click", function () {
        state.proportional = !state.proportional;
        state.zoomNode = null;
        render();
      });
    }
    if (searchInput) {
      searchInput.addEventListener("input", function () {
        state.query = searchInput.value || "";
        render();
      });
    }
    render();
  });
})();
