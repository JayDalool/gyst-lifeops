// GYST-188 (a3 section 7): the show-password button, and nothing else. Nothing is stored or sent;
// the security review reads this file line by line, so it stays this short.
// While the password is readable, Chromium writes it into the profile's session files and keeps it
// for Back, so autocomplete is off while shown, and the field is masked again on submit and pagehide.
document.addEventListener("DOMContentLoaded", function () {
  var button = document.querySelector("[data-signin-show]");
  var input = document.getElementById("password");
  if (!button || !input) return;
  function show(on) {
    input.type = on ? "text" : "password";
    input.autocomplete = on ? "off" : "current-password";
    button.setAttribute("aria-pressed", String(on));
  }
  button.hidden = false;
  button.addEventListener("click", function () { show(input.type === "password"); });
  if (input.form) input.form.addEventListener("submit", function () { show(false); });
  window.addEventListener("pagehide", function () { show(false); });
});
