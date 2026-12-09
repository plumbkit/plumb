/* plumb landing page: behaviour only index.html needs.
 * Shared behaviour (theme, menu, copy buttons, reveal) is in site.js. */
(function () {
  "use strict";

  var reducedMotion = matchMedia("(prefers-reduced-motion: reduce)").matches;

  /* Hero figures count up once when they scroll into view. The real numbers are
     in the HTML, so without script (or with reduced motion) nothing changes. */
  var counters = document.querySelectorAll("[data-count]");
  if (counters.length && !reducedMotion && "IntersectionObserver" in window) {
    var countIo = new IntersectionObserver(function (entries) {
      entries.forEach(function (entry) {
        if (!entry.isIntersecting) return;
        countIo.unobserve(entry.target);
        var el = entry.target;
        var end = Number(el.dataset.count);
        var start = performance.now();
        var duration = 1000;
        (function step(now) {
          var k = Math.min(1, (now - start) / duration);
          el.textContent = String(Math.round(end * (1 - Math.pow(1 - k, 3))));
          if (k < 1) requestAnimationFrame(step);
        })(start);
      });
    }, { threshold: 0.5 });
    counters.forEach(function (el) {
      el.textContent = "0";
      countIo.observe(el);
    });
  }

  /* Dashboard recording. The player script (about 200 KB) loads only when the
     section is near the viewport; until then the card holds a text poster. */
  var mount = document.getElementById("tuiPlayer");
  if (mount) {
    var started = false;
    var start = function () {
      if (started) return;
      started = true;
      var script = document.createElement("script");
      script.src = "asciinema/asciinema-player.min.js";
      script.onload = function () {
        var make = function () {
          mount.textContent = "";
          window.AsciinemaPlayer.create("plumb_tui.cast", mount, {
            autoPlay: !reducedMotion,
            loop: true,
            // Without autoplay the visitor needs a way to start it.
            controls: reducedMotion,
            fit: "width",
            terminalLineHeight: 1.0,
            terminalFontFamily: "'SarasaTermNerd','JetBrains Mono',ui-monospace,monospace",
            poster: "npt:0:04"
          });
        };
        /* Measure the terminal grid with the real font, not a fallback;
           otherwise rows clip. */
        if (document.fonts && document.fonts.load) {
          document.fonts.load("16px 'SarasaTermNerd'").then(make, make);
        } else {
          make();
        }
      };
      document.head.appendChild(script);
    };
    if ("IntersectionObserver" in window) {
      var tuiIo = new IntersectionObserver(function (entries) {
        if (entries.some(function (e) { return e.isIntersecting; })) {
          tuiIo.disconnect();
          start();
        }
      }, { rootMargin: "400px 0px" });
      tuiIo.observe(mount);
    } else {
      start();
    }
  }
})();
