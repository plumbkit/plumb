/* plumb site: behaviour shared by every page (landing, 404, blog).
 *
 * The first-paint half (adding the `js` class and applying the saved theme)
 * stays inline in each page's <head> so there is no flash of the wrong theme.
 * Everything here is progressive enhancement: pages are fully readable without
 * it (see the `html:not(.js)` rules in styles.css).
 */
(function () {
  "use strict";

  var root = document.documentElement;
  var reducedMotion = matchMedia("(prefers-reduced-motion: reduce)").matches;

  /* Header turns to glass once the page scrolls. */
  var header = document.getElementById("hdr");
  if (header) {
    var onScroll = function () {
      header.classList.toggle("scrolled", window.scrollY > 24);
    };
    onScroll();
    addEventListener("scroll", onScroll, { passive: true });
  }

  /* Theme toggle. The choice is remembered under the same key the head script
     reads, so the landing page, the blog and the 404 stay in step. */
  var themeButtons = document.querySelectorAll(".theme-toggle");
  function currentTheme() {
    return root.getAttribute("data-theme") ||
      (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light");
  }
  function labelThemeButtons() {
    var next = currentTheme() === "dark" ? "light" : "dark";
    themeButtons.forEach(function (b) {
      b.setAttribute("aria-label", "Switch to " + next + " theme");
    });
  }
  themeButtons.forEach(function (b) {
    b.addEventListener("click", function () {
      var next = currentTheme() === "dark" ? "light" : "dark";
      root.setAttribute("data-theme", next);
      try { localStorage.setItem("plumb-theme", next); } catch (e) { /* private mode */ }
      labelThemeButtons();
    });
  });
  labelThemeButtons();

  /* Mobile menu. */
  var toggle = document.querySelector(".nav-toggle");
  var menu = document.getElementById("site-nav");
  if (toggle && menu) {
    var setOpen = function (open) {
      menu.classList.toggle("is-open", open);
      toggle.setAttribute("aria-expanded", String(open));
    };
    toggle.addEventListener("click", function () {
      setOpen(!menu.classList.contains("is-open"));
    });
    menu.addEventListener("click", function (e) {
      if (e.target.closest("a")) setOpen(false);
    });
    document.addEventListener("keydown", function (e) {
      if (e.key === "Escape" && menu.classList.contains("is-open")) {
        setOpen(false);
        toggle.focus();
      }
    });
    document.addEventListener("click", function (e) {
      if (!e.target.closest(".nav")) setOpen(false);
    });
  }

  /* Copy buttons: <button class="copy" data-copy="text">. Hidden where the
     Clipboard API is unavailable (non-secure contexts) rather than failing. */
  var copyButtons = document.querySelectorAll("[data-copy]");
  if (copyButtons.length) {
    var live = document.createElement("span");
    live.className = "sr-only";
    live.setAttribute("role", "status");
    document.body.appendChild(live);
    copyButtons.forEach(function (b) {
      if (!navigator.clipboard) { b.hidden = true; return; }
      b.addEventListener("click", function () {
        navigator.clipboard.writeText(b.dataset.copy).then(function () {
          var label = b.textContent;
          b.textContent = "copied";
          live.textContent = "Copied to clipboard";
          setTimeout(function () { b.textContent = label; live.textContent = ""; }, 1600);
        }, function () {
          // Permission denied or no secure context: say so rather than nothing.
          live.textContent = "Copy failed; select the command and copy it by hand";
        });
      });
    });
  }

  /* Reveal on scroll: .rv elements and timelines gain `.in` when they enter the
     viewport. styles.css only hides them when `.js` is set, and never under
     prefers-reduced-motion. */
  var reveal = document.querySelectorAll(".rv, .timeline");
  if (reveal.length) {
    if (reducedMotion || !("IntersectionObserver" in window)) {
      reveal.forEach(function (el) { el.classList.add("in"); });
    } else {
      var io = new IntersectionObserver(function (entries) {
        entries.forEach(function (entry) {
          if (entry.isIntersecting) {
            entry.target.classList.add("in");
            io.unobserve(entry.target);
          }
        });
      }, { threshold: 0.12, rootMargin: "0px 0px -8% 0px" });
      var n = 0;
      reveal.forEach(function (el) {
        if (el.classList.contains("rv")) {
          el.style.transitionDelay = Math.min(n++, 5) * 70 + "ms";
        } else {
          el.querySelectorAll(".tl").forEach(function (item, i) {
            item.style.transitionDelay = i * 240 + "ms";
          });
        }
        io.observe(el);
      });
    }
  }
})();
