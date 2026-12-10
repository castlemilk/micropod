// Interactive Bklit-style chart runtime for Micropod static blog posts.
// Handles sibling hover dimming (fadedOpacity), floating graphite tooltips,
// progression crosshairs, interactive series legend toggles, and scroll reveal.
(function () {
  var charts = document.querySelectorAll("[data-bklit-chart]");
  if (!charts.length) return;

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
})();
