/* ==========================================================================
   Design v2 map + interactions (port of docs/design/v2/assets/app.js).
   Only touches elements marked [data-map-v2], so unported v1 pages are
   unaffected. No continuous rAF loops: the single script animation is the
   marker flight on node click, one short run that terminates.

   Coordinates: node data-x / data-y are percentages of the map box on both
   axes (the server renders LeftPct/TopPct), so the SVG uses a 0-100 viewBox
   stretched to fill.
   ========================================================================== */
(function () {
  "use strict";

  // Delegated handlers replacing the inline on*= attributes, so the CSP can
  // keep script-src 'self' with no 'unsafe-inline'.
  document.addEventListener("change", function (event) {
    var el = event.target;
    if (!el || !el.matches || !el.matches("[data-autosubmit]") || !el.form) return;
    if (el.dataset.autosubmit === "plain") el.form.submit();
    else el.form.requestSubmit();
  });
  // GYST-242 (c1): a food tile's own or product photo can 404; the browser then
  // draws a broken-image glyph over the category icon. An image error does not
  // bubble, so listen in the capture phase and drop only the failed tile image,
  // which leaves the 40x40 tile with its icon. No inline onerror (CSP).
  document.addEventListener("error", function (event) {
    var img = event.target;
    if (img && img.tagName === "IMG" && img.closest && img.closest(".hv3-food-pic")) img.remove();
  }, true);
  // app.js is deferred, so a server-rendered tile photo may have failed before the
  // listener above existed; sweep those once at start (has a source, complete, no width = failed).
  Array.prototype.forEach.call(document.querySelectorAll(".hv3-food-pic img"), function (img) {
    // currentSrc is required: a lazy photo that has not started loading is also
    // complete with width 0 in some browsers, but has no currentSrc; a failed request does.
    if (img.currentSrc && img.complete && img.naturalWidth === 0) img.remove();
  });
  document.addEventListener("submit", function (event) {
    var form = event.target;
    if (form && form.matches && form.matches("form[data-confirm]") && !window.confirm(form.dataset.confirm)) {
      event.preventDefault();
    }
  });
  document.addEventListener("click", function (event) {
    var btn = event.target && event.target.closest ? event.target.closest("[data-copy-target]") : null;
    if (!btn) return;
    var el = document.getElementById(btn.dataset.copyTarget);
    if (!el || !navigator.clipboard) return;
    navigator.clipboard.writeText(el.value).then(function () { btn.textContent = "Copied"; });
  });

  var VB = 100;

  function reducedMotion() {
    return (
      window.matchMedia("(prefers-reduced-motion: reduce)").matches ||
      document.documentElement.dataset.motion === "reduced"
    );
  }

	function urlBase64ToUint8Array(value) {
	  var padding = "=".repeat((4 - value.length % 4) % 4);
	  var raw = atob((value + padding).replace(/-/g, "+").replace(/_/g, "/"));
	  return Uint8Array.from(raw, function (character) { return character.charCodeAt(0); });
	}

	// Resolves {ok, endpoint}: GYST-185 needs the endpoint to confirm this browser's own subscription is the one the server stored.
	function enableWebPush() {
	  var failed = { ok: false, endpoint: null };
	  if (!("serviceWorker" in navigator) || !("PushManager" in window)) return Promise.resolve(failed);
	  return navigator.serviceWorker.ready.then(function (registration) {
		return fetch("/api/push/vapid-key", { headers: { Accept: "application/json" } }).then(function (response) {
		  if (!response.ok) return null;
		  return response.json();
		}).then(function (config) {
		  if (!config) return failed;
		  return registration.pushManager.getSubscription().then(function (existing) {
			return existing || registration.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: urlBase64ToUint8Array(config.publicKey) });
		  }).then(function (subscription) {
			return fetch("/api/push/subscribe", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(subscription) }).then(function (response) {
			  return { ok: response.ok, endpoint: subscription.endpoint };
			});
		  });
		});
	  }).catch(function () { return failed; });
	}

	// GYST-185: one Off / On for every GYST alert on this device. The server already deletes a row by endpoint;
	// this is the browser half. The marker holds only 'off' (an off() sent, or may have sent, the DELETE; the browser
	// subscription still has to go) or 'pending' (an on() has not confirmed), never data. With a subscription still
	// present either value reads Not confirmed, so a reload or a second tab cannot show a false On or a false Off.
	// Only on() writes 'pending'. on() clears it; so does off() when no subscription exists (GYST-262: an On that failed
	// before subscribing left 'pending' behind, so every later load said Not confirmed). state() clears only 'off'.
	var DEVICE_KEY = "gyst-push-device";
	var deviceAlerts = (function () {
	  var TEXT = {
		unsupported: "Alerts are not available in this browser.",
		blocked: "Blocked in this browser's site settings. Allow notifications for GYST, then turn alerts on.",
		off: "Alerts are off on this device.",
		on: "On in this browser. If alerts stop arriving, turn this off and on again.",
		notconfirmed: "Not confirmed. Reload to check."
	  };
	  function read() { try { return window.localStorage.getItem(DEVICE_KEY); } catch (e) { return null; } }
	  function write(value) { try { window.localStorage.setItem(DEVICE_KEY, value); } catch (e) { /* storage unavailable: a partial Off or failed On is said once */ } }
	  function clearIf(value) { try { if (window.localStorage.getItem(DEVICE_KEY) === value) window.localStorage.removeItem(DEVICE_KEY); } catch (e) { /* see write() */ } }
	  function result(status, note) { return { status: status, text: TEXT[status], note: note || "" }; }
	  function supported() { return "serviceWorker" in navigator && "PushManager" in window && "Notification" in window; }
	  function subscription() {
		return navigator.serviceWorker.ready.then(function (registration) { return registration.pushManager.getSubscription(); });
	  }
	  // GYST-185 review c2: opposing actions in two tabs (A On while B Off) could leave delivery live while B said Off.
	  // One short-lived lock in localStorage serializes them; the refused tab says Not confirmed. localStorage has no
	  // compare-and-swap, so write-then-read narrows the window; the reconcile step in on() covers what is left.
	  var LOCK_KEY = "gyst-push-lock", LOCK_MS = 15000;
	  var tabId = Math.random().toString(36).slice(2);
	  function acquire() {
		try {
		  var raw = window.localStorage.getItem(LOCK_KEY);
		  if (raw) { var parts = raw.split(":"); if (parts[0] !== tabId && Date.now() - Number(parts[1]) < LOCK_MS) return false; }
		  window.localStorage.setItem(LOCK_KEY, tabId + ":" + Date.now());
		  return (window.localStorage.getItem(LOCK_KEY) || "").indexOf(tabId + ":") === 0;
		} catch (e) { return true; /* storage unavailable: no lock, said as a limit */ }
	  }
	  function release() {
		try { var raw = window.localStorage.getItem(LOCK_KEY); if (raw && raw.indexOf(tabId + ":") === 0) window.localStorage.removeItem(LOCK_KEY); } catch (e) { /* see acquire() */ }
	  }
	  var REFUSED = "Another tab is changing alerts. Try again in a moment.";
	  function locked(run) {
		// Web Locks give real exclusion for as long as run() takes, however slow the network. The lease below is only the
		// fallback for browsers without them; if its lease expires mid-action, the 'off' marker plus a kept
		// subscription shows Not confirmed in every tab until cleanup is confirmed.
		if (navigator.locks && navigator.locks.request) {
		  return navigator.locks.request("gyst-push-device", { ifAvailable: true }, function (lock) {
			return lock ? run() : result("notconfirmed", REFUSED);
		  });
		}
		if (!acquire()) return Promise.resolve(result("notconfirmed", REFUSED));
		return run().then(function (r) { release(); return r; }, function (e) { release(); throw e; });
	  }
	  // Used wherever delivery is uncertain: never claims sending stopped, because a surviving row or subscription can still deliver.
	  var CLEANUP_FAILED = "Alerts may still arrive. Reload to retry cleanup.";
	  var STOPPED = CLEANUP_FAILED;

	  // passive: only look (storage events and re-renders), never unsubscribe or touch the marker.
	  function state(passive) {
		if (!supported()) return Promise.resolve(result("unsupported"));
		if (Notification.permission === "denied") return Promise.resolve(result("blocked"));
		return subscription().then(function (sub) {
		  if (!sub) {
			// 'pending' with no subscription yet: another tab's on() may be mid-subscribe or lost its reply, so never Off.
			if (read() === "pending") return result("notconfirmed");
			if (!passive) clearIf("off");
			return result("off");
		  }
		  var marker = read();
		  if (marker === "off" && !passive) {
			// Re-read just before acting: another tab's on() may have written 'pending' since.
			marker = read();
			if (marker === "off") {
			  // The DELETE that wrote 'off' may never have reached the server: repeat it (idempotent) under the lock
			  // before dropping the subscription, or the row would outlive the endpoint this tab discards.
			  return locked(function () {
				return fetch("/api/push/subscribe", { method: "DELETE", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ endpoint: sub.endpoint }) }).then(function (response) {
				  if (!response.ok && response.status !== 404) return result("notconfirmed", CLEANUP_FAILED);
				  if (read() !== "off") return result("notconfirmed");
				  return Promise.resolve().then(function () { return sub.unsubscribe(); }).then(function (done) {
					if (done) { clearIf("off"); return result("off"); }
					return result("notconfirmed", CLEANUP_FAILED);
				  });
				});
			  }).catch(function () { return result("notconfirmed", CLEANUP_FAILED); });
			}
		  }
		  // 'off' with the browser subscription still here: cleanup is not confirmed, so never Off.
		  if (marker === "off") return result("notconfirmed", CLEANUP_FAILED);
		  if (marker === "pending") return result("notconfirmed");
		  return result("on");
		}).catch(function () { return result("notconfirmed"); });
	  }

	  function off() {
		if (!supported()) return Promise.resolve(result("unsupported"));
		return locked(function () {
		  return subscription().then(function (sub) {
			// Under the lock no on() is mid-flight in this browser, and no POST was made without a subscription, so both markers are stale.
			if (!sub) { clearIf("off"); clearIf("pending"); return result("off"); }
			// A failed DELETE keeps the state it started from: an earlier unconfirmed turn-on stays Not confirmed.
			var uncertain = read() === "pending" || read() === "off";
			function failed(note) { return uncertain ? result("notconfirmed", note) : result("on", note); }
			return fetch("/api/push/subscribe", { method: "DELETE", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ endpoint: sub.endpoint }) }).then(function (response) {
			  if (response.status === 401) return failed(uncertain ? "Sign in again, then turn alerts off. They may still be on." : "Sign in again; alerts are still on.");
			  if (!response.ok) return failed(uncertain ? "Could not turn off. Alerts may still be on." : "Could not turn off; alerts are still on.");
			  // The row is gone: write 'off' before the browser step so a failed unsubscribe cannot show On.
			  write("off");
			  return Promise.resolve().then(function () { return sub.unsubscribe(); }).then(function (done) {
				if (done) { clearIf("off"); return result("off"); }
				return result("notconfirmed", STOPPED);
			  }, function () { return result("notconfirmed", STOPPED); });
			}, function () {
			  // A lost response may still have committed the DELETE. Say Not confirmed and mark 'off' so every tab does,
			  // and the next load removes the browser subscription (the sender drops a row whose subscription is gone).
			  write("off");
			  return result("notconfirmed", "Could not confirm the change. Alerts may be off or on; reload to check.");
			});
		  });
		}).catch(function () { return result("notconfirmed", "Could not turn off. Alerts may still be on."); });
	  }

	  function on() {
		if (!supported()) return Promise.resolve(result("unsupported"));
		if (Notification.permission === "denied") return Promise.resolve(result("blocked"));
		var asked = Notification.permission === "default" ? Notification.requestPermission() : Promise.resolve(Notification.permission);
		return asked.then(function (permission) {
		  if (permission === "denied") return result("blocked");
		  if (permission !== "granted") return result("off");
		  return locked(function () {
			write("pending");
			return enableWebPush().then(function (pushed) {
			  if (!pushed.ok) {
				// 'off' here means another tab's Off landed during this on(): keep it, the next load unsubscribes.
				if (read() !== "off") write("pending");
				return result("notconfirmed", "Could not turn on; try again.");
			  }
			  return subscription().then(function (sub) {
				if (read() === "off") return undo(sub, pushed.endpoint);
				if (sub && sub.endpoint === pushed.endpoint) { clearIf("pending"); return result("on"); }
				write("pending");
				return result("notconfirmed");
			  });
			});
		  });
		}).catch(function () {
		  if (read() !== "off") write("pending");
		  return result("notconfirmed", "Could not turn on; try again.");
		});
	  }
	  // Another tab's Off landed while this on() ran, so this POST may have re-created the row after that DELETE.
	  // Reconcile: delete it again and drop the browser subscription; anything short of both stays Not confirmed.
	  function undo(sub, endpoint) {
		var unsure = result("notconfirmed", "Another tab turned alerts off while this tab turned them on, and cleanup did not finish. Alerts may still arrive. Reload to retry.");
		return fetch("/api/push/subscribe", { method: "DELETE", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ endpoint: endpoint }) }).then(function (response) {
		  if (!response.ok || !sub) return unsure;
		  return Promise.resolve().then(function () { return sub.unsubscribe(); }).then(function (done) {
			if (!done) return unsure;
			clearIf("off");
			return result("off", "Another tab turned alerts off, so this tab's turn-on was undone.");
		  }, function () { return unsure; });
		}, function () { return unsure; });
	  }
	  return { state: state, on: on, off: off, waiting: function () { return result("notconfirmed"); } };
	})();
	window.GYSTDeviceAlerts = deviceAlerts;

	// Today's sheet and the Settings rows both listen here, so one tap updates every row.
	var deviceListeners = [];
	var deviceBusy = false;
	function publishDevice(result) { deviceListeners.forEach(function (listener) { listener(result); }); }
	function refreshDevice(passive) { return deviceAlerts.state(passive).then(publishDevice); }

	function initDeviceAlerts() {
	  var rows = Array.prototype.slice.call(document.querySelectorAll("[data-device-alerts]"));
	  rows.forEach(function (row) {
		var status = row.querySelector("[data-device-alerts-status]");
		var note = row.querySelector("[data-device-alerts-note]");
		var offButton = row.querySelector("[data-device-alerts-off]");
		var onButton = row.querySelector("[data-device-alerts-on]");
		function act(run, waiting) {
		  if (deviceBusy) return;
		  deviceBusy = true;
		  // While On is in flight the old label would claim Off; say Not confirmed until the reply is known.
		  if (waiting) publishDevice(deviceAlerts.waiting());
		  deviceListeners.forEach(function (listener) { listener(null); });
		  run().then(function (result) { deviceBusy = false; publishDevice(result); });
		}
		if (offButton) offButton.addEventListener("click", function () { act(deviceAlerts.off); });
		if (onButton) onButton.addEventListener("click", function () { act(deviceAlerts.on, true); });
		deviceListeners.push(function (result) {
		  if (!result) {
			if (offButton) offButton.disabled = true;
			if (onButton) onButton.disabled = true;
			return;
		  }
		  if (status) status.textContent = result.text;
		  if (note) { note.textContent = result.note; note.hidden = !result.note; }
		  if (offButton) { offButton.hidden = result.status !== "on" && result.status !== "notconfirmed"; offButton.disabled = false; }
		  if (onButton) { onButton.hidden = result.status !== "off" && result.status !== "notconfirmed"; onButton.disabled = false; }
		});
	  });
	  if (!deviceListeners.length) return;
	  refreshDevice(false);
	  // Another tab changed the marker: re-render only, never unsubscribe or fetch from here.
	  window.addEventListener("storage", function (event) {
		if (event.key === DEVICE_KEY || event.key === null) refreshDevice(true);
	  });
	}

  /* Smooth curve through points (Catmull-Rom -> cubic beziers) */
  function curve(pts) {
    var d = "M" + pts[0].x + " " + pts[0].y;
    for (var i = 0; i < pts.length - 1; i++) {
      var p0 = pts[i - 1] || pts[i], p1 = pts[i], p2 = pts[i + 1], p3 = pts[i + 2] || p2;
      d += " C" + (p1.x + (p2.x - p0.x) / 6).toFixed(1) + " " + (p1.y + (p2.y - p0.y) / 6).toFixed(1) +
           "," + (p2.x - (p3.x - p1.x) / 6).toFixed(1) + " " + (p2.y - (p3.y - p1.y) / 6).toFixed(1) +
           "," + p2.x + " " + p2.y;
    }
    return d;
  }

  var MARKER =
    '<svg viewBox="0 0 22 22" aria-hidden="true">' +
    '<path d="M3.5 11 L18.5 5.5 L14.5 11 L18.5 16.5 Z" fill="currentColor"/></svg>';

  function initMap(map) {
    var state = { path: null, total: 0, len: 0, busy: false };

    var svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    svg.setAttribute("class", "routes");
    svg.setAttribute("viewBox", "0 0 " + VB + " " + VB);
    svg.setAttribute("preserveAspectRatio", "none");
    svg.setAttribute("aria-hidden", "true");
    map.insertBefore(svg, map.firstChild);

    var marker = document.createElement("div");
    marker.className = "marker";
    marker.innerHTML = MARKER;
    map.appendChild(marker);

    var tip = document.createElement("div");
    tip.className = "tip";
    tip.setAttribute("role", "status");
    map.appendChild(tip);

    function nodes() {
      return Array.prototype.slice.call(map.querySelectorAll(".node"));
    }

    function lengthNear(pt) {
      var best = 0, bd = Infinity;
      for (var i = 0; i <= 300; i++) {
        var l = (state.total * i) / 300;
        var p = state.path.getPointAtLength(l);
        var d = (p.x - pt.x) * (p.x - pt.x) + (p.y - pt.y) * (p.y - pt.y);
        if (d < bd) { bd = d; best = l; }
      }
      return best;
    }

    function placeMarker(len) {
      var p = state.path.getPointAtLength(len);
      var q = state.path.getPointAtLength(Math.min(state.total, len + 1));
      var w = map.clientWidth, h = map.clientHeight;
      var x = (p.x / VB) * w, y = (p.y / VB) * h;
      var deg = Math.atan2((q.y - p.y) * h / VB, (q.x - p.x) * w / VB) * 180 / Math.PI;
      marker.style.transform = "translate(" + x + "px," + y + "px) rotate(" + deg + "deg)";
    }

    function build() {
      var ns = nodes();
      if (ns.length < 2) return;
      var pts = ns.map(function (n) {
        n.style.left = +n.dataset.x + "%";
        n.style.top = +n.dataset.y + "%";
        return { x: +n.dataset.x, y: +n.dataset.y };
      });
      var d = curve(pts);
      svg.innerHTML =
        '<path class="route" vector-effect="non-scaling-stroke" d="' + d + '"/>' +
        '<path class="route-done" vector-effect="non-scaling-stroke" d="' + d + '"/>';
      state.path = svg.lastChild;
      state.total = state.path.getTotalLength();
      var cur = Math.max(0, ns.findIndex(function (n) { return n.classList.contains("current"); }));
      state.len = lengthNear(pts[cur]);
      state.path.style.strokeDasharray = state.len + " " + (state.total + 10);
      placeMarker(state.len);
      wire(ns);
    }

    function showTip(n) {
      var d = n.dataset;
      var html = "<b></b>";
      tip.innerHTML = html;
      tip.firstChild.textContent = d.title || "";
      if (d.status) {
        var row = document.createElement("div");
        row.className = "row";
        var span = document.createElement("span");
        span.textContent = d.status;
        row.appendChild(span);
        tip.appendChild(row);
      }
      var mr = map.getBoundingClientRect(), nr = n.getBoundingClientRect();
      var x = nr.left - mr.left + nr.width / 2;
      var y = nr.top - mr.top;
      tip.style.left = Math.max(8, Math.min(x - 110, mr.width - 230)) + "px";
      var above = y - tip.offsetHeight - 10;
      tip.style.top = (above > 6 ? above : y + nr.height + 10) + "px";
      tip.classList.add("open");
    }
    function hideTip() { tip.classList.remove("open"); }

    /* Marker flight: a single short rAF run, only on click. */
    function fly(target, cb) {
      if (reducedMotion()) { state.len = target; placeMarker(target); if (cb) cb(); return; }
      if (state.busy) return;
      state.busy = true;
      var from = state.len, t0 = performance.now();
      var dur = Math.min(900, Math.max(450, Math.abs(target - from) * 4));
      (function frame(now) {
        var t = Math.min(1, (now - t0) / dur);
        var e = t < 0.5 ? 2 * t * t : 1 - Math.pow(-2 * t + 2, 2) / 2;
        placeMarker(from + (target - from) * e);
        if (t < 1) requestAnimationFrame(frame);
        else { state.len = target; state.busy = false; if (cb) cb(); }
      })(t0);
    }

    function wire(ns) {
      ns.forEach(function (n) {
        n.addEventListener("mouseenter", function () { showTip(n); });
        n.addEventListener("mouseleave", hideTip);
        n.addEventListener("focus", function () { showTip(n); });
        n.addEventListener("blur", hideTip);
        n.addEventListener("click", function () {
          if (n.classList.contains("locked")) { showTip(n); return; }
          fly(lengthNear({ x: +n.dataset.x, y: +n.dataset.y }), function () {
            if (n.dataset.href) window.location.href = n.dataset.href;
          });
        });
      });
    }

    build();
    window.addEventListener("resize", function () { if (state.path) placeMarker(state.len); });

    /* Pause the current-node pulse when the map is offscreen. */
    if ("IntersectionObserver" in window) {
      new IntersectionObserver(function (entries) {
        map.classList.toggle("paused", !entries[0].isIntersecting);
      }).observe(map);
    }

    return { rebuild: build };
  }

  /* ---------------- small stuff (copy buttons, reduced-motion toggle) ------ */
  function initMisc() {
    document.querySelectorAll("[data-next-prayer]").forEach(function (hero) {
      var output = hero.querySelector("[data-prayer-countdown]");
      // The hooks live in the Now block; a missing one must not throw, because
      // everything after this loop (copy buttons, motion toggle, nav menus) shares this function.
      var target = new Date(hero.dataset.nextPrayer).getTime();
	  var enable = hero.querySelector("[data-prayer-enable]");
	  var test = hero.querySelector("[data-prayer-test]");
	  var alertState = hero.querySelector("[data-prayer-alert-state]");
	  if (!output || !enable || !test || !alertState) return;
	  var audio = document.querySelector("[data-prayer-audio]");
	  var audioContext = null;
	  var alertsEnabled = false;
	  var prayerTimes = Array.prototype.slice.call(document.querySelectorAll("[data-prayer-at]"));

	  function chime() {
		var Context = window.AudioContext || window.webkitAudioContext;
		if (!Context) return;
		audioContext = audioContext || new Context();
		if (audioContext.state === "suspended") audioContext.resume();
		[0, 0.18].forEach(function (delay, index) {
		  var oscillator = audioContext.createOscillator();
		  var gain = audioContext.createGain();
		  oscillator.frequency.value = index ? 659.25 : 523.25;
		  gain.gain.setValueAtTime(0.0001, audioContext.currentTime + delay);
		  gain.gain.exponentialRampToValueAtTime(0.16, audioContext.currentTime + delay + 0.02);
		  gain.gain.exponentialRampToValueAtTime(0.0001, audioContext.currentTime + delay + 0.55);
		  oscillator.connect(gain).connect(audioContext.destination);
		  oscillator.start(audioContext.currentTime + delay);
		  oscillator.stop(audioContext.currentTime + delay + 0.58);
		});
	  }
	  function playAlert() {
		if (audio && audio.getAttribute("src")) {
		  audio.currentTime = 0;
		  audio.play().catch(function () { alertState.textContent = "Audio was blocked; use Test sound to enable it."; });
		} else chime();
	  }
	  function checkPrayerAlerts() {
		if (!alertsEnabled) return;
		var now = Date.now();
		prayerTimes.forEach(function (item) {
		  var at = new Date(item.dataset.prayerAt).getTime();
		  var key = item.dataset.prayerAt + ":" + item.dataset.prayerName;
		  if (now < at || now - at > 1500 || sessionStorage.getItem("lifeops-prayer-" + key)) return;
		  sessionStorage.setItem("lifeops-prayer-" + key, "sent");
		  if (notifyAllowed && "Notification" in window && Notification.permission === "granted") new Notification(item.dataset.prayerName + " prayer", { body: "It is time for " + item.dataset.prayerName + "." });
		  playAlert();
		});
	  }
	  var soundOnly = false;
	  var notifyAllowed = false;
	  // In-page sound and notifications follow this device's state: only On (or, after a tap, Blocked or
	  // Unsupported, sound only) plays; Off stops them (GYST-185 c6).
	  deviceListeners.push(function (result) {
		if (!result) { enable.disabled = true; return; }
		// Sound-only enablement (Blocked, Unsupported) must never raise a Notification, even if the permission reads granted.
		notifyAllowed = result.status === "on";
		alertsEnabled = result.status === "on" || (soundOnly && (result.status === "blocked" || result.status === "unsupported"));
		enable.disabled = result.status === "on";
		enable.textContent = result.status === "on" ? "Prayer alerts enabled" : "Enable prayer alerts and Athan";
		alertState.textContent = result.note || (result.status === "on" ? "Alerts are enabled, including closed-browser prayer notifications." : soundOnly && alertsEnabled ? "Sound is enabled while this page is open; browser notifications are unavailable." : result.text);
	  });
	  enable.addEventListener("click", function () {
		playAlert();
		if (audio && audio.getAttribute("src")) {
		  audio.muted = true;
		  audio.play().then(function () { audio.pause(); audio.currentTime = 0; audio.muted = false; }).catch(function () { audio.muted = false; });
		}
		if (deviceBusy) return;
		deviceBusy = true;
		soundOnly = true;
		publishDevice(null);
		deviceAlerts.on().then(function (result) { deviceBusy = false; publishDevice(result); });
	  });
	  test.addEventListener("click", playAlert);
      function tick() {
        var remaining = Math.max(0, target - Date.now());
        var total = Math.floor(remaining / 1000);
        var hours = Math.floor(total / 3600);
        var minutes = Math.floor((total % 3600) / 60);
        output.textContent = isNaN(target) ? "\u2014" : (hours > 0 ? hours + "h " + String(minutes).padStart(2, "0") + "m" : minutes + "m");
		checkPrayerAlerts();
        if (remaining === 0) window.setTimeout(function () { window.location.reload(); }, 1000);
      }
      tick();
      window.setInterval(tick, 1000);
    });

    document.querySelectorAll("[data-copy]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var el = document.querySelector(btn.dataset.copy);
        var done = function () {
          var t = btn.textContent;
          btn.textContent = "Copied";
          setTimeout(function () { btn.textContent = t; }, 1500);
        };
        if (navigator.clipboard && el) navigator.clipboard.writeText(el.textContent.trim()).then(done);
        else done();
      });
    });

    var motion = document.querySelector("[data-motion-toggle]");
    if (motion) {
      motion.checked = document.documentElement.dataset.motion === "reduced";
      motion.addEventListener("change", function () {
        if (motion.checked) document.documentElement.dataset.motion = "reduced";
        else delete document.documentElement.dataset.motion;
        try { localStorage.setItem("lifeops-motion", motion.checked ? "reduced" : ""); } catch (e) {}
      });
    }

    var navMenus = Array.prototype.slice.call(document.querySelectorAll(".nav-menu"));
    navMenus.forEach(function (menu) {
      menu.addEventListener("toggle", function () {
        if (!menu.open) return;
        navMenus.forEach(function (other) {
          if (other !== menu) other.open = false;
        });
      });
    });
    document.addEventListener("click", function (event) {
      navMenus.forEach(function (menu) {
        if (!menu.contains(event.target)) menu.open = false;
      });
    });
    document.addEventListener("keydown", function (event) {
      if (event.key !== "Escape") return;
      navMenus.forEach(function (menu) {
        if (menu.open && menu.contains(document.activeElement)) menu.querySelector("summary").focus();
        menu.open = false;
      });
    });
  }

	if ("serviceWorker" in navigator) window.addEventListener("load", function () { navigator.serviceWorker.register("/service-worker.js").catch(function () {}); });

  // Navigation may grow with text zoom or safe-area changes. Keep content and
  // the Galaxy inside the actual available rectangle, without fixed pixel guesses.
  function initShellClearance() {
    var header = document.querySelector(".gyst-topbar");
    var nav = document.querySelector(".gyst-primary");
    var bar = document.querySelector(".gyst-projects-subnav");
    if (!header || !nav || !("ResizeObserver" in window)) return;
    var observer = new ResizeObserver(function () {
      // GYST-190: the Projects bar wraps to more rows at large text; the Galaxy stage must give back its real height (on body: the 52px fallback rule is on body.galaxy-page).
      if (bar && document.body.classList.contains("galaxy-page")) document.body.style.setProperty("--gyst-subnav-clearance", Math.ceil(bar.getBoundingClientRect().height) + "px");
      document.documentElement.style.setProperty("--gyst-header-clearance", Math.ceil(header.getBoundingClientRect().height) + "px");
      document.documentElement.style.setProperty("--gyst-nav-clearance", (window.matchMedia("(min-width: 1024px)").matches ? 0 : Math.ceil(nav.getBoundingClientRect().height)) + "px");
    });
    observer.observe(header);
    observer.observe(nav);
    if (bar) observer.observe(bar);
  }

  // §L check-off: animate on the current page, then submit the same form.
  function motionMs(name, fallback) {
    var v = getComputedStyle(document.documentElement).getPropertyValue(name).trim(), n = parseFloat(v);
    return isNaN(n) ? fallback : (/ms$/.test(v) ? n : n * 1000);
  }

  function easeProgress(form) {
    var list = form.closest(".today-checklist");
    if (!list || !/^\/tasks\/\d+\/complete$/.test(form.getAttribute("action"))) return;
    var bar = list.querySelector(".gyst-progress");
    if (!bar) return;
    var d = +list.dataset.done, t = d + (+list.dataset.pending) + (+list.dataset.skipped);
    if (!t) return;
    var from = +bar.value, to = Math.floor((d + 1) * 100 / t), dur = motionMs("--vn-base", 240), t0 = performance.now();
    (function f(now) {
      var k = Math.min(1, (now - t0) / dur);
      bar.value = from + (to - from) * (1 - Math.pow(1 - k, 3));
      if (k < 1) requestAnimationFrame(f);
    })(t0);
  }

  function initCheckOff() {
    document.addEventListener("submit", function (event) {
      var form = event.target;
      // Already on its way: a second toggle during the animation must not post again.
      if (form.dataset.completing) { event.preventDefault(); return; }
      var box = form.querySelector(".today-task-check > input[type=checkbox], .project-task-check > input[type=checkbox], .task-check > input[type=checkbox]");
      if (!box || !box.checked || !/\/complete$/.test(form.getAttribute("action") || "")) return;
      if (reducedMotion()) return;
      event.preventDefault();
      form.dataset.completing = "1";
      // Schedule the real submit first so a failure in the animation can't lose it.
      setTimeout(function () { HTMLFormElement.prototype.submit.call(form); }, motionMs("--vn-base", 240) + 40);
      var row = form.closest("li, .now-action");
      if (row) row.classList.add("is-completing");
      try { easeProgress(form); } catch (_) {}
    }, true);
    // Back/forward cache restores the page mid-state; undo it.
    window.addEventListener("pageshow", function (e) {
      if (!e.persisted) return;
      document.querySelectorAll("form[data-completing]").forEach(function (f) {
        delete f.dataset.completing;
        var b = f.querySelector("input[type=checkbox]");
        if (b) b.checked = false;
        var r = f.closest("li, .now-action");
        if (r) r.classList.remove("is-completing");
      });
    });
  }

  // Pages about "today" ([data-day-page="YYYY-MM-DD"], e.g. Health Today)
  // reload when the app's day has changed while the PWA sat in the
  // background, so the water bottle and the day's numbers reset at midnight
  // without a manual refresh (#78). The server sends the instant its day ends
  // (data-day-ends, from GYST's pinned zone data), so the device's own zone
  // rules, which may be stale, never decide the day (#193). Without it, the
  // day is read in the app timezone (data-day-tz) by the browser.
  function initDayReload() {
    var page = document.querySelector("[data-day-page]");
    if (!page) return;
    // One-off notices (?water=added&wfrom=...) belong to the tap that caused
    // them; drop them from the address so a refresh or the day reload
    // doesn't replay the message and the animation.
    try {
      var u = new URL(location.href);
      if (u.searchParams.has("water") || u.searchParams.has("wfrom")) {
        u.searchParams.delete("water");
        u.searchParams.delete("wfrom");
        history.replaceState(history.state, "", u.pathname + u.search + u.hash);
      }
    } catch (_) {}
    var day = page.getAttribute("data-day-page"), tz = page.getAttribute("data-day-tz");
    var ends = Date.parse(page.getAttribute("data-day-ends") || "");
    var loaded = new Date().toDateString();
    function appDay() {
      if (!day || !tz) return null;
      try {
        var p = {};
        new Intl.DateTimeFormat("en-US", { timeZone: tz, year: "numeric", month: "2-digit", day: "2-digit" })
          .formatToParts(new Date()).forEach(function (x) { p[x.type] = x.value; });
        return p.year + "-" + p.month + "-" + p.day;
      } catch (_) { return null; }
    }
    function changed() {
      if (!isNaN(ends)) return Date.now() >= ends;
      var d = appDay();
      return d ? d !== day : new Date().toDateString() !== loaded;
    }

    // GYST-248 c25: a reload must never throw away typed text. An open sheet or
    // dialog, or a field the person has changed, keeps the page and its values;
    // the notice below tells them instead.
    function hasDraft() {
      if (document.querySelector("dialog[open]")) return true;
      var fields = document.querySelectorAll("input, textarea");
      for (var i = 0; i < fields.length; i++) {
        var f = fields[i], type = (f.type || "text").toLowerCase();
        if (type === "hidden" || type === "checkbox" || type === "radio" || type === "submit" || type === "button") continue;
        if (f.closest && f.closest("dialog:not([open])")) continue;
        if (f.value && f.value !== f.defaultValue) return true;
      }
      return false;
    }
    var notice = null;
    function showNotice() {
      if (notice || !document.createElement || !document.body) return;
      notice = document.createElement("div");
      notice.className = "lifeops-toast day-notice is-visible";
      notice.setAttribute("role", "status");
      var text = document.createElement("span");
      text.textContent = "A new day has started. Finish what you are typing, then refresh.";
      var btn = document.createElement("button");
      btn.type = "button";
      btn.className = "btn sm";
      btn.textContent = "Refresh";
      btn.addEventListener("click", function () { location.reload(); });
      notice.appendChild(text);
      notice.appendChild(btn);
      document.body.appendChild(notice);
    }
    // True when the day has rolled over and the page must not write: it
    // reloads when nothing is being typed, otherwise it shows the notice.
    function rollover() {
      if (!changed()) return false;
      if (hasDraft()) showNotice(); else location.reload();
      return true;
    }
    // c21: also before a covered action submits, so a tap in the instant
    // before the timer fires cannot save to the old day. Only forms that carry
    // the rendered day's occurrence or log date are current-day actions;
    // deliberately dated forms are left alone (c26). The server guard remains
    // the backstop.
    function guardSubmit(event) {
      var form = event.target;
      if (!form || !form.querySelector) return;
      // The marker is not always a wrapper (Tasks carries it on an empty node), so
      // "on this page" means inside the main region or the launcher.
      if (!form.closest || !form.closest("main, [data-day-page], [data-command-palette]")) return;
      if (!form.querySelector('input[name="occurrence_date"], input[name="log_date"]')) return;
      if (!rollover()) return;
      event.preventDefault();
      if (event.stopImmediatePropagation) event.stopImmediatePropagation();
    }
    // Exposed for charts.js, whose tracker taps are fetches, not form submits.
    window.GystDay = { stale: rollover };

    var timer = 0;
    // c21: a page left in the foreground rolls over at the server's instant
    // without waiting for a visibility change. setTimeout caps near 24.8 days.
    function arm() {
      clearTimeout(timer);
      if (isNaN(ends) || document.visibilityState !== "visible") return;
      var wait = ends - Date.now();
      if (wait <= 0) return;
      timer = setTimeout(function () { check(); arm(); }, Math.min(wait + 250, 2147483647));
    }
    function check() {
      if (document.visibilityState === "visible") rollover();
    }
    document.addEventListener("visibilitychange", function () { check(); arm(); });
    window.addEventListener("pageshow", function (e) { if (e.persisted) { check(); arm(); } });
    document.addEventListener("submit", guardSubmit, true);
    // Only on the server's instant: the browser-zone fallback may disagree with
    // the server's day by itself and would reload the fresh page in a loop.
    if (!isNaN(ends)) check();
    arm();
  }

  // GYST-248 c28: a form post refused for a stale day comes back with
  // ?stale=day. The fresh page says so and drops the marker from the address,
  // so a later refresh does not repeat the message.
  function initStaleNotice() {
    var u;
    try { u = new URL(location.href); } catch (_) { return; }
    if (u.searchParams.get("stale") !== "day") return;
    try {
      u.searchParams.delete("stale");
      history.replaceState(history.state, "", u.pathname + u.search + u.hash);
    } catch (_) {}
    if (!document.createElement || !document.body) return;
    var el = document.createElement("div");
    el.className = "lifeops-toast day-notice is-visible";
    el.setAttribute("role", "status");
    el.textContent = "The day changed, so nothing was saved. This page is up to date; try again.";
    document.body.appendChild(el);
  }

  // Offline banner (VN-022, 13 §17): shown while the browser reports offline,
  // hidden again on the online event, without a reload.
  function initOfflineBanner() {
    var banner = document.querySelector("[data-gyst-offline]");
    if (!banner) return;
    // GYST-346: navigator.onLine is only "no network interface"; it reads false on some reachable setups
    // (VPN, LAN-only), which showed this banner on a working page. It now shows only when the server
    // itself cannot be reached.
    var probe = 0;
    function sync() {
      var mine = ++probe;
      if (navigator.onLine !== false) { banner.hidden = true; return; }
      // GYST-350: a hung server must not keep the banner hidden until the browser's own long fetch timeout;
      // no answer in 3 s, or a network error, counts as unreachable; any HTTP answer (even 5xx) means reachable.
      var done = false;
      function settle(up) { if (done) return; done = true; if (mine === probe) banner.hidden = up; }
      var ctl = typeof AbortController === "function" ? new AbortController() : null;
      setTimeout(function () { settle(false); if (ctl) ctl.abort(); }, 3000);
      fetch("/healthz", ctl ? {cache: "no-store", signal: ctl.signal} : {cache: "no-store"}).then(
        function () { settle(true); },
        function () { settle(false); });
    }
    window.addEventListener("online", sync);
    window.addEventListener("offline", sync);
    window.addEventListener("pageshow", sync);
    sync();
  }

  function init() {
    document.querySelectorAll("[data-map-v2]").forEach(function (m) { initMap(m); });
    initDayReload();
    initStaleNotice();
    initMisc();
    initDeviceAlerts();
    initShellClearance();
    initCheckOff();
    initOfflineBanner();
  }

  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", init);
  else init();
})();
