//go:build simulation

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var berlin, _ = time.LoadLocation("Europe/Berlin")

func um(tag int, h, m int) time.Time { return time.Date(2026, 12, tag, h, m, 0, 0, berlin) } // 21.12.2026 = Montag

func TestProfil(t *testing.T) {
	p := standardProfil()
	for _, f := range []struct {
		z    time.Time
		temp float64
		n    time.Time
	}{
		{um(21, 5, 59), 17, um(21, 6, 0)}, // Montag früh gilt noch der Sonntagabend
		{um(21, 6, 0), 21, um(21, 22, 0)},
		{um(25, 23, 0), 17, um(26, 7, 30)}, // Freitagnacht bis Samstag
		{um(27, 23, 30), 17, um(28, 6, 0)},
	} {
		temp, n, ok := profilWert(&p, f.z)
		if !ok || temp != f.temp || !n.Equal(f.n) {
			t.Errorf("%v: %v %v, erwartet %v %v", f.z, temp, n, f.temp, f.n)
		}
	}
	var leer [7][]Schaltpunkt
	if _, _, ok := profilWert(&leer, um(21, 1, 1)); ok {
		t.Error("leeres Profil darf keinen Wert liefern")
	}
	var einer [7][]Schaltpunkt
	einer[0] = []Schaltpunkt{{"08:00", 20}}
	if temp, n, ok := profilWert(&einer, um(21, 7, 0)); !ok || temp != 20 || !n.Equal(um(21, 8, 0)) {
		t.Error("einziger Schaltpunkt", temp, n, ok)
	}
	if _, n, _ := profilWert(&einer, um(21, 9, 0)); !n.Equal(um(28, 8, 0)) {
		t.Error("nächste Woche erwartet", n)
	}
	// Zeitumstellung am 28.03.2027: Schaltpunkt bleibt bei 07:30 Ortszeit.
	if _, n, _ := profilWert(&p, time.Date(2027, 3, 27, 23, 30, 0, 0, berlin)); n.Format("15:04 MST") != "07:30 CEST" {
		t.Error("Zeitumstellung", n)
	}
}

func TestVorrang(t *testing.T) {
	k := neueKonfig()
	r := neuerRaum("Bad")
	z := um(21, 12, 0)
	st := &raumStatus{}
	h := &Handwert{Temp: 23, Quelle: "Von Hand", Bis: z.Add(time.Hour)}
	pruefe := func(s *raumStatus, h *Handwert, temp float64, grund string) {
		t.Helper()
		if a, g, _ := berechne(k, &r, s, h, z); a != temp || g != grund {
			t.Errorf("%v %q, erwartet %v %q", a, g, temp, grund)
		}
	}
	pruefe(st, nil, 21, "Zeitplan")
	k.Weg = true
	pruefe(st, nil, 17, "Abwesend")
	k.Urlaub = Urlaub{"2026-12-20T10:00", "2026-12-28T10:00", 14}
	pruefe(st, nil, 14, "Urlaub")
	pruefe(st, h, 23, "Von Hand")
	st.fensterOffen = true
	pruefe(st, h, 12, "Fenster offen")
	k.HeizungAus = true
	pruefe(st, h, 5, "Heizung aus")
}

type aufbau struct {
	z    *Zentrale
	h, b *Sim
	zeit time.Time
}

func bauen(t *testing.T) *aufbau {
	a := &aufbau{h: simHmIP(), b: simBidCos(), zeit: um(21, 12, 0)}
	hs, bs := httptest.NewServer(rpcServer(a.h.ruf)), httptest.NewServer(rpcServer(a.b.ruf))
	c := neueCCU("127.0.0.1", "1", "2", "3", "")
	c.dienste[0].URL, c.dienste[1].URL = hs.URL, bs.URL
	rs := httptest.NewServer(rpcServer(c.rueckruf))
	c.rueckURL = rs.URL
	rega := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "K\t000A1BE9900001:1\tThermostat K\xfcche:1\r\nK\t00109BE9900003:1\tFenster K\xfcche\r\nR\tK\xfcche\t000A1BE9900001:1\r\nR\tK\xfcche\t00109BE9900003:1\r\n"+
			"R\tBad\tMEQ0000001:4\r\nR\tBad\tMEQ0000002:1\r\nW\tHmIP-RF.000A1BE9900001:1.ACTUAL_TEMPERATURE\t4\t1790000000\t20.700000\r\nENDE\r\n")
	}))
	c.regaURL = rega.URL
	a.z = neueZentrale(t.TempDir(), neueKonfig(), c)
	a.z.jetzt = func() time.Time { return a.zeit }
	c.anmelden(c.dienste[0])
	c.anmelden(c.dienste[1])
	t.Cleanup(func() { hs.Close(); bs.Close(); rs.Close(); rega.Close() })
	return a
}
func (a *aufbau) takt() { a.z.schritt(); time.Sleep(250 * time.Millisecond) }
func (a *aufbau) raum(n string) *Raum {
	for i := range a.z.k.Raeume {
		if a.z.k.Raeume[i].Name == n {
			return &a.z.k.Raeume[i]
		}
	}
	return nil
}
func (a *aufbau) soll(adr, dp string) any {
	a.z.ccu.mu.RLock()
	defer a.z.ccu.mu.RUnlock()
	return a.z.ccu.kanaele[adr].Werte[dp]
}

