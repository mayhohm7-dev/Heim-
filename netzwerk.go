package main

// Geräte im Heimnetz, gelesen über die Schnittstelle TR-064 der FRITZ!Box.
// Heim liest nur und ändert an der FRITZ!Box nichts.

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Handys schlafen und verschwinden kurz: erst nach dieser Zeit gilt ein Gerät als weg.
const netzWegNach = 10 * time.Minute

type FritzKonfig struct {
	An       bool   `json:"an"`
	Adresse  string `json:"adresse"`
	Nutzer   string `json:"nutzer"`
	Passwort string `json:"passwort"`
}

type NetzGeraet struct {
	MAC      string    `json:"mac"`
	Name     string    `json:"name"`
	IP       string    `json:"ip"`
	Art      string    `json:"art"` // WLAN oder LAN
	Gast     bool      `json:"gast"`
	Zuerst   time.Time `json:"zuerst"`
	Zuletzt  time.Time `json:"zuletzt"`
	Da       bool      `json:"da"`
	Bekannt  bool      `json:"bekannt"`
	Melden   bool      `json:"melden"`   // Kommen und Gehen melden
	Behalten bool      `json:"behalten"` // beim Aufräumen verschonen
}

type Netz struct {
	mu        sync.Mutex
	z         *Zentrale
	datei     string
	Erfasst   bool                   `json:"erfasst"` // erste Bestandsaufnahme gemacht?
	Geraete   map[string]*NetzGeraet `json:"geraete"`
	fehler    string
	geprueft  time.Time
	gesichert time.Time
	anstoss   chan struct{}
}

func neuesNetz(z *Zentrale) *Netz {
	n := &Netz{z: z, datei: filepath.Join(z.verz, "netz.json"), anstoss: make(chan struct{}, 1)}
	if b, err := os.ReadFile(n.datei); err == nil {
		if err := json.Unmarshal(b, n); err != nil {
			log.Printf("Netzgeräte nicht lesbar, beginne neu: %v", err)
			n.Erfasst = false
		}
	}
	if n.Geraete == nil {
		n.Geraete = map[string]*NetzGeraet{}
	}
	return n
}

// sichern: n.mu muss gehalten werden.
func (n *Netz) sichern() {
	n.gesichert = time.Now()
	if err := speichereJSON(n.datei, n); err != nil {
		log.Printf("Netzgeräte nicht gespeichert: %v", err)
	}
}

func (n *Netz) lauf() {
	for {
		n.z.mu.Lock()
		k := n.z.k.Fritz
		n.z.mu.Unlock()
		pause := 2 * time.Minute // ohne Kennwort eine Anfrage je Gerät
		if k.Passwort != "" {
			pause = time.Minute
		}
		if k.An {
			l, err := fritzGeraete(k)
			if err != nil {
				n.mu.Lock()
				if n.fehler != err.Error() {
					log.Printf("FRITZ!Box: %v", err)
				}
				n.fehler, n.geprueft = err.Error(), time.Now()
				n.mu.Unlock()
				if errors.Is(err, errFritzAnmeldung) {
					pause = 30 * time.Minute // nicht mit falschem Kennwort anrennen
				}
			} else {
				meldungen := n.uebernehmen(l, n.z.jetzt())
				n.z.mu.Lock()
				u := n.z.k.MeldeURL
				n.z.mu.Unlock()
				for _, m := range meldungen {
					log.Print(m)
					n.z.melde(u, m)
				}
				n.z.anstossen()
			}
		}
		select {
		case <-time.After(pause):
		case <-n.anstoss:
		}
	}
}

func (n *Netz) sofort() {
	select {
	case n.anstoss <- struct{}{}:
	default:
	}
}

