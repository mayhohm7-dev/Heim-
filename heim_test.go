//go:build simulation

package main

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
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
	a.z.netz = neuesNetz(a.z)
	a.z.govee = neuesGovee(a.z)
	a.z.regelbau = neuerRegelbau(a.z)
	a.z.zigbee = neuesZigbee(a.z)
	a.z.sensoren = neueSensoren(a.z)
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

func fritzNachbau(t *testing.T, passwort string, hosts *[]NetzGeraet) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/liste.lua" {
			fmt.Fprint(w, "<List>")
			for _, h := range *hosts {
				n := 0
				if h.Da {
					n = 1
				}
				fmt.Fprintf(w, "<Item><IPAddress>%s</IPAddress><MACAddress>%s</MACAddress><Active>%d</Active><HostName>x</HostName><InterfaceType>802.11</InterfaceType><X_AVM-DE_FriendlyName>%s</X_AVM-DE_FriendlyName><X_AVM-DE_Guest>0</X_AVM-DE_Guest></Item>", h.IP, h.MAC, n, h.Name)
			}
			fmt.Fprint(w, "</List>")
			return
		}
		aktion := strings.Trim(r.Header.Get("SOAPACTION"), `"`)
		aktion = aktion[strings.Index(aktion, "#")+1:]
		if passwort != "" && aktion != "X_AVM-DE_GetUserList" {
			f := &fritz{nutzer: "fritz1234", passwort: passwort, realm: "HTTPS Access", nonce: "ABC", qop: true}
			feld := map[string]string{}
			for _, m := range digestFeld.FindAllStringSubmatch(r.Header.Get("Authorization"), -1) {
				feld[m[1]] = m[2]
			}
			h := func(s string) string { x := md5.Sum([]byte(s)); return hex.EncodeToString(x[:]) }
			soll := h(h(f.nutzer+":"+f.realm+":"+f.passwort) + ":ABC:" + feld["nc"] + ":" + feld["cnonce"] + ":auth:" + h("POST:"+r.URL.Path))
			if feld["response"] != soll || feld["username"] != f.nutzer {
				w.Header().Set("WWW-Authenticate", `Digest realm="HTTPS Access",nonce="ABC",algorithm=MD5,qop="auth"`)
				w.WriteHeader(401)
				return
			}
		}
		b, _ := io.ReadAll(r.Body)
		aus := ""
		switch aktion {
		case "GetHostNumberOfEntries":
			aus = fmt.Sprintf("<NewHostNumberOfEntries>%d</NewHostNumberOfEntries>", len(*hosts))
		case "GetGenericHostEntry":
			i, _ := strconv.Atoi(soapFelder(b)["NewIndex"])
			h, n := (*hosts)[i], 0
			if h.Da {
				n = 1
			}
			aus = fmt.Sprintf("<NewIPAddress>%s</NewIPAddress><NewMACAddress>%s</NewMACAddress><NewInterfaceType>802.11</NewInterfaceType><NewActive>%d</NewActive><NewHostName>%s</NewHostName>", h.IP, h.MAC, n, h.Name)
		case "X_AVM-DE_GetHostListPath":
			aus = "<NewX_AVM-DE_HostListPath>/liste.lua?sid=1</NewX_AVM-DE_HostListPath>"
		case "X_AVM-DE_GetUserList":
			aus = "<NewX_AVM-DE_UserList>&lt;List&gt;&lt;Username last_user=&quot;1&quot;&gt;fritz1234&lt;/Username&gt;&lt;/List&gt;</NewX_AVM-DE_UserList>"
		}
		fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="x"><s:Body><u:%sResponse xmlns:u="y">%s</u:%sResponse></s:Body></s:Envelope>`, aktion, aus, aktion)
	}))
	t.Cleanup(s.Close)
	return strings.TrimPrefix(s.URL, "http://")
}

func TestNetz(t *testing.T) {
	a := bauen(t)
	n := neuesNetz(a.z)
	a.z.netz = n
	hosts := []NetzGeraet{{MAC: "AA:00:00:00:00:01", Name: "Handy", IP: "192.168.178.5", Da: true}, {MAC: "AA:00:00:00:00:02", Name: "Alt"}, {Name: "VPN", Da: true}}
	offen, geschuetzt := fritzNachbau(t, "", &hosts), fritzNachbau(t, "geheim", &hosts)
	if _, err := fritzGeraete(FritzKonfig{Adresse: geschuetzt}); !errors.Is(err, errFritzAnmeldung) {
		t.Error("Anmeldung nicht verlangt", err)
	}
	if _, err := fritzGeraete(FritzKonfig{Adresse: geschuetzt, Passwort: "falsch"}); !errors.Is(err, errFritzAnmeldung) {
		t.Error("falsches Kennwort", err)
	}
	if l, err := fritzGeraete(FritzKonfig{Adresse: geschuetzt, Passwort: "geheim"}); err != nil || len(l) != 3 || l[0].Name != "Handy" || !l[0].Da || l[0].Art != "WLAN" {
		t.Error("mit Kennwort", l, err)
	}
	lesen := func() []string {
		t.Helper()
		l, err := fritzGeraete(FritzKonfig{Adresse: offen})
		if err != nil {
			t.Fatal(err)
		}
		return n.uebernehmen(l, a.zeit)
	}
	lesen()
	if len(n.Geraete) != 2 || len(n.unbekannte()) != 0 {
		t.Fatal("Bestandsaufnahme", n.Geraete)
	}
	hosts = append(hosts, NetzGeraet{MAC: "aa:00:00:00:00:03", Name: "Fremd", IP: "192.168.178.9", Da: true})
	lesen()
	a.takt()
	w := a.z.warnungen["netz/AA:00:00:00:00:03"]
	if w == nil || w.Text != "Neues Gerät im Heimnetz: Fremd (WLAN, 192.168.178.9)" {
		t.Fatal("neues Gerät nicht gemeldet", w)
	}
	// Neustart: gleiche Warnung nicht noch einmal als neu behandeln
	z2 := neueZentrale(a.z.verz, a.z.k, a.z.ccu)
	z2.netz = neuesNetz(z2)
	z2.mu.Lock()
	neu := z2.warnungenPruefen(a.zeit)
	z2.mu.Unlock()
	for _, x := range neu {
		if strings.Contains(x, "Fremd") {
			t.Error("nach Neustart doppelt gemeldet")
		}
	}
	n.Geraete["AA:00:00:00:00:03"].Bekannt = true
	a.takt()
	if a.z.warnungen["netz/AA:00:00:00:00:03"] != nil {
		t.Error("Warnung bleibt trotz Bestätigung")
	}
	n.Geraete["AA:00:00:00:00:01"].Melden = true
	hosts[0].Da = false
	a.zeit = a.zeit.Add(5 * time.Minute)
	if m := lesen(); len(m) != 0 {
		t.Error("zu früh abgemeldet", m)
	}
	a.zeit = a.zeit.Add(6 * time.Minute)
	if m := lesen(); len(m) != 1 || m[0] != "Handy ist nicht mehr im Heimnetz" {
		t.Error("Gehen", m)
	}
	hosts[0].Da = true
	if m := lesen(); len(m) != 1 || m[0] != "Handy ist jetzt im Heimnetz" {
		t.Error("Kommen", m)
	}
}

func TestAufraeumen(t *testing.T) {
	a := bauen(t)
	n := neuesNetz(a.z)
	n.uebernehmen([]NetzGeraet{{MAC: "A1", Da: true}, {MAC: "A2"}, {MAC: "A3"}, {MAC: "A4"}, {MAC: "A5"}}, a.zeit)
	n.Geraete["A3"].Behalten, n.Geraete["A4"].Melden, n.Geraete["A5"].Bekannt = true, true, false
	if w := n.aufraeumen(); w != 1 || n.Geraete["A2"] != nil || len(n.Geraete) != 4 {
		t.Fatal(w, n.Geraete)
	}
	n.uebernehmen([]NetzGeraet{{MAC: "A1", Da: true}, {MAC: "A2"}}, a.zeit)
	if n.Geraete["A2"] != nil {
		t.Error("altes Gerät kommt offline zurück")
	}
	n.uebernehmen([]NetzGeraet{{MAC: "A1", Da: true}, {MAC: "A2", Da: true}}, a.zeit)
	if g := n.Geraete["A2"]; g == nil || g.Bekannt {
		t.Error("zurückgekehrtes Gerät nicht als neu gemeldet")
	}
}

// goveeNachbau spielt eine Lampe auf 127.0.0.1 und merkt sich die Befehle.
func goveeNachbau(t testing.TB) (such, stell *net.UDPConn, zustand func() string) {
	auf := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	such, stell = auf(), auf()
	var mu sync.Mutex
	an, hell, k, r, g, b := 0, 40, 0, 1, 2, 3
	lies := func(c *net.UDPConn) {
		buf := make([]byte, 2048)
		for {
			n, von, err := c.ReadFromUDP(buf)
			if err != nil {
				return
			}
			var m struct {
				Msg struct {
					Cmd  string
					Data struct {
						Value            int
						Color            struct{ R, G, B int }
						ColorTemInKelvin int
					}
				}
			}
			json.Unmarshal(buf[:n], &m)
			mu.Lock()
			switch m.Msg.Cmd {
			case "scan":
				c.WriteToUDP([]byte(`{"msg":{"cmd":"scan","data":{"ip":"9.9.9.9","device":"1F:80:D4:13:68:5B:4A:9C","sku":"H619A"}}}`), von)
			case "turn":
				an = m.Msg.Data.Value
			case "brightness":
				hell = m.Msg.Data.Value
			case "colorwc":
				k, r, g, b = m.Msg.Data.ColorTemInKelvin, m.Msg.Data.Color.R, m.Msg.Data.Color.G, m.Msg.Data.Color.B
			case "devStatus":
				c.WriteToUDP([]byte(fmt.Sprintf(`{"msg":{"cmd":"devStatus","data":{"onOff":%d,"brightness":%d,"color":{"r":%d,"g":%d,"b":%d},"colorTemInKelvin":%d}}}`, an, hell, r, g, b, k)), von)
			}
			mu.Unlock()
		}
	}
	go lies(such)
	go lies(stell)
	return such, stell, func() string { mu.Lock(); defer mu.Unlock(); return fmt.Sprint(an, hell, k, r, g, b) }
}

func TestGovee(t *testing.T) {
	a := bauen(t)
	a.z.netz = neuesNetz(a.z)
	a.z.netz.uebernehmen([]NetzGeraet{{MAC: "D4:13:68:5B:4A:9C", Name: "kueche-led", IP: "127.0.0.1", Da: true}}, a.zeit)
	such, stell, zustand := goveeNachbau(t)
	g := neuesGovee(a.z)
	a.z.govee = g
	g.lausch = "127.0.0.1:0"
	g.suchPort, g.stellPort = such.LocalAddr().(*net.UDPAddr).Port, stell.LocalAddr().(*net.UDPAddr).Port
	if err := g.oeffnen(); err != nil {
		t.Fatal(err)
	}
	defer g.sock.Close()
	g.gruppe = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: g.suchPort}
	g.suchen(true)
	time.Sleep(200 * time.Millisecond)
	l := g.liste()
	if len(l) != 1 || l[0].Name != "kueche-led" || l[0].IP != "127.0.0.1" || l[0].Modell != "H619A" {
		t.Fatal("Suche", l)
	}
	ja, hell, farbe, weiss, falsch := true, 55, "#ff8001", 2700, 101
	if err := g.stelle(l[0].ID, LichtBefehl{An: &ja, Farbe: &farbe, Hell: &hell}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(900 * time.Millisecond)
	if z := zustand(); z != "1 55 0 255 128 1" {
		t.Error("Befehle", z)
	}
	if x := g.liste()[0]; !x.An || x.Hell != 55 || x.Farbe != "#ff8001" {
		t.Error("Rückmeldung", x)
	}
	g.stelle(l[0].ID, LichtBefehl{Weiss: &weiss})
	time.Sleep(100 * time.Millisecond)
	if z := zustand(); z != "1 55 2700 0 0 0" {
		t.Error("Weiß", z)
	}
	if g.stelle(l[0].ID, LichtBefehl{Hell: &falsch}) == nil || g.stelle("x", LichtBefehl{An: &ja}) == nil || g.stelle(l[0].ID, LichtBefehl{}) == nil {
		t.Error("ungültiger Befehl angenommen")
	}
	if n := neuesGovee(a.z); len(n.lampen) != 1 {
		t.Error("nicht gespeichert")
	}
	os.MkdirAll(filepath.Join(a.z.verz, "automationen"), 0o755)
	os.WriteFile(filepath.Join(a.z.verz, "automationen", "l.js"), []byte(`var l=licht("Kueche-LED"); log(l.istAn+" "+l.helligkeit); l.aus();`), 0o644)
	a.z.skripte = &Skripte{z: a.z}
	a.z.skripte.neuStarten()
	time.Sleep(300 * time.Millisecond)
	if z := zustand(); !strings.HasPrefix(z, "0 ") {
		t.Error("Skript schaltet nicht", z)
	}
}

// claudeNachbau antwortet der Reihe nach mit den vorgegebenen Texten.
func claudeNachbau(t testing.TB, antworten *[]regelAntwort, anfragen *[]string) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "sk-ant-test" {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
			return
		}
		if r.Method == "GET" {
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		*anfragen = append(*anfragen, string(b))
		a := (*antworten)[0]
		*antworten = (*antworten)[1:]
		j, _ := json.Marshal(map[string]any{"moeglich": a.Moeglich, "frage": a.Frage, "titel": a.Titel, "ablauf": a.Ablauf, "code": a.Code})
		json.NewEncoder(w).Encode(map[string]any{"stop_reason": "end_turn", "content": []any{map[string]any{"type": "thinking", "thinking": ""}, map[string]any{"type": "text", "text": string(j)}}})
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func TestRegelbau(t *testing.T) {
	a := bauen(t)
	a.takt()
	a.z.netz, a.z.govee, a.z.skripte = neuesNetz(a.z), neuesGovee(a.z), &Skripte{z: a.z}
	a.z.zigbee = neuesZigbee(a.z)
	a.z.govee.lampen["x"] = &Lampe{ID: "x", Name: "kueche-led"}
	b := neuerRegelbau(a.z)
	a.z.regelbau = b
	a.z.k.MeldeURL = "https://ntfy.sh/geheim"
	gut := "um(\"sonnenuntergang-30\",function(){licht(\"kueche-led\").an(); melde(\"an\")});"
	antworten := []regelAntwort{
		{Moeglich: false, Frage: "Welches Licht?"},
		{Moeglich: true, Titel: "x", Code: `um("20:00",function(){licht("gibtsnicht").an()})`},
		{Moeglich: true, Titel: "Küchenlicht: abends", Ablauf: "Geht an.\nJa\u2028boese()", Code: gut},
	}
	anfragen := []string{}
	b.url = claudeNachbau(t, &antworten, &anfragen)
	if _, err := b.beginnen("", "", "Licht an"); err == nil {
		t.Error("ohne Schlüssel angenommen")
	}
	if b.schluesselSetzen("sk-ant-falsch") == nil || b.schluesselSetzen("sk-ant-test") != nil || b.schluessel() != "sk-ant-test" {
		t.Error("Schlüsselprüfung")
	}
	warte := func(id string) Entwurf {
		for i := 0; i < 100; i++ {
			if e, _ := b.lies(id); !e.Arbeitet {
				return e
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("dauert zu lange")
		return Entwurf{}
	}
	id, err := b.beginnen("", "", "Licht abends an")
	if e := warte(id); err != nil || e.Frage != "Welches Licht?" {
		t.Fatal(err, e)
	}
	if _, err := b.uebernehmen(id); err == nil {
		t.Error("Rückfrage übernommen")
	}
	id, err = b.beginnen(id, "", "in der Küche")
	e := warte(id)
	if err != nil || e.Fehler != "" || e.Code != gut {
		t.Fatal(err, e)
	}
	if len(anfragen) != 3 || !strings.Contains(anfragen[2], "gibtsnicht“ nicht gefunden") || !strings.Contains(anfragen[0], "Thermostat Küche") ||
		strings.Contains(strings.Join(anfragen, ""), "geheim") || strings.Contains(strings.Join(anfragen, ""), "sk-ant") {
		t.Error("Anfragen", anfragen)
	}
	n, err := b.uebernehmen(id)
	if err != nil || n != "kuechenlicht-abends" {
		t.Fatal(n, err)
	}
	time.Sleep(50 * time.Millisecond)
	for _, k := range a.z.skripte.liste() {
		if k.Name == n {
			k.mu.Lock()
			kopf := regelKopf(k.Inhalt)
			if k.fehler != "" || len(k.uhren) != 1 || k.uhren[0].sonne != 2 || k.uhren[0].min != -30 || kopf.Auftrag != "Licht abends an / in der Küche" || kopf.Ablauf != "Geht an. Ja boese()" {
				t.Error(k.fehler, k.uhren, kopf)
			}
			k.mu.Unlock()
		}
	}
	antworten = []regelAntwort{{Moeglich: true, Titel: "Neu", Ablauf: "b", Code: "// Titel: alt\n" + gut}}
	id, _ = b.beginnen("", n, "früher")
	warte(id)
	if m, err := b.uebernehmen(id); err != nil || m != n || !strings.Contains(anfragen[3], "sonnenuntergang-30") {
		t.Error("Ändern", m, err)
	}
	for code, ok := range map[string]bool{
		`raum("Küche").setze(20,0); um("08:00",function(){})`: false, // schaltet beim Laden
		`log("x")`:                                                                    false, // kein Auslöser
		`alle(1,function(){while(true){}})`:                                           false,
		`um("25:00",function(){})`:                                                    false,
		`um("08:00",function(){raum("Küche").setze(99,0)})`:                           false,
		`um("08:00",function(){nach(5,function(){gibtsnicht()})})`:                    false,
		`wenn("` + badF + `","GIBTSNICHT",function(){})`:                              false,
		`um("08:00",function(){setze("` + badF + `","STATE",true)})`:                  false, // nur lesbar
		`wenn("` + badF + `","STATE",function(neu,alt){if(neu&&!alt)melde("auf")})`:   true,
		`alle(5,function(){if(sonne().dunkel&&!abwesend())raum("Bad").setze(21,30)})`: true,
		`um("sonnenaufgang+15",function(){abwesend(false)},"mo-fr")`:                  true,
	} {
		if err := a.z.skripte.probiere(code); (err == nil) != ok {
			t.Errorf("%s: %v", code, err)
		}
	}
	if a.b.zahlBefehle()+a.h.zahlBefehle() != 0 || len(a.z.hand) != 0 {
		t.Error("der Probelauf hat geschaltet")
	}
}

func TestYeelight(t *testing.T) {
	a := bauen(t)
	a.z.netz = neuesNetz(a.z)
	a.z.netz.uebernehmen([]NetzGeraet{{MAC: "78:11:DC:AB:5E:1F", Name: "LichtKueche", IP: "127.0.0.1", Da: true}}, a.zeit)
	h, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var mu sync.Mutex
	power, hell, ct, befehle := "off", "80", "4000", []string{}
	go func() {
		for {
			c, err := h.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				d := json.NewDecoder(c)
				for {
					var q struct {
						ID     int
						Method string
						Params []any
					}
					if d.Decode(&q) != nil {
						return
					}
					mu.Lock()
					erg := `"result":["ok"]`
					if q.Method == "get_prop" {
						erg = fmt.Sprintf(`"result":["%s","%s","2","%s","","0","0"]`, power, hell, ct)
					} else {
						befehle = append(befehle, fmt.Sprint(q.Method, q.Params[0]))
						switch {
						case q.Method == "set_power":
							power = q.Params[0].(string)
						case power == "off":
							erg = `"error":{"code":-5000,"message":"general error"}`
						case q.Method == "set_bright":
							hell = fmt.Sprint(q.Params[0])
						case q.Method == "set_ct_abx":
							ct = fmt.Sprint(q.Params[0])
						}
					}
					fmt.Fprintf(c, "{\"method\":\"props\",\"params\":{\"power\":\"on\"}}\r\n{\"id\":%d, %s}\r\n", q.ID, erg)
					mu.Unlock()
				}
			}()
		}
	}()
	g := neuesGovee(a.z)
	a.z.govee = g
	g.yeePort = h.Addr().(*net.TCPAddr).Port
	g.yeeSuchen()
	time.Sleep(200 * time.Millisecond)
	l := g.liste()
	if len(l) != 1 || l[0].Name != "LichtKueche" || l[0].An || l[0].Hell != 80 || l[0].Weiss != 4000 || !l[0].NurWeiss {
		t.Fatal("Suche", l)
	}
	hw, w, f, nein := 30, 2000, "#ff0000", false
	if err := g.stelle(l[0].ID, LichtBefehl{Weiss: &w, Hell: &hw}); err != nil {
		t.Fatal(err)
	}
	if x := g.liste()[0]; !x.An || x.Hell != 30 || x.Weiss != 2700 {
		t.Error("Stand", x)
	}
	if g.stelle(l[0].ID, LichtBefehl{Farbe: &f}) == nil || g.stelle(l[0].ID, LichtBefehl{}) == nil {
		t.Error("ungültiger Befehl angenommen")
	}
	if err := g.stelle(l[0].ID, LichtBefehl{An: &nein}); err != nil || g.liste()[0].An {
		t.Error("Ausschalten", err)
	}
	mu.Lock()
	befehle = nil
	mu.Unlock()
	os.MkdirAll(filepath.Join(a.z.verz, "automationen"), 0o755)
	os.WriteFile(filepath.Join(a.z.verz, "automationen", "y.js"), []byte(`var l=licht("lichtkueche"); l.an(); l.weiss(3000); l.hell(40);`), 0o644)
	a.z.skripte = &Skripte{z: a.z}
	a.z.skripte.neuStarten()
	time.Sleep(400 * time.Millisecond)
	mu.Lock()
	if s := strings.Join(befehle, " "); s != "set_poweron set_poweron set_ct_abx3000 set_poweron set_bright40" {
		t.Error("Reihenfolge", s)
	}
	mu.Unlock()
	h.Close()
	time.Sleep(20 * time.Millisecond)
	if g.stelle(l[0].ID, LichtBefehl{An: &nein}) == nil {
		t.Error("tote Lampe meldet Erfolg")
	}
}

func TestSteckdosen(t *testing.T) {
	a := bauen(t)
	a.z.netz, a.z.govee, a.z.skripte = neuesNetz(a.z), neuesGovee(a.z), &Skripte{z: a.z}
	b := neuesZigbee(a.z)
	a.z.zigbee = b
	var mu sync.Mutex
	an, offen, taub := map[string]int{}, false, map[string]bool{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/flows" && r.URL.Query().Get("id") != "stick" {
			w.WriteHeader(500)
			fmt.Fprint(w, "Unknown Herdsman ID")
			return
		}
		switch r.URL.Path {
		case "/flows":
			fmt.Fprint(w, `[{"id":"a","type":"tab"},{"id":"stick","type":"zigbee-shepherd"}]`)
		case "/zigbee-shepherd/join":
			offen = r.URL.Query().Get("permit") == "true"
		case "/zigbee-shepherd/devices":
			fmt.Fprint(w, `[{"ieeeAddr":"0x0","type":"Coordinator","interviewCompleted":true},
{"ieeeAddr":"0x9","type":"Router","modelID":"TS0502A","interviewCompleted":true,"endpoints":[{"ID":1,"inputClusters":[0,6,8,768]}]},
{"ieeeAddr":"0x1","type":"Router","modelID":"Plug Z3","interviewCompleted":true,"endpoints":[{"ID":1,"inputClusters":[0,3,4,5,6]}]},
{"ieeeAddr":"0x2","type":"Router","modelID":"Plug Z3","interviewCompleted":true,"endpoints":[{"ID":3,"inputClusters":[0,6]}]},
{"ieeeAddr":"0x3","type":"Router","interviewCompleted":false,"endpoints":[]}]`)
		case "/zigbee-shepherd/cmd":
			var h struct{ Cmd string }
			var q struct {
				CmdType, IeeeAddr, Cid, Cmd string
				Ep                          int
			}
			json.NewDecoder(r.Body).Decode(&h)
			json.Unmarshal([]byte(h.Cmd), &q)
			if taub[q.IeeeAddr] || q.Cid != "genOnOff" || q.Ep != map[string]int{"0x1": 1, "0x2": 3}[q.IeeeAddr] {
				w.WriteHeader(500)
				fmt.Fprint(w, "Timeout")
				return
			}
			if q.CmdType == "read" {
				fmt.Fprintf(w, `{"onOff":%d}`, an[q.IeeeAddr])
				return
			}
			an[q.IeeeAddr] = map[string]int{"on": 1, "off": 0}[q.Cmd]
			fmt.Fprint(w, `{}`)
		}
	}))
	defer s.Close()
	b.url = s.URL + "/"
	b.runde()
	if len(b.liste()) != 0 {
		t.Error("ohne Anlernen erkannt")
	}
	if err := b.oeffnen(); err != nil || !offen {
		t.Fatal(err)
	}
	b.runde()
	l := b.liste()
	if len(l) != 2 || l[0].Punkt+l[1].Punkt != 4 || l[0].Stumm {
		t.Fatal("erkannt", l)
	}
	b.mu.Lock()
	b.anlernen = time.Now().Add(-time.Second)
	b.mu.Unlock()
	b.runde()
	if offen || !b.anlernen.IsZero() {
		t.Error("Stick bleibt offen")
	}
	if b.ordne("0x1", "Steckdose 3", "Weihnachtsbaum") != nil || b.ordne("0x2", "steckdose 3", "") == nil || b.ordne("0x2", "Steckdose 4", "") != nil {
		t.Error("ordnen")
	}
	if err := a.z.skripte.probiere(`um("18:00",function(){steckdose("Weihnachtsbaum").an()})`); err != nil {
		t.Error(err)
	}
	if a.z.skripte.probiere(`um("18:00",function(){steckdose("Stehlampe").an()})`) == nil || !strings.Contains(neuerRegelbau(a.z).bestand(), `"daran_haengt":"Weihnachtsbaum"`) {
		t.Error("Regelbau kennt die Steckdosen nicht")
	}
	os.MkdirAll(filepath.Join(a.z.verz, "automationen"), 0o755)
	regel := func() {
		os.WriteFile(filepath.Join(a.z.verz, "automationen", "y.js"), []byte(`steckdose("weihnachtsbaum").an();`), 0o644)
		a.z.skripte.neuStarten()
		time.Sleep(300 * time.Millisecond)
	}
	stand := func() string { mu.Lock(); defer mu.Unlock(); return fmt.Sprint(an["0x1"], an["0x2"]) }
	regel()
	if stand() != "1 0" {
		t.Error("Regel schaltet nicht", stand())
	}
	// Umstecken: dieselbe Regel trifft jetzt die andere Steckdose.
	if err := b.ordne("0x2", "Steckdose 4", "weihnachtsbaum"); err != nil {
		t.Error(err)
	}
	if x := b.liste(); x[0].Zweck != "" || x[1].Zweck != "Weihnachtsbaum" {
		t.Error("Zweck doppelt", x)
	}
	b.stelle("0x1", false)
	regel()
	if stand() != "0 1" {
		t.Error("nach dem Umstecken", stand())
	}
	b.ordne("0x2", "Steckdose 4", "")
	b.stelle("0x2", false)
	regel()
	if stand() != "0 0" || a.z.skripte.liste()[0].fehler != "" {
		t.Error("nicht zugeordnet", stand())
	}
	mu.Lock()
	taub["0x1"] = true
	mu.Unlock()
	if b.stelle("0x1", true) == nil || !b.liste()[0].Stumm {
		t.Error("ausgesteckte Steckdose meldet Erfolg")
	}
	if n := neuesZigbee(a.z); len(n.liste()) != 2 || len(n.st.Zwecke) != 1 {
		t.Error("nicht gespeichert")
	}
}

func TestSensoren(t *testing.T) {
	a := bauen(t)
	a.z.netz, a.z.govee, a.z.skripte = neuesNetz(a.z), neuesGovee(a.z), &Skripte{z: a.z}
	s := neueSensoren(a.z)
	a.z.sensoren, a.z.zigbee = s, neuesZigbee(a.z)
	red := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/flows" {
			fmt.Fprint(w, `[{"id":"stick","type":"zigbee-shepherd"}]`)
			return
		}
		fmt.Fprint(w, `[{"ieeeAddr":"0xa","type":"EndDevice","modelID":"lumi.weather","interviewCompleted":true,"lastSeen":1744291833139,"meta":{"name":"Sensor.Temperatur.Balkon"},"endpoints":[{"ID":1,"clusters":{"msTemperatureMeasurement":{"attributes":{"measuredValue":-10000}},"msRelativeHumidity":{"attributes":{"measuredValue":5838}},"msPressureMeasurement":{"attributes":{"measuredValue":1003,"scale":-1,"scaledValue":10032}}}}]},
{"ieeeAddr":"0xb","type":"EndDevice","modelID":"SNZB-01P","interviewCompleted":true,"meta":{},"endpoints":[]},
{"ieeeAddr":"0xc","type":"EndDevice","modelID":"SNZB-03P","interviewCompleted":true,"meta":{"name":"Flur"},"endpoints":[{"ID":1,"clusters":{"ssIasZone":{"attributes":{"zoneType":13}}}}]},
{"ieeeAddr":"0xd","type":"EndDevice","modelID":"lumi.sensor_magnet.aq2","interviewCompleted":true,"meta":{"name":"Fenster"},"endpoints":[]},
{"ieeeAddr":"0xe","type":"EndDevice","interviewCompleted":false,"meta":{},"endpoints":[]}]`)
	}))
	defer red.Close()
	a.z.zigbee.url = red.URL + "/"
	schick := func(ieee, art, cluster, daten string) {
		r := httptest.NewRequest("POST", "/zigbee", strings.NewReader(fmt.Sprintf(`{"type":"%s","ieeeAddr":"%s","cluster":"%s","data":%s,"linkquality":80}`, art, ieee, cluster, daten)))
		w := httptest.NewRecorder()
		s.empfang(w, r)
		if w.Code != 204 {
			t.Fatal(w.Code)
		}
	}
	schick("0xa", "attributeReport", "msTemperatureMeasurement", `{"measuredValue":-230}`) // unbekannt: Heim fragt nach
	x := s.finde("temperatur balkon")
	if x == nil || x.Werte["temperatur"] != -2.3 || x.Werte["feuchte"] != 58.0 || x.Werte["druck"] != 1003.0 || len(s.liste()) != 4 {
		t.Fatal(s.liste())
	}
	schick("0xa", "attributeReport", "msTemperatureMeasurement", `{"measuredValue":-10000}`)
	schick("0xa", "attributeReport", "genBasic", `{"65281":{"1":2905,"4":5032}}`)
	if x = s.finde("0xa"); x.Werte["temperatur"] != -2.3 || x.Werte["batterie"] != 45.0 {
		t.Error(x.Werte)
	}
	os.MkdirAll(filepath.Join(a.z.verz, "automationen"), 0o755)
	os.WriteFile(filepath.Join(a.z.verz, "automationen", "y.js"), []byte(`var kalt=false;
