// Pure maths of the food camera review (Issue #211, GYST-179). No DOM, so the
// same file runs in the browser (window.FoodCameraMath) and under node, where a
// Go test checks it against internal/handlers/testdata/camera_rounding.json.
// The server rounds grams to 0.1 and recomputes a database food's nutrition; this
// is the script's side of that contract, and the table is what keeps them equal.
(function (root) {
  'use strict';
  // num shows a value to 0.1 (what the review fields and the server both use).
  function num(v) {
    return v == null || !isFinite(v) ? '' : String(Math.round(v * 10) / 10);
  }
  // num2 shows servings to 0.01, what the server stores for a serving row (GYST-181).
  function num2(v) {
    return v == null || !isFinite(v) ? '' : String(Math.round(v * 100) / 100);
  }
  // servingMacro is a My food's nutrient at `s` servings: per serving x servings to
  // 0.1, the server's own order (services.CameraScale with grams = servings, per = 1).
  function servingMacro(per, s) {
    return per == null || !(s > 0) ? '' : num(per * s);
  }
  // spokenServing is the sentence after a servings change: "Protein bar: 1.5 servings, 300 kcal".
  function spokenServing(name, s, kcal) {
    if (!(s > 0)) return '';
    var has = kcal != null && !isNaN(kcal);
    return name + ': ' + num2(s) + (s === 1 ? ' serving' : ' servings') + (has ? ', ' + num(kcal) + ' kcal' : '');
  }
  // prefill is the nutrient shown for a food with `per` per 100 g at the grams
  // as typed (not rounded). Same operation order as the Go side: (per*g)/100.
  function prefill(per, g) {
    return per == null ? '' : num(per * g / 100);
  }
  // prefillEst is the nutrient shown for an AI estimate that holds `v` for
  // `estG` grams, at the grams `g` as typed. Same operation order as the Go
  // side (services.CameraScale): (v*g)/estG, then to 0.1. GYST-180/GYST-192:
  // the server compares what the form posts with its own figure to the last
  // digit, so this must not be rewritten as v * (g / estG).
  function prefillEst(v, estG, g) {
    return v == null || !(estG > 0) || !(g > 0) ? '' : num(v * g / estG);
  }
  // followAI is what the fields still showing the AI estimate (aiKeys) show at
  // the grams `g`: the scaled estimate, or blank when the grams are cleared or 0,
  // so an AI number is never left standing as if the owner had typed it. Fields
  // the owner typed (not in aiKeys) are not in the result and are left alone.
  function followAI(aiKeys, aiEst, estG, g) {
    var out = {};
    for (var k in aiKeys) if (aiKeys[k] && aiEst && aiEst[k] != null) out[k] = prefillEst(aiEst[k], estG, g);
    return out;
  }
  // estimateHolds is the server's "still the AI's estimate" rule for a typed
  // field: the number typed (as a number, so 350 and 350.0 agree) equals the
  // estimate scaled to the grams and rounded to 0.1, within 1e-6 like
  // services.nutrientsEqual.
  function estimateHolds(text, v, estG, g) {
    var typed = parseAmount(text);
    if (v == null || !(estG > 0) || !(g > 0) || isNaN(typed)) return false;
    return Math.abs(typed - Math.round(v * g / estG * 10) / 10) <= 1e-6;
  }
  // whole is a calorie figure as the server prints it (formatThousands):
  // rounded to a whole number with thousands commas.
  function whole(v) {
    var r = Math.round(v);
    if (r === 0) r = 0; // never "-0"
    var s = String(Math.abs(r)).replace(/\B(?=(\d{3})+(?!\d))/g, ',');
    return r < 0 ? '\u2212' + s : s;
  }
  // estimateNote labels the review's meal. A null kcal leaves the kcal clause out.
  function estimateNote(items, kcal) {
    if (!(items > 0)) return '';
    var n = 'Meal includes AI estimates: ' + items + (items === 1 ? ' item' : ' items');
    if (kcal != null) n += ', about ' + whole(kcal) + ' kcal';
    return n;
  }
  // spokenFood is the sentence the live region speaks after a grams change:
  // "Rice: 150 grams, 195 kcal, AI estimate". GYST-180: kcal still showing the
  // AI's figure (aiKcal) is said to be an estimate, as the written chip and the
  // meal total do, so a screen reader user never hears an AI number as measured;
  // a food-list or typed kcal gets no label. No grams: nothing to say ('').
  function spokenFood(name, g, kcal, aiKcal) {
    if (!(g > 0)) return '';
    var has = kcal != null && !isNaN(kcal);
    return name + ': ' + num(g) + ' grams' + (has ? ', ' + num(kcal) + ' kcal' + (aiKcal ? ', AI estimate' : '') : '');
  }
  // parseAmount reads a typed amount: digits with an optional decimal part,
  // comma or point. NaN for anything else (including blank).
  function parseAmount(v) {
    var s = String(v).trim().replace(',', '.');
    return /^\d+(\.\d+)?$/.test(s) ? parseFloat(s) : NaN;
  }
  // typedRatio is the per-gram ratio of a nutrient the owner typed, or null
  // when there are no grams yet or the text is not a valid amount.
  function typedRatio(text, g) {
    var v = parseAmount(text);
    return g > 0 && v >= 0 ? v / g : null;
  }
  // captureRatios adds a ratio for each field that has a typed value but none
  // yet (nutrients entered before the grams), using the grams as they are now,
  // i.e. before a stepper or the portion slider changes them. Existing ratios
  // are kept. GYST-179: never done on each keystroke of the grams, which would
  // fix the ratio at "1" of "150".
  function captureRatios(ratio, texts, g) {
    var out = {}, k;
    for (k in ratio) out[k] = ratio[k];
    if (!(g > 0)) return out;
    for (k in texts) {
      if (out[k] == null) { var r = typedRatio(texts[k], g); if (r != null) out[k] = r; }
    }
    return out;
  }
  // followValues is what the ratio fields show at these grams, only for
  // fields that have a ratio: a field without one is left as the owner typed it.
  function followValues(ratio, g) {
    var out = {};
    if (!(g > 0)) return out;
    for (var k in ratio) if (ratio[k] != null) out[k] = num(ratio[k] * g);
    return out;
  }
  // showTyped is what a field the owner typed shows for a value: the same
  // 0.1 rounding as num, except that a small positive value keeps two
  // significant digits in plain decimal (0.028, never "0" and never an
  // exponent), so a typed 0.04 g is not turned into 0 by the portion (GYST-193).
  // Zero stays "0" and missing stays blank, so NULL and 0 remain different.
  function showTyped(v) {
    if (v == null || !isFinite(v)) return '';
    if (v === 0 || v >= 0.1) return num(v);
    if (!(v > 0)) return num(v);
    var s = v.toFixed(1 - Math.floor(Math.log10(v)));
    return s.indexOf('.') >= 0 ? s.replace(/0+$/, '').replace(/\.$/, '') : s;
  }
  // followTyped is what the typed (ratio) fields show at grams `g`. A field
  // whose grams equal the grams it was typed at shows the owner's own text
  // again (anchors[k] = {text, g}), so moving the portion away and back never
  // rewrites 1.25 as 1.3 or 0.04 as 0 (GYST-193). Other grams: ratio * g.
  function followTyped(ratio, anchors, g) {
    var out = {};
    if (!(g > 0)) return out;
    for (var k in ratio) {
      if (ratio[k] == null) continue;
      var a = anchors && anchors[k];
      out[k] = a && num(a.g) === num(g) ? a.text : showTyped(ratio[k] * g);
    }
    return out;
  }
  // latest hands out request ids so only the newest answer is used; invalidate
  // drops every answer still in flight.
  function latest() {
    var n = 0;
    return {next: function () { return ++n; }, invalidate: function () { n++; }, isCurrent: function (id) { return id === n; }};
  }
  var api = {num: num, num2: num2, servingMacro: servingMacro, spokenServing: spokenServing, prefill: prefill, prefillEst: prefillEst, followAI: followAI, estimateHolds: estimateHolds, whole: whole, estimateNote: estimateNote, spokenFood: spokenFood, parseAmount: parseAmount, typedRatio: typedRatio, captureRatios: captureRatios, followValues: followValues, showTyped: showTyped, followTyped: followTyped, latest: latest};
  if (typeof module !== 'undefined' && module.exports) module.exports = api;
  else root.FoodCameraMath = api;
})(typeof self !== 'undefined' ? self : this);
