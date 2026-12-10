/* Interactive Bklit-inspired benchmark chart primitives for Micropod landing & benchmarks pages */
(function () {
  var NS = "http://www.w3.org/2000/svg";
  var tipEl = null;

  function ensureTip() {
    if (!tipEl) {
      tipEl = document.createElement("div");
      tipEl.className = "bklit-tip";
      tipEl.setAttribute("role", "status");
      tipEl.setAttribute("aria-live", "polite");
      document.body.appendChild(tipEl);
    }
    return tipEl;
  }

  function showTip(ev, html) {
    var tip = ensureTip();
    tip.innerHTML = html;
    tip.classList.add("is-on");
    moveTip(ev);
  }

  function moveTip(ev) {
    if (!tipEl) return;
    var pad = 14;
    var w = tipEl.offsetWidth || 200;
    var h = tipEl.offsetHeight || 64;
    var x = ev.clientX + pad;
    var y = ev.clientY - h - 10;
    if (x + w + 10 > window.innerWidth) x = ev.clientX - w - pad;
    if (y < 10) y = ev.clientY + pad;
    tipEl.style.left = Math.max(8, x) + "px";
    tipEl.style.top = Math.max(8, y) + "px";
  }

  function hideTip() {
    if (tipEl) tipEl.classList.remove("is-on");
  }

  function svgEl(tag, attrs, parent) {
    var el = document.createElementNS(NS, tag);
    for (var k in attrs) {
      if (Object.prototype.hasOwnProperty.call(attrs, k)) {
        el.setAttribute(k, String(attrs[k]));
      }
    }
    if (parent) parent.appendChild(el);
    return el;
  }

  function renderMetricRings(container, items) {
    if (!container) return;
    container.innerHTML = "";
    var grid = document.createElement("div");
    grid.className = "bklit-rings";

    items.forEach(function (item) {
      var card = document.createElement("div");
      card.className = "bklit-ring-item";
      card.setAttribute("tabindex", "0");

      var svg = svgEl("svg", { viewBox: "0 0 116 116", width: 108, height: 108, "aria-hidden": "true" });
      var cx = 58, cy = 58, rOuter = 44, rInner = 33;
      var cOuter = 2 * Math.PI * rOuter;
      var cInner = 2 * Math.PI * rInner;

      // 100% baseline track
      svgEl("circle", { cx: cx, cy: cy, r: rOuter, fill: "none", stroke: "#d5dce6", "stroke-width": 6 }, svg);
      // Remaining inner track
      svgEl("circle", { cx: cx, cy: cy, r: rInner, fill: "none", stroke: "#e5eaf2", "stroke-width": 7 }, svg);

      var remainFrac = Math.max(0.03, Math.min(1, item.after / item.before));
      var arc = svgEl("circle", {
        cx: cx,
        cy: cy,
        r: rInner,
        fill: "none",
        stroke: item.color || "#1d5fe0",
        "stroke-width": 7,
        "stroke-linecap": "round",
        "stroke-dasharray": (cInner * remainFrac).toFixed(1) + " " + cInner.toFixed(1),
        transform: "rotate(-90 " + cx + " " + cy + ")",
      }, svg);
      void arc;

      // Subtle outer dashed reference accent
      svgEl("circle", {
        cx: cx,
        cy: cy,
        r: rOuter,
        fill: "none",
        stroke: "#98a4b8",
        "stroke-width": 2,
        "stroke-dasharray": "2 5",
        opacity: 0.7,
      }, svg);

      var big = svgEl("text", {
        x: cx,
        y: cy + 3,
        "text-anchor": "middle",
        fill: "#1b1f2e",
        "font-family": "Familjen Grotesk, Geist, sans-serif",
        "font-size": 17,
        "font-weight": 600,
      }, svg);
      big.textContent = item.badge;

      var unit = svgEl("text", {
        x: cx,
        y: cy + 17,
        "text-anchor": "middle",
        fill: "#546076",
        "font-family": "JetBrains Mono, Geist Mono, monospace",
        "font-size": 8.5,
      }, svg);
      unit.textContent = item.subBadge;

      var lbl = document.createElement("div");
      lbl.className = "bklit-ring-label";
      lbl.textContent = item.label;

      var sub = document.createElement("div");
      sub.className = "bklit-ring-sub";
      sub.textContent = item.beforeText + " → " + item.afterText;

      card.appendChild(svg);
      card.appendChild(lbl);
      card.appendChild(sub);

      var tipHtml =
        "<strong>" + item.label + "</strong>" +
        "Baseline: " + item.beforeText + "<br/>" +
        "Micropod: <span class=\"tip-win\">" + item.afterText + "</span> (" + item.badge + " " + item.subBadge + ")" +
        (item.note ? "<br/>" + item.note : "");

      card.addEventListener("pointerenter", function (e) { showTip(e, tipHtml); });
      card.addEventListener("pointermove", moveTip);
      card.addEventListener("pointerleave", hideTip);
      card.addEventListener("focus", function () {
        var rect = card.getBoundingClientRect();
        showTip({ clientX: rect.left + rect.width / 2, clientY: rect.top }, tipHtml);
      });
      card.addEventListener("blur", hideTip);

      grid.appendChild(card);
    });

    container.appendChild(grid);
  }

  function renderCompareBars(container, config) {
    if (!container) return;
    container.innerHTML = "";

    var visible = { a: true, b: true };
    var seriesA = config.seriesA || { label: "Micropod HVF", color: "#1d5fe0" };
    var seriesB = config.seriesB || { label: "Baseline", color: "#98a4b8" };

    // Optional clickable legend
    var legendEl = config.legendEl;
    if (legendEl) {
      legendEl.innerHTML = "";
      [
        { key: "a", s: seriesA },
        { key: "b", s: seriesB },
      ].forEach(function (entry) {
        var btn = document.createElement("button");
        btn.type = "button";
        btn.className = "bklit-leg-btn";
        btn.innerHTML = '<span class="bklit-swatch" style="background:' + entry.s.color + '"></span>' + entry.s.label;
        btn.addEventListener("click", function () {
          if (visible[entry.key] && !visible[entry.key === "a" ? "b" : "a"]) return;
          visible[entry.key] = !visible[entry.key];
          btn.classList.toggle("is-off", !visible[entry.key]);
          draw();
        });
        legendEl.appendChild(btn);
      });
    }

    function draw() {
      container.innerHTML = "";
      var rows = config.rows;
      var W = 620;
      var labelW = 192;
      var rightPad = 92;
      var plotX = labelW;
      var plotW = W - labelW - rightPad;
      var rowH = 52;
      var topPad = 14;
      var H = topPad + rows.length * rowH + 10;

      var svg = svgEl("svg", {
        viewBox: "0 0 " + W + " " + H,
        role: "img",
        "aria-label": config.ariaLabel || "Benchmark comparison chart",
      });

      // Subtle dashed vertical gridlines
      [0, 0.25, 0.5, 0.75, 1].forEach(function (frac) {
        var gx = plotX + frac * plotW;
        svgEl("line", {
          x1: gx.toFixed(1),
          y1: topPad - 4,
          x2: gx.toFixed(1),
          y2: H - 10,
          stroke: "#d5dce6",
          "stroke-width": 1,
          "stroke-dasharray": frac === 0 ? "" : "3 3",
        }, svg);
      });

      var rowGroups = [];

      rows.forEach(function (row, idx) {
        var y0 = topPad + idx * rowH;
        var g = svgEl("g", { class: "bklit-row-hit" }, svg);
        rowGroups.push(g);

        // Invisible hover hit area across row
        svgEl("rect", { x: 0, y: y0, width: W, height: rowH, fill: "transparent" }, g);

        // Hairline divider
        if (idx > 0) {
          svgEl("line", { x1: 0, y1: y0, x2: W, y2: y0, stroke: "#e8edf4", "stroke-width": 1 }, g);
        }

        // Row label + sub
        var tName = svgEl("text", {
          x: 0,
          y: y0 + 21,
          fill: "#1b1f2e",
          "font-family": "Familjen Grotesk, Geist, sans-serif",
          "font-size": 12.5,
          "font-weight": 600,
        }, g);
        tName.textContent = row.label;

        var tSub = svgEl("text", {
          x: 0,
          y: y0 + 36,
          fill: "#546076",
          "font-family": "JetBrains Mono, Geist Mono, monospace",
          "font-size": 9.5,
        }, g);
        tSub.textContent = row.sub;

        var maxVal = Math.max(row.a, row.b, 0.0001);
        var wA = Math.max(6, (row.a / maxVal) * (plotW - 58));
        var wB = Math.max(6, (row.b / maxVal) * (plotW - 58));

        // Track backgrounds
        if (visible.a) {
          svgEl("rect", { x: plotX, y: y0 + 11, width: plotW - 58, height: 11, rx: 3, fill: "#edf1f7" }, g);
          svgEl("rect", { x: plotX, y: y0 + 11, width: wA.toFixed(1), height: 11, rx: 3, fill: row.colorA || seriesA.color }, g);
          var vA = svgEl("text", {
            x: (plotX + wA + 6).toFixed(1),
            y: y0 + 20,
            fill: "#1b1f2e",
            "font-family": "JetBrains Mono, Geist Mono, monospace",
            "font-size": 10,
            "font-weight": 500,
          }, g);
          vA.textContent = row.aText;
        }

        if (visible.b) {
          svgEl("rect", { x: plotX, y: y0 + 27, width: plotW - 58, height: 11, rx: 3, fill: "#edf1f7" }, g);
          svgEl("rect", { x: plotX, y: y0 + 27, width: wB.toFixed(1), height: 11, rx: 3, fill: row.colorB || seriesB.color }, g);
          var vB = svgEl("text", {
            x: (plotX + wB + 6).toFixed(1),
            y: y0 + 36,
            fill: "#546076",
            "font-family": "JetBrains Mono, Geist Mono, monospace",
            "font-size": 10,
          }, g);
          vB.textContent = row.bText;
        }

        // Right-aligned delta badge
        var pillW = 74;
        var pillX = W - pillW;
        var isWarn = Boolean(row.warn);
        svgEl("rect", {
          x: pillX,
          y: y0 + 15,
          width: pillW,
          height: 22,
          rx: 11,
          fill: isWarn ? "rgba(156,92,0,0.10)" : "rgba(29,95,224,0.09)",
          stroke: isWarn ? "rgba(156,92,0,0.35)" : "rgba(29,95,224,0.28)",
          "stroke-width": 1,
        }, g);

        var tDelta = svgEl("text", {
          x: pillX + pillW / 2,
          y: y0 + 29.5,
          "text-anchor": "middle",
          fill: isWarn ? "#9c5c00" : "#1546b5",
          "font-family": "JetBrains Mono, Geist Mono, monospace",
          "font-size": 10.5,
          "font-weight": 600,
        }, g);
        tDelta.textContent = row.delta;

        var tipHtml =
          "<strong>" + row.label + "</strong>" +
          (row.aLabel || seriesA.label) + ": <span class=\"tip-win\">" + row.aText + "</span><br/>" +
          (row.bLabel || seriesB.label) + ": " + row.bText + "<br/>" +
          "Delta: <span class=\"tip-win\">" + row.delta + "</span>" +
          (row.detail ? "<br/>" + row.detail : "");

        g.addEventListener("pointerenter", function (e) {
          rowGroups.forEach(function (og) { og.style.opacity = og === g ? "1" : "0.35"; });
          showTip(e, tipHtml);
        });
        g.addEventListener("pointermove", moveTip);
        g.addEventListener("pointerleave", function () {
          rowGroups.forEach(function (og) { og.style.opacity = "1"; });
          hideTip();
        });
      });

      container.appendChild(svg);
    }

    draw();
  }

  function renderVerticalBars(container, config) {
    if (!container) return;
    container.innerHTML = "";
    var items = config.items;
    var W = 560, H = 224;
    var padL = 44, padR = 20, padT = 26, padB = 46;
    var plotW = W - padL - padR;
    var plotH = H - padT - padB;
    var maxV = config.maxVal || Math.max.apply(null, items.map(function (d) { return d.val; })) * 1.15;

    var svg = svgEl("svg", {
      viewBox: "0 0 " + W + " " + H,
      role: "img",
      "aria-label": config.ariaLabel || "Vertical bar chart",
    });

    // Horizontal gridlines
    var ticks = config.ticks || [0, maxV * 0.5, maxV];
    ticks.forEach(function (tv) {
      var gy = padT + plotH - (tv / maxV) * plotH;
      svgEl("line", {
        x1: padL,
        y1: gy.toFixed(1),
        x2: W - padR,
        y2: gy.toFixed(1),
        stroke: tv === 0 ? "#c4cbd8" : "#e5eaf2",
        "stroke-width": 1,
        "stroke-dasharray": tv === 0 ? "" : "3 3",
      }, svg);
      var lbl = svgEl("text", {
        x: padL - 8,
        y: (gy + 3.5).toFixed(1),
        "text-anchor": "end",
        fill: "#546076",
        "font-family": "JetBrains Mono, Geist Mono, monospace",
        "font-size": 9.5,
      }, svg);
      lbl.textContent = Math.round(tv) + (config.unit || "");
    });

    var slotW = plotW / items.length;
    var barW = Math.min(64, slotW * 0.54);
    var groups = [];

    items.forEach(function (d, idx) {
      var g = svgEl("g", { class: "bklit-row-hit" }, svg);
      groups.push(g);
      var cx = padL + slotW * (idx + 0.5);
      var bh = Math.max(4, (d.val / maxV) * plotH);
      var by = padT + plotH - bh;
      var color = d.tone === "win" ? "#1d5fe0" : d.tone === "warn" ? "#c2571a" : "#98a4b8";

      svgEl("rect", { x: (cx - barW / 2).toFixed(1), y: by.toFixed(1), width: barW.toFixed(1), height: bh.toFixed(1), rx: 4, fill: color }, g);

      var valTxt = svgEl("text", {
        x: cx.toFixed(1),
        y: (by - 7).toFixed(1),
        "text-anchor": "middle",
        fill: d.tone === "warn" ? "#9c3e0a" : d.tone === "win" ? "#1546b5" : "#1b1f2e",
        "font-family": "JetBrains Mono, Geist Mono, monospace",
        "font-size": 10.5,
        "font-weight": 600,
      }, g);
      valTxt.textContent = d.text;

      var xLbl = svgEl("text", {
        x: cx.toFixed(1),
        y: H - 24,
        "text-anchor": "middle",
        fill: "#1b1f2e",
        "font-family": "Familjen Grotesk, Geist, sans-serif",
        "font-size": 11.5,
        "font-weight": 600,
      }, g);
      xLbl.textContent = d.label;

      var xSub = svgEl("text", {
        x: cx.toFixed(1),
        y: H - 10,
        "text-anchor": "middle",
        fill: "#546076",
        "font-family": "JetBrains Mono, Geist Mono, monospace",
        "font-size": 9,
      }, g);
      xSub.textContent = d.sub || "";

      var tipHtml =
        "<strong>" + d.label + "</strong>" +
        "Measured: <span class=\"tip-win\">" + d.text + "</span>" +
        (d.note ? "<br/>" + d.note : "");

      g.addEventListener("pointerenter", function (e) {
        groups.forEach(function (og) { og.style.opacity = og === g ? "1" : "0.35"; });
        showTip(e, tipHtml);
      });
      g.addEventListener("pointermove", moveTip);
      g.addEventListener("pointerleave", function () {
        groups.forEach(function (og) { og.style.opacity = "1"; });
        hideTip();
      });
    });

    container.appendChild(svg);
  }

  window.MicropodCharts = {
    renderMetricRings: renderMetricRings,
    renderCompareBars: renderCompareBars,
    renderVerticalBars: renderVerticalBars,
  };
})();