wennSensor("Temperatur Balkon","temperatur",function(n){ if(n<0&&!kalt){kalt=true;log("frost "+n)} if(n>1)kalt=false });
wennSensor("Neuer Sensor 0xb","taste",function(t){log("taste "+t)});
wennSensor("Flur","bewegung",function(n,a){log("bewegung "+n+" "+a)});
wennSensor("Fenster","offen",function(n){log("offen "+n+" "+sensor("Fenster").offen)});`), 0o644)
	a.z.skripte.neuStarten()
	time.Sleep(200 * time.Millisecond)
	schick("0xa", "attributeReport", "msTemperatureMeasurement", `{"measuredValue":-300}`)
	schick("0xa", "attributeReport", "msTemperatureMeasurement", `{"measuredValue":-310}`)
	schick("0xb", "commandToggle", "genOnOff", `{}`)
	schick("0xb", "commandOff", "genOnOff", `[]`)
	schick("0xc", "commandStatusChangeNotification", "ssIasZone", `{"zonestatus":1}`)
	schick("0xd", "attributeReport", "genOnOff", `{"onOff":1}`)
	time.Sleep(200 * time.Millisecond)
	var k *Skript
	for _, y := range a.z.skripte.liste() {
		if y.Name == "y" {
			k = y
		}
	}
	k.mu.Lock()
	l := []string{k.fehler}
	for _, z := range k.log {
		l = append(l, z[9:])
	}
	k.mu.Unlock()
	if g := strings.Join(l, "|"); g != "|frost -3|taste einfach|taste lang|bewegung true null|offen true true" {
		t.Error(g)
	}
	for code, ok := range map[string]bool{
		`wennSensor("Temperatur Balkon","temperatur",function(n){if(n<0)melde("Frost")})`:   true,
		`wennSensor("Neuer Sensor 0xb","taste",function(t){if(t==="doppelt")gibtsnicht()})`: false,
		`wennSensor("Temperatur Balkon","offen",function(){})`:                              false,
		`wennSensor("Keller","temperatur",function(){})`:                                    false,
	} {
		if err := a.z.skripte.probiere(code); (err == nil) != ok {
			t.Errorf("%s: %v", code, err)
		}
	}
	if !strings.Contains(neuerRegelbau(a.z).bestand(), "Temperatur Balkon") {
		t.Error("Bestand ohne Sensoren")
	}
	w := httptest.NewRecorder()
	s.empfang(w, httptest.NewRequest("POST", "/zigbee", strings.NewReader("quatsch")))
	if w.Code != 400 {
		t.Error("Unsinn angenommen")
	}
}
