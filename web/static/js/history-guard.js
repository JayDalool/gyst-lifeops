// GYST-208: Back and Forward must not show a signed-in page after sign-out or an expired session.
// The server sends Cache-Control: no-store on every private answer, which already keeps these pages out of the
// HTTP cache. This script covers the browser's back/forward cache, which can hold a whole live page:
//  1. an unload listener (nothing in it) makes the page ineligible for that cache where browsers honour it;
//  2. where a browser restores the page anyway (pageshow with persisted), the page is hidden at once and
//     reloaded. The hide does not depend on any answer, so nothing can unhide it: the reload asks the server,
//     which shows the page again while signed in or sends the browser to the sign-in page when signed out.
// It reads no data, makes no request of its own and sets nothing in storage.
(function () {
  "use strict";
  window.addEventListener("unload", function () {});
  window.addEventListener("pageshow", function (event) {
    if (!event.persisted) return;
    document.documentElement.setAttribute("hidden", "");
    document.documentElement.style.display = "none";
    window.location.reload();
  });
})();
