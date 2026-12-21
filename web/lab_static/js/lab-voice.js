// VX-1 voice lab (GYST-293, parent GYST-272). On-device speech recognition with
// vosk-browser, to measure on an iPhone whether a wake word ("Secretary" or
// "Lazy") and short commands are good enough to build on. Nothing leaves the
// phone and nothing is kept: this script makes no request of its own (the model
// is read by vosk's worker from this origin), uses no web storage, and shows
// text only through textContent. Results are plain text that Jay copies.
// A test (lab_voice_test.go) pins those rules.
(function () {
  'use strict';
  var MODEL_URL = '/static/lab/vosk/vosk-model-small-en-us-0.15.tar.gz';
  // Where vosk keeps the downloaded model (emscripten IDBFS database named
  // after its mount point); the T4 "Delete downloaded model" button removes it.
  var MODEL_DB = '/vosk';
  var WAKE_WORDS = ['secretary', 'lazy'];
  var TRIES = 20;
  var ROOM_MS = 30 * 60 * 1000;
  var HOLD_MS = 30 * 60 * 1000;
  // Fictional command sentences: no names, no health values, no mail.
  var COMMANDS = [
    'add milk to the shopping list',
    'what is next on my calendar',
    'remind me to water the plants tomorrow',
    'show me the tasks due today',
    'start a ten minute timer',
    'open the weekly plan',
    'mark the garden task as done',
    'what is the weather like this afternoon',
    'read my reminders for tonight',
    'move the dentist visit to friday'
  ];
  var S = window.LabVoiceScore;
  var out = document.getElementById('lab-results');
  var lines = [];
  var model = null;
  var session = null; // the one running listener

  function el(id) { return document.getElementById(id); }
  function stamp() { return new Date().toISOString().slice(11, 19); }
  function say(text) {
    lines.push(stamp() + ' ' + text);
    out.textContent = lines.join('\n');
    out.scrollTop = out.scrollHeight;
  }
  function setText(id, text) { el(id).textContent = text; }
  function fail(where, err) { say(where + ' failed: ' + (err && err.name ? err.name + ': ' : '') + (err && err.message ? err.message : String(err))); }

  // ---- model -------------------------------------------------------------
  function loadModel() {
    var t0 = performance.now();
    if (!window.Vosk) return Promise.reject(new Error('vosk.js did not load'));
    return window.Vosk.createModel(MODEL_URL).then(function (m) {
      model = m;
      return Math.round(performance.now() - t0);
    });
  }
  function ensureModel() {
    if (model) return Promise.resolve(0);
    say('loading model...');
    return loadModel().then(function (ms) { say('model ready in ' + ms + ' ms'); return ms; });
  }
  function dropModel() {
    if (model) { try { model.terminate(); } catch (e) { /* already gone */ } }
    model = null;
  }

  // ---- listening ---------------------------------------------------------
  // listen starts the microphone and one recognizer. opts.grammar is a JSON
  // list of words or null for the whole model; opts.onResult gets final text;
  // opts.onPartial gets partial text; opts.onFrame counts audio blocks.
  function listen(opts) {
    if (session) return Promise.reject(new Error('already listening'));
    var s = { frames: 0, startedAt: performance.now(), firstPartialMs: null, stream: null, ctx: null, node: null, source: null, rec: null };
    session = s;
    return ensureModel().then(function () {
      return navigator.mediaDevices.getUserMedia({ video: false, audio: { echoCancellation: true, noiseSuppression: true, channelCount: 1 } });
    }).then(function (stream) {
      s.stream = stream;
      s.startedAt = performance.now();
      var track = stream.getAudioTracks()[0];
      if (track) {
        track.addEventListener('ended', function () { say('mic track ended'); });
        track.addEventListener('mute', function () { say('mic track muted'); });
        track.addEventListener('unmute', function () { say('mic track unmuted'); });
      }
      var Ctx = window.AudioContext || window.webkitAudioContext;
      s.ctx = new Ctx();
      s.rec = opts.grammar ? new model.KaldiRecognizer(s.ctx.sampleRate, opts.grammar) : new model.KaldiRecognizer(s.ctx.sampleRate);
      s.rec.on('result', function (m) { if (opts.onResult) opts.onResult((m.result && m.result.text) || ''); });
      s.rec.on('partialresult', function (m) {
        if (s.firstPartialMs === null && m.result && m.result.partial) {
          s.firstPartialMs = Math.round(performance.now() - s.startedAt);
          if (opts.onFirstPartial) opts.onFirstPartial(s.firstPartialMs);
        }
        if (opts.onPartial) opts.onPartial((m.result && m.result.partial) || '');
      });
      s.node = s.ctx.createScriptProcessor(4096, 1, 1);
      s.node.onaudioprocess = function (ev) {
        s.frames++;
        if (opts.onFrame) opts.onFrame();
        try { s.rec.acceptWaveform(ev.inputBuffer); } catch (err) { fail('acceptWaveform', err); }
      };
      s.source = s.ctx.createMediaStreamSource(stream);
      s.source.connect(s.node);
      // Safari only runs a script processor that reaches the destination; the
      // node writes no output, so nothing is played.
      s.node.connect(s.ctx.destination);
      return s;
    }).catch(function (err) {
      stopSession();
      throw err;
    });
  }
  function stopSession() {
    var s = session;
    session = null;
    if (!s) return null;
    try { if (s.source) s.source.disconnect(); } catch (e) { /* ignore */ }
    try { if (s.node) { s.node.onaudioprocess = null; s.node.disconnect(); } } catch (e) { /* ignore */ }
    try { if (s.rec) s.rec.remove(); } catch (e) { /* ignore */ }
    try { if (s.stream) s.stream.getTracks().forEach(function (t) { t.stop(); }); } catch (e) { /* ignore */ }
    try { if (s.ctx) s.ctx.close(); } catch (e) { /* ignore */ }
    return s;
  }
  var GRAMMAR = JSON.stringify(WAKE_WORDS.concat(['[unk]']));

  // ---- T1: microphone prompt ---------------------------------------------
  function permissionState() {
    if (!navigator.permissions || !navigator.permissions.query) return Promise.resolve('not reported');
    return navigator.permissions.query({ name: 'microphone' }).then(function (p) { return p.state; }, function () { return 'not reported'; });
  }
  function standalone() {
    return (window.navigator.standalone === true || (window.matchMedia && window.matchMedia('(display-mode: standalone)').matches)) ? 'Home Screen app' : 'browser tab';
  }
  el('t1-ask').addEventListener('click', function () {
    permissionState().then(function (before) {
      say('T1 ' + standalone() + ' | permission before: ' + before + ' | ' + navigator.userAgent);
      return navigator.mediaDevices.getUserMedia({ audio: true }).then(function (stream) {
        stream.getTracks().forEach(function (t) { t.stop(); });
        return permissionState().then(function (after) { say('T1 granted | permission after: ' + after); });
      });
    }).catch(function (err) { fail('T1 microphone request', err); });
  });

  // ---- T2: wake words ----------------------------------------------------
  var tries = { secretary: { n: 0, hits: 0 }, lazy: { n: 0, hits: 0 } };
  function showTries() {
    WAKE_WORDS.forEach(function (w) {
      setText('t2-' + w + '-count', w + ': ' + tries[w].hits + ' heard in ' + tries[w].n + ' tries (aim ' + TRIES + ')');
    });
  }
  function startTries(word) {
    listen({
      grammar: GRAMMAR,
      onResult: function (text) {
        if (!text) return;
        tries[word].n++;
        var hit = S.wakeHit(text, word);
        if (hit) tries[word].hits++;
        say('T2 ' + word + ' try ' + tries[word].n + ': "' + text + '" ' + (hit ? 'HIT' : 'miss'));
        showTries();
      }
    }).then(function () { say('T2 listening for ' + word + ': say it ' + TRIES + ' times, pausing between'); })
      .catch(function (err) { fail('T2 ' + word, err); });
  }
  WAKE_WORDS.forEach(function (w) {
    el('t2-' + w + '-start').addEventListener('click', function () { startTries(w); });
  });
  el('t2-stop').addEventListener('click', function () {
    if (stopSession()) say('T2 stopped. ' + WAKE_WORDS.map(function (w) { return w + ' ' + tries[w].hits + '/' + tries[w].n; }).join(', '));
  });
  el('t2-reset').addEventListener('click', function () {
    tries = { secretary: { n: 0, hits: 0 }, lazy: { n: 0, hits: 0 } };
    showTries();
    say('T2 counters reset');
  });

  var room = { timer: null, falseWakes: 0, startedAt: 0 };
  function stopRoom(why) {
    if (!room.timer) return;
    clearInterval(room.timer);
    room.timer = null;
    stopSession();
    var mins = ((performance.now() - room.startedAt) / 60000).toFixed(1);
    say('T2 room listen ended (' + why + ') after ' + mins + ' min: ' + room.falseWakes + ' false wakes; battery start ' + (el('t2-batt-start').value || '?') + '%, end ' + (el('t2-batt-end').value || '?') + '%');
  }
  el('t2-room-start').addEventListener('click', function () {
    if (room.timer) return;
    room.falseWakes = 0;
    listen({
      grammar: GRAMMAR,
      onResult: function (text) {
        WAKE_WORDS.forEach(function (w) {
          if (S.wakeHit(text, w)) {
            room.falseWakes++;
            say('T2 room: false wake "' + w + '" at ' + ((performance.now() - room.startedAt) / 60000).toFixed(1) + ' min');
          }
        });
        setText('t2-room-count', 'false wakes: ' + room.falseWakes);
      }
    }).then(function () {
      room.startedAt = performance.now();
      room.timer = setInterval(function () {
        var left = ROOM_MS - (performance.now() - room.startedAt);
        if (left <= 0) { stopRoom('30 minutes'); return; }
        setText('t2-room-left', Math.ceil(left / 60000) + ' min left');
      }, 1000);
      say('T2 room listen started (30 min). Keep the room quiet or with normal talk, no wake words on purpose.');
    }).catch(function (err) { fail('T2 room listen', err); });
  });
  el('t2-room-stop').addEventListener('click', function () { stopRoom('stopped by you'); });

  var cmdIndex = 0;
  var cmdErrors = 0;
  var cmdWords = 0;
  function showCommand() {
    setText('t2-cmd-text', cmdIndex < COMMANDS.length ? (cmdIndex + 1) + ' of ' + COMMANDS.length + ': "' + COMMANDS[cmdIndex] + '"' : 'All ' + COMMANDS.length + ' done');
  }
  el('t2-cmd-listen').addEventListener('click', function () {
    if (cmdIndex >= COMMANDS.length || session) return;
    var ref = COMMANDS[cmdIndex];
    listen({
      onPartial: function (text) { setText('t2-cmd-live', text); },
      onResult: function (text) {
        if (!text) return;
        stopSession();
        var e = S.errors(ref, text);
        var n = S.words(ref).length;
        cmdErrors += e;
        cmdWords += n;
        say('T2 command ' + (cmdIndex + 1) + ': said "' + text + '" for "' + ref + '": ' + e + ' word errors of ' + n + ' (' + S.percent(S.wer(ref, text)) + ')');
        cmdIndex++;
        showCommand();
        if (cmdIndex === COMMANDS.length) say('T2 commands: ' + cmdErrors + ' word errors in ' + cmdWords + ' words (' + S.percent(cmdErrors / cmdWords) + ')');
      }
    }).then(function () { say('T2 command ' + (cmdIndex + 1) + ': read it aloud now'); })
      .catch(function (err) { fail('T2 command', err); });
  });
  el('t2-cmd-skip').addEventListener('click', function () {
    stopSession();
    if (cmdIndex < COMMANDS.length) { say('T2 command ' + (cmdIndex + 1) + ': skipped'); cmdIndex++; showCommand(); }
  });
  el('t2-cmd-restart').addEventListener('click', function () {
    stopSession();
    cmdIndex = 0; cmdErrors = 0; cmdWords = 0;
    showCommand();
    say('T2 commands restarted');
  });

  // ---- T3: staying alive -------------------------------------------------
  var hold = { timer: null, lock: null, startedAt: 0, frames: 0, lastFrames: 0 };
  function stopHold(why) {
    if (!hold.timer) return;
    clearInterval(hold.timer);
    hold.timer = null;
    if (hold.lock) { try { hold.lock.release(); } catch (e) { /* ignore */ } hold.lock = null; }
    stopSession();
    say('T3 ended (' + why + ') after ' + ((performance.now() - hold.startedAt) / 60000).toFixed(1) + ' min');
  }
  el('t3-start').addEventListener('click', function () {
    if (hold.timer) return;
    hold.frames = 0; hold.lastFrames = 0;
    listen({ onFrame: function () { hold.frames++; } }).then(function () {
      hold.startedAt = performance.now();
      if (navigator.wakeLock && navigator.wakeLock.request) {
        navigator.wakeLock.request('screen').then(function (lock) {
          hold.lock = lock;
          say('T3 wake lock held');
          lock.addEventListener('release', function () { say('T3 wake lock released'); });
        }, function (err) { fail('T3 wake lock', err); });
      } else {
        say('T3 wake lock not available on this device');
      }
      hold.timer = setInterval(function () {
        var elapsed = performance.now() - hold.startedAt;
        var s = session;
        var tracks = s && s.stream ? s.stream.getAudioTracks() : [];
        say('T3 ' + Math.round(elapsed / 60000) + ' min: ' + (hold.frames - hold.lastFrames) + ' audio blocks in the last minute, mic ' + (tracks[0] ? tracks[0].readyState : 'none') + ', context ' + (s && s.ctx ? s.ctx.state : 'none'));
        hold.lastFrames = hold.frames;
        if (elapsed >= HOLD_MS) stopHold('30 minutes');
      }, 60000);
      say('T3 started (30 min). Now lock the phone, switch apps, come back; this log records each step.');
    }).catch(function (err) { fail('T3', err); });
  });
  el('t3-stop').addEventListener('click', function () { stopHold('stopped by you'); });
  document.addEventListener('visibilitychange', function () {
    if (!hold.timer) return;
    var s = session;
    var tracks = s && s.stream ? s.stream.getAudioTracks() : [];
    say('T3 page ' + document.visibilityState + ' | mic ' + (tracks[0] ? tracks[0].readyState : 'none') + ' | context ' + (s && s.ctx ? s.ctx.state : 'none'));
    if (document.visibilityState === 'visible' && hold.lock === null && navigator.wakeLock && navigator.wakeLock.request) {
      navigator.wakeLock.request('screen').then(function (lock) { hold.lock = lock; say('T3 wake lock held again'); }, function (err) { fail('T3 wake lock again', err); });
    }
  });
  window.addEventListener('pagehide', function () { if (hold.timer) say('T3 pagehide'); });
  window.addEventListener('pageshow', function () { if (hold.timer) say('T3 pageshow'); });

  // ---- T4: model load times ----------------------------------------------
  el('t4-load').addEventListener('click', function () {
    stopSession();
    dropModel();
    var label = el('t4-kind').value;
    say('T4 ' + label + ': loading model...');
    loadModel().then(function (ms) {
      say('T4 ' + label + ': model ready in ' + ms + ' ms');
      return listen({
        grammar: GRAMMAR,
        onFirstPartial: function (ms2) { say('T4 ' + label + ': first partial result ' + ms2 + ' ms after the microphone started'); stopSession(); }
      });
    }).then(function () { say('T4 ' + label + ': say a few words now'); })
      .catch(function (err) { fail('T4 ' + label, err); });
  });
  el('t4-delete').addEventListener('click', function () {
    stopSession();
    dropModel();
    var req = indexedDB.deleteDatabase(MODEL_DB);
    req.onsuccess = function () { say('T4 downloaded model deleted from this device (next load is cold)'); };
    req.onerror = function () { say('T4 delete failed'); };
    req.onblocked = function () { say('T4 delete blocked: close other tabs of this page'); };
  });

  // ---- results -----------------------------------------------------------
  el('lab-copy').addEventListener('click', function () {
    var text = lines.join('\n');
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function () { say('results copied'); }, function (err) { fail('copy', err); });
    } else {
      var range = document.createRange();
      range.selectNodeContents(out);
      var sel = window.getSelection();
      sel.removeAllRanges();
      sel.addRange(range);
      say('select and copy the results by hand');
    }
  });
  el('lab-clear').addEventListener('click', function () { lines = []; out.textContent = ''; });

  showTries();
  showCommand();
  say('VX-1 voice lab ready. Pick a test below.');
})();
