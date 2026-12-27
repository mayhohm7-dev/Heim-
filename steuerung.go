package main

// Raumregelung: welche Solltemperatur gilt gerade, und kommt sie an?

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	tempMin = 5.0
	tempMax = 30.0
)

// Handwert: von Hand gewählte Temperatur, gilt bis zur Uhrzeit „Bis“.
type Handwert struct {
	Temp   float64   `json:"temp"`
	Bis    time.Time `json:"bis"`
	Quelle string    `json:"quelle"`
	Seit   time.Time `json:"seit"`
}

type thermoStatus struct {
	ziel     float64
	gesetzt  bool
	vorher   float64
	gesendet time.Time
	versuche int
	laeuft   bool
	fehler   string
}

type raumStatus struct {
	fensterSeit  time.Time // zum ersten Mal offen gesehen
	fensterOffen bool      // Wartezeit abgelaufen, Heizung abgesenkt
	fensterEnde  time.Time
	ziel         float64
	grund        string
	bis          time.Time
}

type Warnung struct {
	ID   string    `json:"id"`
	Text string    `json:"text"`
	Seit time.Time `json:"seit"`
}

type Zentrale struct {
	mu        sync.Mutex
	verz      string
	k         *Konfig
	ccu       *CCU
	hand      map[string]*Handwert
	raum      map[string]*raumStatus
	thermo    map[string]*thermoStatus
	warnungen map[string]*Warnung
	verlauf   *Verlauf
	skripte   *Skripte
	update    *Updater
	netz      *Netz
	govee     *Govee
	regelbau  *Regelbau
	zigbee    *Zigbee
	sensoren  *Sensoren
	anstoss   chan struct{}
	jetzt     func() time.Time
	takt      time.Time
	meldeErr  string
}

func neueZentrale(verz string, k *Konfig, c *CCU) *Zentrale {
	z := &Zentrale{verz: verz, k: k, ccu: c, hand: map[string]*Handwert{}, raum: map[string]*raumStatus{},
		thermo: map[string]*thermoStatus{}, warnungen: map[string]*Warnung{}, anstoss: make(chan struct{}, 1), jetzt: time.Now}
	z.handLaden()
	if b, err := os.ReadFile(filepath.Join(verz, "warnungen.json")); err == nil {
		json.Unmarshal(b, &z.warnungen) // nach einem Neustart nicht alles noch einmal melden
		if z.warnungen == nil {
			z.warnungen = map[string]*Warnung{}
		}
	}
	c.hoerer = append(c.hoerer, z.ereignis)
	return z
}

func (z *Zentrale) anstossen() {
	select {
	case z.anstoss <- struct{}{}:
	default:
	}
}

// speichern schreibt die Konfiguration; z.mu muss gehalten werden.
func (z *Zentrale) speichern() error {
	return speichereJSON(filepath.Join(z.verz, "konfig.json"), z.k)
}
func (z *Zentrale) handSpeichern() {
	if err := speichereJSON(filepath.Join(z.verz, "handwerte.json"), z.hand); err != nil {
		log.Printf("Handwerte nicht gespeichert: %v", err)
	}
}

func (z *Zentrale) raumMit(id string) *Raum {
	for i := range z.k.Raeume {
		if z.k.Raeume[i].ID == id {
			return &z.k.Raeume[i]
		}
	}
	return nil
}

// ---------- Berechnung ----------

func minuten(hhmm string) int {
	var h, m int
	fmt.Sscanf(hhmm, "%d:%d", &h, &m)
	return h*60 + m
}

// profilWert liefert die geltende Temperatur und den nächsten Schaltpunkt.
func profilWert(p *[7][]Schaltpunkt, t time.Time) (temp float64, naechster time.Time, ok bool) {
	wt := (int(t.Weekday()) + 6) % 7
	jetzt := t.Hour()*60 + t.Minute()
	for zurueck := 0; zurueck < 8 && !ok; zurueck++ {
		tag := p[(wt-zurueck+14)%7]
		for i := len(tag) - 1; i >= 0; i-- {
			if zurueck > 0 || minuten(tag[i].Ab) <= jetzt {
				temp, ok = tag[i].Temp, true
				break
			}
		}
	}
	for vor := 0; vor < 8; vor++ {
		for _, s := range p[(wt+vor)%7] {
			if vor > 0 || minuten(s.Ab) > jetzt {
				m := minuten(s.Ab)
				return temp, time.Date(t.Year(), t.Month(), t.Day()+vor, m/60, m%60, 0, 0, t.Location()), ok
			}
		}
	}
	return temp, time.Time{}, ok
}