const kueche, kuecheF, bad, badF = "000A1BE9900001:1", "00109BE9900003:1", "MEQ0000001:4", "MEQ0000002:1"

func TestRegelung(t *testing.T) {
	a := bauen(t)
	a.takt()
	k := a.raum("Küche")
	if k == nil || len(k.Fenster) != 1 || a.raum("Bad") == nil || len(a.z.k.Raeume) != 3 {
		t.Fatalf("Räume falsch übernommen: %+v", a.z.k.Raeume)
	}
	if v := a.soll(kueche, "ACTUAL_TEMPERATURE"); v != 20.7 {
		t.Error("Wert aus der ReGa fehlt", v)
	}
	if a.h.zahlBefehle()+a.b.zahlBefehle() != 0 {
		t.Fatal("ohne Einschalten darf nichts gesendet werden")
	}
	k.Aktiv, a.raum("Bad").Aktiv = true, true
	a.takt()
	if a.soll(kueche, "SET_POINT_TEMPERATURE") != 21.0 || a.soll(kueche, "SET_POINT_MODE") != 1 || a.soll(bad, "SET_TEMPERATURE") != 21.0 {
		t.Fatal("Zeitplan nicht gesendet", a.h.befehle, a.b.befehle)
	}
	n := a.h.zahlBefehle()
	for i := 0; i < 5; i++ {
		a.zeit = a.zeit.Add(7 * time.Minute)
		a.takt()
	}
	if a.h.zahlBefehle() != n {
		t.Error("unnötiger Funkverkehr", a.h.befehle)
	}
	// Fenster auf: erst nach der Wartezeit absenken
	a.h.melde(kuecheF, "STATE", 1)
	a.b.melde(badF, "STATE", true)
	a.takt()
	if a.soll(kueche, "SET_POINT_TEMPERATURE") != 21.0 {
		t.Error("zu früh abgesenkt")
	}
	a.zeit = a.zeit.Add(31 * time.Second)
	a.takt()
	if a.soll(kueche, "SET_POINT_TEMPERATURE") != 12.0 || a.soll(bad, "SET_TEMPERATURE") != 12.0 {
		t.Error("nicht abgesenkt")
	}
	a.zeit = a.zeit.Add(31 * time.Minute)
	a.takt()
	if a.z.warnungen["fenster/"+k.ID] == nil {
		t.Error("Fensterwarnung fehlt")
	}
	a.h.melde(kuecheF, "STATE", 0)
	a.takt()
	if a.soll(kueche, "SET_POINT_TEMPERATURE") != 21.0 || a.z.warnungen["fenster/"+k.ID] != nil {
		t.Error("nach dem Schließen nicht zurück")
	}
	// Drehen am Thermostat gilt bis zum nächsten Schaltpunkt
	a.zeit = a.zeit.Add(10 * time.Minute)
	a.h.melde(kueche, "SET_POINT_TEMPERATURE", 23.5)
	a.takt()
	if h := a.z.hand[k.ID]; h == nil || h.Temp != 23.5 || !h.Bis.Equal(um(21, 22, 0)) {
		t.Fatal("Handeingriff nicht erkannt", h)
	}
	a.zeit = um(21, 22, 0)
	a.takt()
	if a.soll(kueche, "SET_POINT_TEMPERATURE") != 17.0 || len(a.z.hand) != 0 {
		t.Error("Handeingriff nicht beendet")
	}
	a.h.melde("00109BE9900003:0", "LOW_BAT", true)
	a.takt()
	if a.z.warnungen["batterie/00109BE9900003"] == nil {
		t.Error("Batteriewarnung fehlt")
	}
}