// uebernehmen gleicht die Liste der FRITZ!Box ab und liefert Meldungen über
// beobachtete Geräte. Unbekannte Geräte meldet die Warnliste.
func (n *Netz) uebernehmen(l []NetzGeraet, jetzt time.Time) (meldungen []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(l) == 0 {
		return nil
	}
	n.fehler, n.geprueft = "", jetzt
	erste := !n.Erfasst
	wichtig := erste
	gesehen := map[string]bool{}
	for _, e := range l {
		mac := strings.ToUpper(strings.TrimSpace(e.MAC))
		if mac == "" {
			continue // VPN-Zugänge haben keine Geräteadresse
		}
		g := n.Geraete[mac]
		if g == nil {
			if !e.Da && !erste {
				continue
			}
			g = &NetzGeraet{MAC: mac, Zuerst: jetzt, Bekannt: erste, Da: e.Da}
			n.Geraete[mac] = g
			wichtig = true
		}
		if e.Name != "" {
			g.Name = e.Name
		}
		if e.IP != "" {
			g.IP = e.IP
		}
		if !e.Da {
			continue
		}
		gesehen[mac] = true
		g.Art, g.Gast, g.Zuletzt = e.Art, e.Gast, jetzt
		if !g.Da {
			g.Da, wichtig = true, true
			if g.Melden {
				meldungen = append(meldungen, g.anzeige()+" ist jetzt im Heimnetz")
			}
		}
	}
	for mac, g := range n.Geraete {
		if g.Da && !gesehen[mac] && jetzt.Sub(g.Zuletzt) >= netzWegNach {
			g.Da, wichtig = false, true
			if g.Melden {
				meldungen = append(meldungen, g.anzeige()+" ist nicht mehr im Heimnetz")
			}
		}
	}
	n.Erfasst = true
	if wichtig || time.Since(n.gesichert) > 6*time.Hour {
		n.sichern()
	}
	if erste {
		log.Printf("FRITZ!Box: %d Geräte als bekannt übernommen", len(n.Geraete))
	}
	return meldungen
}

func (g *NetzGeraet) anzeige() string {
	if g.Name != "" {
		return g.Name
	}
	return g.MAC
}

// unbekannte liefert Warnungen für Geräte, die noch niemand bestätigt hat.
func (n *Netz) unbekannte() map[string]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	w := map[string]string{}
	for mac, g := range n.Geraete {
		if !g.Bekannt {
			ort := g.Art
			if g.Gast {
				ort = "Gastzugang"
			}
			w["netz/"+mac] = strings.TrimSpace(fmt.Sprintf("Neues Gerät im Heimnetz: %s (%s)", g.anzeige(), strings.Trim(ort+", "+g.IP, ", ")))
		}
	}
	return w
}

// aufraeumen vergisst alle bekannten Geräte, die nicht online sind. Verschont
// bleiben markierte, beobachtete und noch nicht bestätigte Geräte. Kommt ein
// vergessenes Gerät zurück, gilt es als neu.
func (n *Netz) aufraeumen() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	weg := 0
	for mac, g := range n.Geraete {
		if !g.Da && g.Bekannt && !g.Behalten && !g.Melden {
			delete(n.Geraete, mac)
			weg++
		}
	}
	if weg > 0 {
		n.sichern()
		log.Printf("Heimnetz: %d alte Geräte vergessen", weg)
	}
	return weg
}

func (n *Netz) imNetz(name string) (da, gefunden bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for mac, g := range n.Geraete {
		if strings.EqualFold(g.Name, name) || strings.EqualFold(mac, name) {
			da, gefunden = da || g.Da, true
		}
	}
	return
}

func (n *Netz) nameVon(ip string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, g := range n.Geraete {
		if g.IP == ip && g.Da {
			return g.Name
		}
	}
	return ""
}

func (n *Netz) liste() []NetzGeraet {
	n.mu.Lock()
	defer n.mu.Unlock()
	l := []NetzGeraet{}
	for _, g := range n.Geraete {
		l = append(l, *g)
	}
	sort.Slice(l, func(i, j int) bool {
		a, b := l[i], l[j]
		if a.Bekannt != b.Bekannt {
			return !a.Bekannt
		}
		if x, y := strings.ToLower(a.anzeige()), strings.ToLower(b.anzeige()); x != y {
			return x < y
		}
		return a.MAC < b.MAC
	})
	return l
}

// ---------- TR-064 ----------

var errFritzAnmeldung = errors.New("Die FRITZ!Box verlangt eine Anmeldung oder lehnt sie ab. Bitte Benutzer und Kennwort prüfen.")

var fritzAdresse = regexp.MustCompile(`^[A-Za-z0-9.-]+(:\d{1,5})?$`)