func ortszeit(s string, l *time.Location) (time.Time, bool) {
	t, err := time.ParseInLocation("2006-01-02T15:04", s, l)
	return t, err == nil
}

func berechne(k *Konfig, r *Raum, st *raumStatus, h *Handwert, t time.Time) (temp float64, grund string, bis time.Time) {
	t = t.In(k.zone())
	p, naechster, ok := profilWert(&r.Profil, t)
	if !ok {
		p = 17
	}
	switch {
	case k.HeizungAus:
		return tempMin, "Heizung aus", time.Time{}
	case st != nil && st.fensterOffen:
		return r.FensterTemp, "Fenster offen", time.Time{}
	case h != nil && (h.Bis.IsZero() || t.Before(h.Bis)):
		return h.Temp, h.Quelle, h.Bis
	}
	if von, a := ortszeit(k.Urlaub.Von, k.zone()); a {
		if ende, b := ortszeit(k.Urlaub.Bis, k.zone()); b && !t.Before(von) && t.Before(ende) {
			return k.Urlaub.Temp, "Urlaub", ende
		}
	}
	if k.Weg {
		// Abwesenheit senkt ab, heizt aber nie höher als das Profil.
		return math.Min(k.WegTemp, p), "Abwesend", time.Time{}
	}
	return p, "Zeitplan", naechster
}

// ---------- Ereignisse ----------

func gleich(a, b float64) bool { return math.Abs(a-b) < 0.05 }

func (z *Zentrale) ereignis(e Ereignis) {
	if z.skripte != nil {
		z.skripte.ereignis(e)
	}
	z.ccu.mu.RLock()
	kn := z.ccu.kanaele[e.Kanal]
	z.ccu.mu.RUnlock()
	if kn == nil {
		return
	}
	switch {
	case kn.istFenster() && e.DP == "STATE":
		z.anstossen()
	case kn.istThermostat() && e.DP == kn.sollDP():
		z.sollGemeldet(e)
		z.anstossen()
	}
}

