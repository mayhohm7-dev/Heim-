# Heim

Heizungssteuerung und offene Hausautomation für die CCU3 mit OpenCCU. Ein einzelnes Programm ohne Abhängigkeiten, bedient im Browser unter `http://<ccu>/addons/heim/`.

Funk und Anlernen bleiben Sache der CCU. Heim ersetzt Logik und Bedienung: Zeitpläne, Fenster, Abwesenheit, Urlaub, Verlauf, Warnungen und eigene Regeln, beschrieben in einem Satz oder geschrieben in JavaScript. Für Regeln aus Text braucht Heim einen Claude-API-Schlüssel, der in der Oberfläche eingetragen wird und nur auf der CCU liegt.

## Neuen Code veröffentlichen

Auf `main` pushen, mehr nicht.

1. GitHub testet, baut und stellt die Version bereit (`.github/workflows/veroeffentlichen.yml`).
2. Die CCU3 fragt alle 10 Minuten nach, prüft die Prüfsumme und macht einen Selbsttest.
3. Die neue Version hat 3 Minuten Probezeit. Startet sie nicht oder bleibt sie hängen, läuft wieder die alte, und die fehlerhafte wird gesperrt.

`addon/start.sh`, `addon/heim` und `addon/lighttpd.conf` kommen nur mit der Zusatzsoftware auf die CCU, nicht mit dem Selbstupdate. Nach Änderungen daran `heim-addon.tar.gz` einmal in der CCU-Oberfläche installieren.

## Erste Installation

1. OpenCCU auf der CCU3 installieren, vorher ein Backup ziehen.
2. `heim-addon.tar.gz` aus dem neuesten Release laden.
3. In der CCU-Oberfläche unter Einstellungen, Systemsteuerung, Zusatzsoftware installieren.
4. `http://<ccu>/addons/heim/` öffnen und gleich ein Passwort festlegen.

Heim liest zuerst nur mit. Erst „Steuerung einschalten“ in einem Raum übernimmt dessen Thermostate.

## Entwickeln ohne CCU

    HEIM_SIMULATION=1 go run -tags simulation . -daten daten
    go test -tags simulation .

| Datei | Aufgabe |
|---|---|
| `ccu.go`, `xmlrpc.go` | Verbindung zu HmIP-RF, BidCos-RF und ReGa |
| `steuerung.go` | Regelung, Fenster, Handeingriffe, Warnungen |
| `skripte.go` | Automationen in JavaScript |
| `regelbau.go` | Regeln aus einem Satz: Claude schreibt sie, Heim probiert sie trocken aus |
| `verlauf.go` | Messwerte |
| `netzwerk.go` | Geräte im Heimnetz über die FRITZ!Box (TR-064) |
| `update.go`, `addon/start.sh` | Selbstupdate und Rücknahme |
| `web.go`, `web/index.html` | Oberfläche |
| `govee.go` | Govee-Lampen über die lokale LAN-Schnittstelle |
| `yeelight.go` | Yeelight-Lampen über ihre LAN-Steuerung |
| `zigbee.go` | Zigbee-Steckdosen über den Stick in RedMatic, Regeln gelten für das angeschlossene Gerät |
| `sensoren.go` | Meldungen der Zigbee-Sensoren und Taster, kommen über den Ablauf `addon/redmatic-ablauf.json` aus RedMatic |
| `simulation.go` | nachgebaute Geräte für Tests |

Einstellungen liegen nur auf der CCU unter `/usr/local/addons/heim/daten`. Im Repo stehen keine Passwörter oder Schlüssel.