type fritz struct {
	basis            string
	nutzer, passwort string
	cl               *http.Client
	realm, nonce     string
	qop              bool
	zaehler          int
}

func fritzGeraete(k FritzKonfig) ([]NetzGeraet, error) {
	adr := k.Adresse
	if !strings.Contains(adr, ":") {
		adr += ":49000"
	}
	f := &fritz{basis: "http://" + adr, nutzer: k.Nutzer, passwort: k.Passwort,
		cl: &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 1}}}
	defer f.cl.CloseIdleConnections()
	if k.Passwort == "" {
		return f.einzeln()
	}
	if f.nutzer == "" {
		f.nutzer = f.standardNutzer()
	}
	return f.aufEinmal()
}

func fritzFehler(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return fmt.Errorf("Die FRITZ!Box antwortet nicht. Ist dort „Zugriff für Anwendungen zulassen“ eingeschaltet? (%v)", u.Err)
	}
	return err
}

// ruf führt eine Aktion aus und liefert die Felder der Antwort.
func (f *fritz) ruf(pfad, dienst, aktion, arg string) (map[string]string, error) {
	inhalt := `<?xml version="1.0" encoding="utf-8"?><s:Envelope s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/" xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:` +
		aktion + ` xmlns:u="` + dienst + `">` + arg + `</u:` + aktion + `></s:Body></s:Envelope>`
	for versuch := 0; ; versuch++ {
		req, err := http.NewRequest("POST", f.basis+pfad, strings.NewReader(inhalt))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
		req.Header["SOAPACTION"] = []string{`"` + dienst + "#" + aktion + `"`}
		if f.nonce != "" {
			req.Header.Set("Authorization", f.digest("POST", pfad))
		}
		resp, err := f.cl.Do(req)
		if err != nil {
			return nil, fritzFehler(err)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == 401 {
			if versuch > 0 || f.passwort == "" || !f.aufforderung(resp.Header.Get("WWW-Authenticate")) {
				return nil, errFritzAnmeldung
			}
			continue
		}
		felder := soapFelder(b)
		if resp.StatusCode != 200 {
			if c := felder["errorCode"]; c == "606" {
				return nil, errFritzAnmeldung
			} else if c != "" {
				return nil, fmt.Errorf("FRITZ!Box meldet Fehler %s: %s", c, felder["errorDescription"])
			}
			return nil, fmt.Errorf("FRITZ!Box antwortet mit HTTP %d", resp.StatusCode)
		}
		return felder, nil
	}
}

func soapFelder(b []byte) map[string]string {
	m := map[string]string{}
	d := xml.NewDecoder(bytes.NewReader(b))
	name, text := "", ""
	for {
		t, err := d.Token()
		if err != nil {
			return m
		}
		switch e := t.(type) {
		case xml.StartElement:
			name, text = e.Name.Local, ""
		case xml.CharData:
			text += string(e)
		case xml.EndElement:
			if e.Name.Local == name {
				m[name] = strings.TrimSpace(text)
			}
			name = ""
		}
	}
}

var digestFeld = regexp.MustCompile(`(\w+)="?([^",]+)"?`)

func (f *fritz) aufforderung(kopf string) bool {
	if !strings.HasPrefix(strings.ToLower(kopf), "digest") {
		return false
	}
	f.qop, f.zaehler = false, 0
	for _, m := range digestFeld.FindAllStringSubmatch(kopf[6:], -1) {
		switch strings.ToLower(m[1]) {
		case "realm":
			f.realm = m[2]
		case "nonce":
			f.nonce = m[2]
		case "qop":
			f.qop = true
		}
	}
	return f.nonce != ""
}

func (f *fritz) digest(methode, pfad string) string {
	md := func(s string) string { h := md5.Sum([]byte(s)); return hex.EncodeToString(h[:]) }
	a1, a2 := md(f.nutzer+":"+f.realm+":"+f.passwort), md(methode+":"+pfad)
	if !f.qop {
		return fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s", algorithm=MD5`, f.nutzer, f.realm, f.nonce, pfad, md(a1+":"+f.nonce+":"+a2))
	}
	f.zaehler++
	nc, cn := fmt.Sprintf("%08x", f.zaehler), zufall(8)
	return fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s", algorithm=MD5, qop=auth, nc=%s, cnonce="%s"`,
		f.nutzer, f.realm, f.nonce, pfad, md(a1+":"+f.nonce+":"+nc+":"+cn+":auth:"+a2), nc, cn)
}

