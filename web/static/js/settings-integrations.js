// GYST-312: a failed client save (or any failed Integrations action) answers
// on its own URL with the card already showing the error. Bring that error
// into view and move the address to /settings#integrations so a reload does
// not repost the form.
(function () {
  "use strict";
  var err = document.querySelector("#integrations [data-integrations-error]");
  if (!err) return;
  if (window.location.pathname.indexOf("/settings/integrations/") === 0 && window.history && window.history.replaceState) {
    window.history.replaceState(null, "", "/settings#integrations");
  }
  err.setAttribute("tabindex", "-1");
  var reduce = window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches;
  err.scrollIntoView({ block: "center", behavior: reduce ? "auto" : "smooth" });
  err.focus({ preventScroll: true });
})();
