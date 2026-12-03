// GYST-246: a fast double tap on Send posted the question twice, and the server (one Coach request at a
// time) answered the second with "busy" while the first was still running. The first submit now disables
// every Coach form's button; any later submit event (second tap, Enter) is cancelled. No inline script.
document.addEventListener("DOMContentLoaded", function () {
  var forms = document.querySelectorAll("[data-coach-form]");
  var send = document.querySelector("[data-coach-send]");
  if (!forms.length) return;
  var label = send ? send.textContent : "";
  var pending = false;
  function setPending(on) {
    pending = on;
    forms.forEach(function (f) {
      f.querySelectorAll("button").forEach(function (b) { b.disabled = on; });
    });
    if (send) {
      send.textContent = on ? "Thinking…" : label;
      send.setAttribute("aria-busy", String(on));
      send.style.opacity = on ? "0.6" : "";
    }
  }
  forms.forEach(function (f) {
    f.addEventListener("submit", function (e) {
      if (pending) { e.preventDefault(); return; }
      // Disable after the browser has read the form, so this submit itself is not lost.
      pending = true;
      setTimeout(function () { setPending(true); }, 0);
    });
  });
  // Back/forward can restore this page frozen in the pending state; the answer or error is a new page load.
  window.addEventListener("pageshow", function (e) { if (e.persisted) setPending(false); });
});