const (
	hostsPfad   = "/upnp/control/hosts"
	hostsDienst = "urn:dslforum-org:service:Hosts:1"
)

func fritzArt(typ string) string {
	switch {
	case strings.Contains(typ, "802.11"):
		return "WLAN"
	case typ == "Ethernet":
		return "LAN"
	}
	return typ
}

func (f *fritz) einzeln() ([]NetzGeraet, error) {
	a, err := f.ruf(hostsPfad, hostsDienst, "GetHostNumberOfEntries", "")
	if err != nil {
		return nil, err
	}
	zahl, err := strconv.Atoi(a["NewHostNumberOfEntries"])
	if err != nil {
		return nil, errors.New("Die FRITZ!Box liefert keine Geräteliste.")
	}
	l := []NetzGeraet{}
	for i := 0; i < zahl && i < 1000; i++ {
		e, err := f.ruf(hostsPfad, hostsDienst, "GetGenericHostEntry", "<NewIndex>"+strconv.Itoa(i)+"</NewIndex>")
		if err != nil {
			return nil, err
		}
		l = append(l, NetzGeraet{MAC: e["NewMACAddress"], Name: e["NewHostName"], IP: e["NewIPAddress"], Art: fritzArt(e["NewInterfaceType"]), Da: e["NewActive"] == "1"})
	}
	return l, nil
}

func (f *fritz) aufEinmal() ([]NetzGeraet, error) {
	a, err := f.ruf(hostsPfad, hostsDienst, "X_AVM-DE_GetHostListPath", "")
	if err != nil {
		return nil, err
	}
	p := a["NewX_AVM-DE_HostListPath"]
	if !strings.HasPrefix(p, "/") {
		return nil, errors.New("Die FRITZ!Box liefert keine Geräteliste.")
	}
	resp, err := f.cl.Get(f.basis + p)
	if err != nil {
		return nil, errors.New("Die Geräteliste der FRITZ!Box ließ sich nicht laden.") // Adresse enthält eine Sitzung, nicht ins Protokoll
	}
	defer resp.Body.Close()
	var x struct {
		Item []struct {
			IP      string `xml:"IPAddress"`
			MAC     string `xml:"MACAddress"`
			Aktiv   string `xml:"Active"`
			Name    string `xml:"HostName"`
			Typ     string `xml:"InterfaceType"`
			Anzeige string `xml:"X_AVM-DE_FriendlyName"`
			Gast    string `xml:"X_AVM-DE_Guest"`
		} `xml:"Item"`
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("Geräteliste der FRITZ!Box: HTTP %d", resp.StatusCode)
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&x); err != nil {
		return nil, fmt.Errorf("Geräteliste der FRITZ!Box nicht lesbar: %w", err)
	}
	l := []NetzGeraet{}
	for _, i := range x.Item {
		n := i.Anzeige
		if n == "" {
			n = i.Name
		}
		l = append(l, NetzGeraet{MAC: i.MAC, Name: n, IP: i.IP, Art: fritzArt(i.Typ), Da: i.Aktiv == "1", Gast: i.Gast == "1"})
	}
	return l, nil
}

// standardNutzer: Bei Anmeldung nur mit Kennwort hat die FRITZ!Box trotzdem
// einen Benutzer (fritz1234), den sie auf Nachfrage nennt.
func (f *fritz) standardNutzer() string {
	a, err := f.ruf("/upnp/control/lanconfigsecurity", "urn:dslforum-org:service:LANConfigSecurity:1", "X_AVM-DE_GetUserList", "")
	if err != nil {
		return ""
	}
	var x struct {
		N []struct {
			Name  string `xml:",chardata"`
			Letzt string `xml:"last_user,attr"`
		} `xml:"Username"`
	}
	if xml.Unmarshal([]byte(a["NewX_AVM-DE_UserList"]), &x) != nil {
		return ""
	}
	for _, n := range x.N {
		if n.Letzt == "1" || len(x.N) == 1 {
			return n.Name
		}
	}
	return ""
}
