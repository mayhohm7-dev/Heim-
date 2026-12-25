// Beispiel: erinnert ans Schließen, wenn das Bad beim Lüften unter 18 Grad fällt.
// Raumname anpassen, dann einschalten.
var gemeldet = false;
alle(1, function () {
  var bad = raum("Bad");
  if (bad.fensterOffen && bad.ist !== null && bad.ist < 18) {
    if (!gemeldet) melde("Bad hat nur noch " + bad.ist + " Grad, Fenster bitte schließen");
    gemeldet = true;
  } else if (!bad.fensterOffen) {
    gemeldet = false;
  }
});
