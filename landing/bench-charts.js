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

  function renderOverheadStrip(container, items) {
    if (!container) return;
    container.innerHTML = "";
    var grid = document.createElement("div");
    grid.className = "overhead-strip";

    items.forEach(function (item) {
      var cell = document.createElement("div");
      cell.className = "overhead-cell";
      cell.setAttribute("tabindex", "0");

      var head = document.createElement("div");
      head.className = "overhead-head";

      var val = document.createElement("span");
      val.className = "overhead-val";
      val.textContent = item.badge + " " + item.subBadge;

      var lbl = document.createElement("span");
      lbl.className = "overhead-label";
      lbl.textContent = item.label;

      head.appendChild(val);
      head.appendChild(lbl);

      var remainFrac = Math.max(0.025, Math.min(1, item.after / item.before));
      var svg = svgEl("svg", { viewBox: "0 0 240 28", width: 240, height: 28, "aria-hidden": "true" });
      // Baseline 100% track
      svgEl("rect", { x: 0, y: 2, width: 240, height: 7, rx: 2, fill: "#c6cfdd" }, svg);
      // Optimized remaining track
      svgEl("rect", { x: 0, y: 15, width: 240, height: 9, rx: 2, fill: "#e6ecf5" }, svg);
      svgEl("rect", {
        x: 0,
        y: 15,
        width: Math.max(6, 240 * remainFrac).toFixed(1),
        height: 9,
        rx: 2,
        fill: item.color || "#1d5fe0",
      }, svg);

      var sub = document.createElement("div");
      sub.className = "overhead-sub";
      sub.textContent = item.beforeText + " → " + item.afterText;

      cell.appendChild(head);
      cell.appendChild(svg);
      cell.appendChild(sub);

      var tipHtml =
        "<strong>" + item.label + "</strong>" +
        "Baseline: " + item.beforeText + "<br/>" +
        "Micropod: <span class=\"tip-win\">" + item.afterText + "</span> (" + item.badge + " " + item.subBadge + ")" +
        (item.note ? "<br/>" + item.note : "");

      cell.addEventListener("pointerenter", function (e) { showTip(e, tipHtml); });
      cell.addEventListener("pointermove", moveTip);
      cell.addEventListener("pointerleave", hideTip);
      cell.addEventListener("focus", function () {
        var rect = cell.getBoundingClientRect();
        showTip({ clientX: rect.left + rect.width / 2, clientY: rect.top }, tipHtml);
      });
      cell.addEventListener("blur", hideTip);

      grid.appendChild(cell);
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
          "font-family": "Familjen Grotesk, sans-serif",
          "font-size": 12.5,
          "font-weight": 600,
        }, g);
        tName.textContent = row.label;

        var tSub = svgEl("text", {
          x: 0,
          y: y0 + 36,
          fill: "#3d4554",
          "font-family": "JetBrains Mono, ui-monospace, monospace",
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
            "font-family": "JetBrains Mono, ui-monospace, monospace",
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
            fill: "#3d4554",
            "font-family": "JetBrains Mono, ui-monospace, monospace",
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
          "font-family": "JetBrains Mono, ui-monospace, monospace",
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
        fill: "#3d4554",
        "font-family": "JetBrains Mono, ui-monospace, monospace",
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
        "font-family": "JetBrains Mono, ui-monospace, monospace",
        "font-size": 10.5,
        "font-weight": 600,
      }, g);
      valTxt.textContent = d.text;

      var xLbl = svgEl("text", {
        x: cx.toFixed(1),
        y: H - 24,
        "text-anchor": "middle",
        fill: "#1b1f2e",
        "font-family": "Familjen Grotesk, sans-serif",
        "font-size": 11.5,
        "font-weight": 600,
      }, g);
      xLbl.textContent = d.label;

      var xSub = svgEl("text", {
        x: cx.toFixed(1),
        y: H - 10,
        "text-anchor": "middle",
        fill: "#3d4554",
        "font-family": "JetBrains Mono, ui-monospace, monospace",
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
    renderOverheadStrip: renderOverheadStrip,
    renderMetricRings: renderOverheadStrip,
    renderCompareBars: renderCompareBars,
    renderVerticalBars: renderVerticalBars,
  };
})();
