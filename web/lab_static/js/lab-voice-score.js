// Pure scoring of the VX-1 voice lab (GYST-293). No DOM and no network, so the
// same file runs in the browser (window.LabVoiceScore) and under node, where a
// Go test checks it against internal/handlers/testdata/lab_voice_score.json.
(function (root) {
  'use strict';
  // words lowercases and splits on anything that is not a letter, digit or
  // apostrophe, so case and punctuation never count as an error.
  function words(text) {
    return String(text == null ? '' : text).toLowerCase().replace(/[^a-z0-9'\s]+/g, ' ').split(/\s+/).filter(Boolean);
  }
  // errors is the word edit distance (substitutions, insertions, deletions).
  function errors(ref, hyp) {
    var a = words(ref), b = words(hyp);
    var prev = [], i, j;
    for (j = 0; j <= b.length; j++) prev[j] = j;
    for (i = 1; i <= a.length; i++) {
      var cur = [i];
      for (j = 1; j <= b.length; j++) {
        cur[j] = Math.min(prev[j] + 1, cur[j - 1] + 1, prev[j - 1] + (a[i - 1] === b[j - 1] ? 0 : 1));
      }
      prev = cur;
    }
    return prev[b.length];
  }
  // wer is errors divided by the reference length; an empty reference has no rate.
  function wer(ref, hyp) {
    var n = words(ref).length;
    return n === 0 ? null : errors(ref, hyp) / n;
  }
  // wakeHit is true when the recognised text holds the wake word as a whole
  // word. "[unk]" (the grammar's out-of-list answer) and empty text are misses.
  function wakeHit(text, word) {
    var w = String(word).toLowerCase();
    return words(text).indexOf(w) !== -1;
  }
  // percent shows a rate as a whole percent, or a dash when it has none.
  function percent(rate) {
    return rate == null ? '-' : Math.round(rate * 100) + '%';
  }
  var api = {words: words, errors: errors, wer: wer, wakeHit: wakeHit, percent: percent};
  if (typeof module !== 'undefined' && module.exports) module.exports = api;
  else root.LabVoiceScore = api;
})(typeof self !== 'undefined' ? self : this);
