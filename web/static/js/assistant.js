// GYST-256: a fast double tap on Send must not post the question twice (one question runs at a time
// on the server). The first submit disables every Secretary form's buttons; a later submit is cancelled.
// No inline script. Same shape as coach-guard.js.
document.addEventListener("DOMContentLoaded", function () {
  var forms = document.querySelectorAll("[data-assistant-form]");
  var send = document.querySelector("[data-assistant-send]");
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
      pending = true;
      // After the browser has read the form, so this submit itself is not lost.
      setTimeout(function () { setPending(true); }, 0);
    });
  });
  // Back/forward can restore this page frozen in the pending state.
  window.addEventListener("pageshow", function (e) { if (e.persisted) setPending(false); });
});