// Ein direkt verknüpftes Thermostat senkt selbst ab, bevor der Kontakt meldet.
func TestDirektverknuepfung(t *testing.T) {
	a := bauen(t)
	a.takt()
	k := a.raum("Küche")
	k.Aktiv = true
	a.takt()
	a.zeit = a.zeit.Add(10 * time.Minute)
	a.h.melde(kueche, "SET_POINT_TEMPERATURE", 12.0)
	a.zeit = a.zeit.Add(time.Second)
	a.h.melde(kuecheF, "STATE", 1)
	a.takt()
	if len(a.z.hand) != 0 {
		t.Error("Absenkung als Handeingriff missverstanden")
	}
}

func TestTaubesThermostat(t *testing.T) {
	a := bauen(t)
	a.takt()
	a.raum("Küche").Aktiv = true
	a.h.taub = true
	for i := 0; i < 60; i++ { // eine Stunde
		a.z.schritt()
		time.Sleep(15 * time.Millisecond)
		a.zeit = a.zeit.Add(time.Minute)
	}
	if n := a.h.zahlBefehle(); n < 3 || n > 5 {
		t.Errorf("%d Befehle in einer Stunde", n)
	}
	if a.z.warnungen["soll/"+kueche] == nil {
		t.Error("Warnung fehlt")
	}
}

func TestSkripte(t *testing.T) {
	a := bauen(t)
	a.takt()
	a.z.k.Namen["00109BE9900003"] = "Fenster Küche"
	s := &Skripte{z: a.z}
	a.z.skripte = s
	os.MkdirAll(s.verz(), 0o755)
	os.WriteFile(filepath.Join(s.verz(), "a.js"), []byte(`wenn("Fenster Küche","STATE",function(n,a){log("neu "+n+" alt "+a); raum("küche").setze(24,60); setze("`+kueche+`","SET_POINT_TEMPERATURE","22,5")});`), 0o644)
	os.WriteFile(filepath.Join(s.verz(), "schleife.js"), []byte(`while(true){}`), 0o644)
	os.WriteFile(filepath.Join(s.verz(), "kaputt.js"), []byte(`raum("Gibtsnicht")`), 0o644)
	s.neuStarten()
	time.Sleep(100 * time.Millisecond)
	a.h.melde(kuecheF, "STATE", 1)
	time.Sleep(2500 * time.Millisecond)
	for _, k := range s.liste() {
		k.mu.Lock()
		defer k.mu.Unlock()
		switch k.Name {
		case "a":
			if k.fehler != "" || len(k.log) != 1 || !strings.Contains(k.log[0], "neu 1 alt 0") {
				t.Error(k.fehler, k.log)
			}
		case "schleife", "kaputt":
			if k.fehler == "" {
				t.Error(k.Name, "ohne Fehler")
			}
		default:
			if k.vm != nil {
				t.Error("Beispiel darf nicht von selbst laufen")
			}
		}
	}
	if a.soll(kueche, "SET_POINT_TEMPERATURE") != 22.5 || a.z.hand[a.raum("Küche").ID].Temp != 24 {
		t.Error("Skript ohne Wirkung")
	}
	if tg, err := tageLesen("sa-mo,mi"); err != nil || tg != [7]bool{true, false, true, false, false, true, true} {
		t.Error(tg, err)
	}
}