// sollGemeldet erkennt, ob jemand am Thermostat gedreht hat.
func (z *Zentrale) sollGemeldet(e Ereignis) {
	v, ok := zahl(e.Wert)
	if !ok {
		return
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	var r *Raum
	for i := range z.k.Raeume {
		for _, a := range z.k.Raeume[i].Thermostate {
			if a == e.Kanal {
				r = &z.k.Raeume[i]
			}
		}
	}
	ts := z.thermo[e.Kanal]
	if r == nil || !r.Aktiv || ts == nil || !ts.gesetzt || z.k.HeizungAus {
		return
	}
	if gleich(v, ts.ziel) {
		ts.versuche, ts.fehler = 0, ""
		return
	}
	jetzt := z.jetzt()
	if alt, da := zahl(e.Alt); da && gleich(alt, v) {
		return // nur die regelmäßige Statusmeldung
	}
	if jetzt.Sub(ts.gesendet) < 3*time.Minute && gleich(v, ts.vorher) {
		return // alter Wert, unser Befehl ist noch unterwegs
	}
	st := z.raum[r.ID]
	if st != nil && (!st.fensterSeit.IsZero() || jetzt.Sub(st.fensterEnde) < 90*time.Second) {
		return // Thermostat reagiert selbst auf ein Fenster
	}
	if v < tempMin || v > tempMax {
		return
	}
	_, naechster, _ := profilWert(&r.Profil, jetzt.In(z.k.zone()))
	z.hand[r.ID] = &Handwert{Temp: v, Bis: naechster, Quelle: "Am Thermostat verstellt", Seit: jetzt}
	z.handSpeichern()
	log.Printf("%s: am Thermostat auf %.1f °C gestellt", r.Name, v)
}

// ---------- Takt ----------

func (z *Zentrale) lauf() {
	t := time.NewTicker(5 * time.Second)
	for {
		z.schritt()
		select {
		case <-t.C:
		case <-z.anstoss:
		}
	}
}

func (z *Zentrale) schritt() {
	jetzt := z.jetzt()
	z.mu.Lock()
	z.takt = jetzt
	if !z.ccu.istBereit() || jetzt.Year() < 2025 { // Uhr der CCU noch nicht gestellt
		z.mu.Unlock()
		return
	}
	z.raeumeVorschlagen()
	var senden []string
	for i := range z.k.Raeume {
		r := &z.k.Raeume[i]
		st := z.raum[r.ID]
		if st == nil {
			st = &raumStatus{}
			z.raum[r.ID] = st
		}
		z.fensterPruefen(r, st, jetzt)
		h := z.hand[r.ID]
		if h != nil && !h.Bis.IsZero() && !jetzt.Before(h.Bis) {
			delete(z.hand, r.ID)
			h = nil
			z.handSpeichern()
		}
		neu, grund, bis := berechne(z.k, r, st, h, jetzt)
		neu = math.Round(math.Max(tempMin, math.Min(tempMax, neu))*2) / 2
		if r.Aktiv && (neu != st.ziel || grund != st.grund) {
			log.Printf("%s: %.1f °C (%s)", r.Name, neu, grund)
		}
		st.ziel, st.grund, st.bis = neu, grund, bis
		if r.Aktiv {
			for _, a := range r.Thermostate {
				if z.mussSenden(a, neu, jetzt) {
					senden = append(senden, a)
				}
			}
		}
	}
	neueWarnungen := z.warnungenPruefen(jetzt)
	ziel := z.k.MeldeURL
	z.mu.Unlock()
	for _, a := range senden {
		go z.sende(a)
	}
	for _, w := range neueWarnungen {
		log.Printf("Warnung: %s", w)
		go z.melde(ziel, w)
	}
	if z.verlauf != nil {
		z.verlauf.takt(z, jetzt)
	}
}

func (c *CCU) istBereit() bool { c.mu.RLock(); defer c.mu.RUnlock(); return c.bereit }

func (z *Zentrale) fensterPruefen(r *Raum, st *raumStatus, jetzt time.Time) {
	offen := false
	z.ccu.mu.RLock()
	for _, a := range r.Fenster {
		if k := z.ccu.kanaele[a]; k != nil && k.offen() {
			offen = true
		}
	}
	z.ccu.mu.RUnlock()
	if !offen {
		if !st.fensterSeit.IsZero() {
			st.fensterEnde = jetzt
		}
		st.fensterSeit, st.fensterOffen = time.Time{}, false
		return
	}
	if st.fensterSeit.IsZero() {
		st.fensterSeit = jetzt
		// Direkt verknüpfte Thermostate senken selbst ab, manchmal bevor uns
		// der Fensterkontakt erreicht. Das war dann kein Drehen von Hand.
		if h := z.hand[r.ID]; h != nil && h.Quelle == "Am Thermostat verstellt" && jetzt.Sub(h.Seit) < 60*time.Second {
			delete(z.hand, r.ID)
			z.handSpeichern()
		}
	}
	if jetzt.Sub(st.fensterSeit) >= time.Duration(r.FensterWarteSek)*time.Second {
		st.fensterOffen = true
	}
}

// mussSenden hält die Funklast klein: gesendet wird nur bei einer Änderung
// oder, mit wachsendem Abstand, wenn ein Wert nicht angekommen ist.
func (z *Zentrale) mussSenden(a string, ziel float64, jetzt time.Time) bool {
	z.ccu.mu.RLock()
	k := z.ccu.kanaele[a]
	var ist float64
	var bekannt, manuell bool
	if k != nil {
		ist, bekannt = zahl(k.Werte[k.sollDP()])
		manuell = k.manuell()
	}
	z.ccu.mu.RUnlock()
	if k == nil {
		return false
	}
	ts := z.thermo[a]
	if ts == nil {
		ts = &thermoStatus{}
		z.thermo[a] = ts
	}
	if ts.laeuft {
		return false
	}
	passt := bekannt && gleich(ist, ziel) && manuell
	if !ts.gesetzt || !gleich(ts.ziel, ziel) {
		ts.ziel, ts.gesetzt, ts.vorher, ts.versuche, ts.fehler = ziel, true, ist, 0, ""
		if passt {
			return false
		}
	} else {
		if passt {
			ts.versuche, ts.fehler = 0, ""
			return false
		}
		warte := time.Duration(5<<min(ts.versuche, 4)) * time.Minute // 5, 10, 20, 40, 80 min
		if ts.versuche > 0 {
			warte = time.Duration(5<<min(ts.versuche-1, 4)) * time.Minute
		}
		if ts.fehler != "" && ts.versuche <= 2 {
			warte = time.Minute
		}
		if jetzt.Sub(ts.gesendet) < warte {
			return false
		}
	}
	ts.versuche++
	ts.gesendet, ts.laeuft = jetzt, true
	return true
}

func (z *Zentrale) sende(a string) {
	z.mu.Lock()
	ts := z.thermo[a]
	ziel := ts.ziel
	z.mu.Unlock()
	err := z.ccu.solltemperatur(a, ziel)
	z.mu.Lock()
	ts.laeuft, ts.fehler = false, ""
	if err != nil {
		ts.fehler = err.Error()
		log.Printf("%s: %.1f °C nicht gesendet: %v", a, ziel, err)
	}
	z.mu.Unlock()
}

// raeumeVorschlagen legt beim ersten Start die Räume der CCU an. Gesteuert
// wird erst, wenn der Nutzer einen Raum einschaltet.
func (z *Zentrale) raeumeVorschlagen() {
	if len(z.k.Raeume) > 0 {
		return
	}
	z.ccu.mu.RLock()
	vergeben := map[string]bool{}
	raumVon := map[string]string{}
	for name, kan := range z.ccu.raeume {
		for _, a := range kan {
			g, _, _ := strings.Cut(a, ":")
			if raumVon[g] == "" || name < raumVon[g] {
				raumVon[g] = name
			}
		}
	}
	neu := map[string]*Raum{}
	var adr []string
	for a := range z.ccu.kanaele {
		adr = append(adr, a)
	}
	sort.Strings(adr)
	for durchgang := 0; durchgang < 2; durchgang++ {
		for _, a := range adr {
			k := z.ccu.kanaele[a]
			if vergeben[a] || !(k.istThermostat() || k.istFenster()) {
				continue
			}
			name := raumVon[k.Geraet]
			if name == "" {
				if !k.istThermostat() {
					continue // Kontakt ohne Raum: im Raum selbst zuordnen
				}
				name = z.geraetName(k) // „Bad:4“ wird zu „Bad“
			}
			if durchgang == 0 && !k.istThermostat() {
				continue
			}
			r := neu[name]
			if r == nil {
				if !k.istThermostat() {
					continue
				}
				x := neuerRaum(name)
				r = &x
				neu[name] = r
			}
			if k.istThermostat() {
				r.Thermostate = append(r.Thermostate, a)
			} else {
				r.Fenster = append(r.Fenster, a)
			}
			vergeben[a] = true
		}
	}
	z.ccu.mu.RUnlock()
	if len(neu) == 0 {
		return
	}
	for _, r := range neu {
		z.k.Raeume = append(z.k.Raeume, *r)
	}
	sort.Slice(z.k.Raeume, func(i, j int) bool { return z.k.Raeume[i].Name < z.k.Raeume[j].Name })
	if err := z.speichern(); err != nil {
		log.Printf("Räume nicht gespeichert: %v", err)
	}
	log.Printf("%d Räume von der CCU übernommen", len(neu))
}

func neuerRaum(name string) Raum {
	return Raum{ID: zufall(6), Name: name, Thermostate: []string{}, Fenster: []string{}, Profil: standardProfil(),
		FensterTemp: 12, FensterWarteSek: 30, FensterWarnenMin: 30}
}

// ---------- Warnungen ----------

func (z *Zentrale) geraetName(k *Kanal) string {
	if n := z.k.Namen[k.Geraet]; n != "" {
		return n
	}
	n := k.Name
	if i := strings.LastIndex(n, ":"); i > 0 && len(n)-i <= 3 {
		n = n[:i]
	}
	if n == "" {
		return strings.TrimSpace(k.GerTyp + " " + k.Geraet)
	}
	return n
}

func (z *Zentrale) warnungenPruefen(jetzt time.Time) []string {
	da := map[string]string{}
	z.ccu.mu.RLock()
	for _, k := range z.ccu.kanaele {
		if !strings.HasSuffix(k.Adresse, ":0") {
			continue
		}
		an := func(dps ...string) bool {
			for _, dp := range dps {
				if b, _ := k.Werte[dp].(bool); b {
					return true
				}
			}
			return false
		}
		// Name vom ersten Nutzkanal, der Wartungskanal heißt oft kryptisch.
		n := z.geraetName(k)
		if z.k.Namen[k.Geraet] == "" {
			if k1 := z.ccu.kanaele[k.Geraet+":1"]; k1 != nil && k1.Name != "" {
				n = z.geraetName(k1)
			}
		}
		if an("LOW_BAT", "LOWBAT") {
			da["batterie/"+k.Geraet] = n + ": Batterie fast leer"
		}
		if an("UNREACH") {
			da["weg/"+k.Geraet] = n + ": nicht erreichbar"
		}
		if an("SABOTAGE") {
			da["sabotage/"+k.Geraet] = n + ": Sabotagekontakt ausgelöst"
		}
	}
	for _, d := range z.ccu.dienste {
		if !d.verbunden && !d.fehlt && d.fehler != "" {
			da["dienst/"+d.Name] = "Funkdienst " + d.Name + " antwortet nicht"
		}
	}
	z.ccu.mu.RUnlock()
	for i := range z.k.Raeume {
		r := &z.k.Raeume[i]
		if st := z.raum[r.ID]; st != nil && r.FensterWarnenMin > 0 && !st.fensterSeit.IsZero() && !z.k.HeizungAus &&
			jetzt.Sub(st.fensterSeit) > time.Duration(r.FensterWarnenMin)*time.Minute {
			da["fenster/"+r.ID] = fmt.Sprintf("%s: Fenster seit mehr als %d Minuten offen", r.Name, r.FensterWarnenMin)
		}
		if r.Aktiv {
			for _, a := range r.Thermostate {
				if ts := z.thermo[a]; ts != nil && ts.versuche >= 3 {
					da["soll/"+a] = r.Name + ": Thermostat übernimmt die Solltemperatur nicht"
				}
			}
		}
	}
	if z.netz != nil {
		for id, t := range z.netz.unbekannte() {
			da[id] = t
		}
	}
	var neu []string
	geaendert := false
	for id, t := range da {
		if z.warnungen[id] == nil {
			z.warnungen[id] = &Warnung{ID: id, Text: t, Seit: jetzt}
			neu = append(neu, t)
		}
	}
	for id := range z.warnungen {
		if _, noch := da[id]; !noch {
			delete(z.warnungen, id)
			geaendert = true
		}
	}
	if geaendert || len(neu) > 0 {
		if err := speichereJSON(filepath.Join(z.verz, "warnungen.json"), z.warnungen); err != nil {
			log.Printf("Warnungen nicht gespeichert: %v", err)
		}
	}
	return neu
}

// melde schickt einen Text an die hinterlegte Adresse (z. B. ntfy).
func (z *Zentrale) melde(url, t string) error {
	if url == "" {
		return nil
	}
	req, err := http.NewRequest("POST", url, strings.NewReader(t))
	if err == nil {
		req.Header.Set("Title", "Heim")
		var resp *http.Response
		if resp, err = netz.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode >= 300 {
				err = fmt.Errorf("HTTP %d", resp.StatusCode)
			}
		}
	}
	z.mu.Lock()
	z.meldeErr = ""
	if err != nil {
		z.meldeErr = err.Error()
	}
	z.mu.Unlock()
	if err != nil {
		log.Printf("Meldung nicht verschickt: %v", err)
	}
	return err
}

var netz = &http.Client{Timeout: 20 * time.Second}

// setzeHand: minutenLang 0 = bis zum nächsten Schaltpunkt.
func (z *Zentrale) setzeHand(id string, temp float64, minutenLang int, quelle string) error {
	z.mu.Lock()
	defer z.mu.Unlock()
	r := z.raumMit(id)
	if r == nil {
		return os.ErrNotExist
	}
	if !(temp >= tempMin && temp <= tempMax) {
		return fmt.Errorf("Die Temperatur muss zwischen 5 und 30 °C liegen.")
	}
	jetzt := z.jetzt()
	_, bis, _ := profilWert(&r.Profil, jetzt.In(z.k.zone()))
	if minutenLang > 0 {
		bis = jetzt.Add(time.Duration(minutenLang) * time.Minute)
	}
	z.hand[id] = &Handwert{Temp: math.Round(temp*2) / 2, Bis: bis, Quelle: quelle, Seit: jetzt}
	z.handSpeichern()
	z.anstossen()
	return nil
}
