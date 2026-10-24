/* Orphis console — small behaviours (T21). No dependencies; loaded deferred.
   1) Theme toggle: tabler-theme.min.js (in <head>) applies the stored or
      system theme before first paint; this flips it on click and persists the
      choice under the same localStorage key ("tabler-theme").
   2) Chat pane: keep the newest message in view after each HTMX/SSE swap. */
(function () {
  "use strict";

  function setTheme(next) {
    document.documentElement.setAttribute("data-bs-theme", next);
    try {
      localStorage.setItem("tabler-theme", next);
    } catch (e) {
      /* private mode: the choice just does not persist */
    }
    document.querySelectorAll("[data-theme-toggle]").forEach(function (b) {
      b.setAttribute("aria-pressed", next === "dark" ? "true" : "false");
    });
  }

  document.addEventListener("click", function (e) {
    var btn = e.target.closest("[data-theme-toggle]");
    if (!btn) return;
    var dark = document.documentElement.getAttribute("data-bs-theme") === "dark";
    setTheme(dark ? "light" : "dark");
  });

  function toBottom(el) {
    if (el) el.scrollTop = el.scrollHeight;
  }

  document.addEventListener("htmx:afterSwap", function (e) {
    var t = e.target;
    if (t && t.id === "chat") toBottom(t);
  });

  document.addEventListener("DOMContentLoaded", function () {
    var dark = document.documentElement.getAttribute("data-bs-theme") === "dark";
    document.querySelectorAll("[data-theme-toggle]").forEach(function (b) {
      b.setAttribute("aria-pressed", dark ? "true" : "false");
    });
    var chat = document.getElementById("chat");
    if (chat) {
      chat.style.scrollBehavior = "auto";
      toBottom(chat);
      chat.style.scrollBehavior = "";
    }
  });
})();