func TestWeb(t *testing.T) {
	a := bauen(t)
	a.takt()
	a.z.verlauf = neuerVerlauf(t.TempDir())
	a.z.skripte = &Skripte{z: a.z}
	a.z.update = &Updater{z: a.z}
	s := httptest.NewServer(neuesWeb(a.z, &Logbuch{}).handler())
	defer s.Close()
	var keks *http.Cookie
	ruf := func(name, body string, kopf bool) (int, string) {
		m := "GET"
		if body != "" {
			m = "POST"
		}
		r, _ := http.NewRequest(m, s.URL+pfad+"api/"+name, strings.NewReader(body))
		if kopf {
			r.Header.Set("X-Heim", "1")
		}
		if keks != nil {
			r.AddCookie(keks)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range resp.Cookies() {
			keks = c
		}
		var j any
		json.NewDecoder(resp.Body).Decode(&j)
		return resp.StatusCode, fmt.Sprint(j)
	}
	erwarte := func(code int, name, body string, kopf bool) string {
		t.Helper()
		c, j := ruf(name, body, kopf)
		if c != code {
			t.Errorf("%s: %d %s", name, c, j)
		}
		return j
	}
	erwarte(401, "zustand", "", false)
	erwarte(401, "soll", "{}", true)
	erwarte(400, "einrichten", `{"passwort":"kurz"}`, true)
	erwarte(403, "einrichten", `{"passwort":"langgenug"}`, false)
	erwarte(200, "einrichten", `{"passwort":"langgenug"}`, true)
	erwarte(400, "einrichten", `{"passwort":"uebernahme"}`, true)
	erwarte(200, "zustand", "", false)
	id := a.raum("Küche").ID
	erwarte(400, "soll", `{"id":"`+id+`","temp":99}`, true)
	erwarte(200, "soll", `{"id":"`+id+`","temp":22}`, true)
	erwarte(400, "modus", `{"urlaub":{"von":"2027-01-02T10:00","bis":"2027-01-01T10:00","temp":15}}`, true)
	r := *a.raum("Bad")
	r.Thermostate = []string{kueche}
	b, _ := json.Marshal(r)
	erwarte(400, "raum", string(b), true)
	erwarte(400, "skript", `{"name":"../boese","inhalt":"x"}`, true)
	if j := erwarte(200, "system", "", false); strings.Contains(j, "passwort") {
		t.Error("Geheimnis in der Antwort")
	}
	for i := 0; i < 5; i++ {
		ruf("anmelden", `{"passwort":"falsch"}`, true)
	}
	if j := erwarte(400, "anmelden", `{"passwort":"langgenug"}`, true); !strings.Contains(j, "Fehlversuche") {
		t.Error("keine Sperre", j)
	}
}

func TestUpdate(t *testing.T) {
	a := bauen(t)
	basis := t.TempDir()
	alt := version
	version = "v1.0.1"
	defer func() { version = alt }()
	neu := []byte("#!/bin/sh\necho ok\n")
	summe := sha256.Sum256(neu)
	pruef := hex.EncodeToString(summe[:])
	var s *httptest.Server
	s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := "heim-linux-" + runtime.GOARCH
		switch r.URL.Path {
		case "/repos/a/b/releases/latest":
			fmt.Fprintf(w, `{"tag_name":"v1.0.2","assets":[{"name":"%s","url":"%s/bin"},{"name":"%s.sha256","url":"%s/sum"}]}`, n, s.URL, n, s.URL)
		case "/bin":
			w.Write(neu)
		case "/sum":
			fmt.Fprintln(w, pruef, n)
		}
	}))
	defer s.Close()
	aus := make(chan bool, 1)
	u := &Updater{z: a.z, basis: basis, api: s.URL, beenden: func() { aus <- true }}
	a.z.k.Update.Repo = "a/b"
	gut := pruef
	pruef = strings.Repeat("0", 64)
	if err := u.pruefen(true); err == nil || !strings.Contains(err.Error(), "Prüfsumme") {
		t.Fatal("falsche Prüfsumme angenommen", err)
	}
	pruef = gut
	if err := u.pruefen(true); err != nil {
		t.Fatal(err)
	}
	<-aus
	if u.zeilen("aktuell")[0] != "v1.0.2" || u.zeilen("probe")[0] != "v1.0.1" {
		t.Error("nicht umgestellt")
	}
	if !neuer("v1.0.10", "v1.0.9") || neuer("v1.0.1", "v1.0.1") || neuer("../x", "v1.0.0") {
		t.Error("Versionsvergleich")
	}
}

// Geräte ohne Raum in der CCU: Der Raum heißt wie das Gerät, ohne Kanalnummer.
func TestRaumnameOhneZuordnung(t *testing.T) {
	a := bauen(t)
	a.z.ccu.mu.Lock()
	a.z.ccu.raeume = map[string][]string{}
	a.z.ccu.kanaele[bad].Name = "Bad:4"
	a.z.ccu.mu.Unlock()
	a.takt()
	if r := a.raum("Bad"); r == nil || len(r.Thermostate) != 1 || r.Thermostate[0] != bad {
		t.Errorf("Raum Bad fehlt: %+v", a.z.k.Raeume)
	}
}

func TestUnerreichbar(t *testing.T) {
	a := bauen(t)
	a.takt()
	a.b.melde("MEQ0000001:0", "UNREACH", true)
	r := a.raum("Bad")
	if m := a.z.messwerte(r); m.Ist != nil || m.Soll != nil || m.Ventil != nil {
		t.Error("Werte trotz fehlender Verbindung", m)
	}
	a.b.melde("MEQ0000001:0", "UNREACH", false)
	if m := a.z.messwerte(r); m.Ist == nil || *m.Ist != 18.6 {
		t.Error("Wert fehlt nach der Rückkehr", m)
	}
	v := neuerVerlauf(t.TempDir())
	null, warm := 0.0, 20.0
	v.puffer = []Punkt{{Z: time.Now().Unix(), R: r.ID, I: &null}, {Z: time.Now().Unix(), R: r.ID, I: &warm}}
	if p := v.lesen(r.ID, 24); len(p) != 1 || *p[0].I != 20 {
		t.Error("Nullwert im Verlauf", p)
	}
}
