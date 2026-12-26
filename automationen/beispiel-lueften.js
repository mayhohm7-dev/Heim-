// Titel: Beispiel: Ans Lüften erinnern
// Ablauf: Fällt das Bad bei offenem Fenster unter 18 Grad, kommt eine Nachricht, das Fenster zu schließen.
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
