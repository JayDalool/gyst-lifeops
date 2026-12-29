// My foods form (GYST-181): the "Use 30 g" button fills the serving weight field
// with the number the server found in the serving text. It only fills the field;
// nothing is saved until Save, and the button is hidden until this script runs.
(function () {
  'use strict';
  var btn = document.getElementById('food-use-guess');
  var field = document.getElementById('food-serving-grams');
  if (!btn || !field) return;
  btn.hidden = false;
  btn.addEventListener('click', function () {
    field.value = btn.getAttribute('data-grams') || '';
    btn.hidden = true;
    field.focus();
  });
})();
