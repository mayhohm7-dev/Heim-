package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/icon.png
var symbol []byte

//go:embed web/index.html
var seite []byte

const pfad = "/addons/heim/"

func zufall(n int) string { b := make([]byte, n); rand.Read(b); return hex.EncodeToString(b) }

func passwortHash(p string) string {
	salz := make([]byte, 16)
	rand.Read(salz)
	k, _ := pbkdf2.Key(sha256.New, p, salz, 200000, 32)
	return hex.EncodeToString(salz) + "$" + hex.EncodeToString(k)
}
func passwortPasst(hash, p string) bool {
	s, h, ok := strings.Cut(hash, "$")
	salz, err := hex.DecodeString(s)
	if !ok || err != nil {
		return false
	}
	k, err := pbkdf2.Key(sha256.New, p, salz, 200000, 32)
	return err == nil && subtle.ConstantTimeCompare([]byte(hex.EncodeToString(k)), []byte(h)) == 1
}

type Web struct {
	z       *Zentrale
	mu      sync.Mutex
	sitz    map[string]time.Time // sha256(Token) -> gültig bis
	fehlv   int
	sperre  time.Time
	logbuch *Logbuch
}

func neuesWeb(z *Zentrale, l *Logbuch) *Web {
	w := &Web{z: z, sitz: map[string]time.Time{}, logbuch: l}
	if b, err := os.ReadFile(w.sitzDatei()); err == nil {
		json.Unmarshal(b, &w.sitz)
	}
	return w
}
func (w *Web) sitzDatei() string { return filepath.Join(w.z.verz, "sitzungen.json") }

func tokenHash(t string) string { h := sha256.Sum256([]byte(t)); return hex.EncodeToString(h[:]) }

func (w *Web) angemeldet(r *http.Request) bool {
	c, err := r.Cookie("heim")
	if err != nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return time.Now().Before(w.sitz[tokenHash(c.Value)])
}

func (w *Web) anmelden(rw http.ResponseWriter, r *http.Request) {
	t := zufall(32)
	w.mu.Lock()
	for k, b := range w.sitz {
		if time.Now().After(b) {
			delete(w.sitz, k)
		}
	}
	w.sitz[tokenHash(t)] = time.Now().Add(180 * 24 * time.Hour)
	speichereJSON(w.sitzDatei(), w.sitz)
	w.mu.Unlock()
	http.SetCookie(rw, &http.Cookie{Name: "heim", Value: t, Path: pfad, MaxAge: 180 * 86400, HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: r.Header.Get("X-Forwarded-Proto") == "https"})
}

func antwort(rw http.ResponseWriter, v any) {
	rw.Header().Set("Content-Type", "application/json; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(rw).Encode(v)
}
func ablehnen(rw http.ResponseWriter, code int, t string) {
	rw.Header().Set("Content-Type", "application/json; charset=utf-8")
	rw.WriteHeader(code)
	json.NewEncoder(rw).Encode(map[string]string{"fehler": t})
}

type anfrage struct {
	rw http.ResponseWriter
	r  *http.Request
	b  []byte
}

func (a anfrage) lies(v any) error {
	if err := json.Unmarshal(a.b, v); err != nil {
		return errors.New("Die Eingabe ist nicht lesbar.")
	}
	return nil
}

func (w *Web) handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET "+pfad+"{$}", func(rw http.ResponseWriter, r *http.Request) {
		h := rw.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-cache")
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'self'")
		rw.Write(seite)
	})
	m.HandleFunc("GET "+pfad+"api/lebt", func(rw http.ResponseWriter, r *http.Request) { antwort(rw, map[string]bool{"ok": true}) })
	m.HandleFunc("GET "+pfad+"api/start", func(rw http.ResponseWriter, r *http.Request) {
		w.z.mu.Lock()
		neu := w.z.k.PasswortHash == ""
		w.z.mu.Unlock()
		antwort(rw, map[string]any{"einrichten": neu, "angemeldet": w.angemeldet(r)})
	})
	m.HandleFunc("GET "+pfad+"manifest.json", func(rw http.ResponseWriter, r *http.Request) {
		antwort(rw, map[string]any{"name": "Heim", "short_name": "Heim", "start_url": pfad, "display": "standalone", "background_color": "#eef1f0", "theme_color": "#eef1f0",
			"icons": []any{map[string]any{"src": "icon.png", "sizes": "512x512", "type": "image/png", "purpose": "any maskable"}}})
	})
	m.HandleFunc("GET "+pfad+"icon.png", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "image/png")
		rw.Header().Set("Cache-Control", "max-age=86400")
		rw.Write(symbol)
	})
	post := func(name string, offen bool, f func(anfrage) (any, error)) {
		m.HandleFunc("POST "+pfad+"api/"+name, func(rw http.ResponseWriter, r *http.Request) {
			// Fremde Seiten können diesen Kopf nicht ohne Erlaubnis setzen.
			if r.Header.Get("X-Heim") != "1" {
				ablehnen(rw, 403, "Aufruf abgelehnt.")
				return
			}
			if !offen && !w.angemeldet(r) {
				ablehnen(rw, 401, "Bitte anmelden.")
				return
			}
			b := make([]byte, 0)
			dec := http.MaxBytesReader(rw, r.Body, 1<<20)
			buf := make([]byte, 8192)
			for {
				n, err := dec.Read(buf)
				b = append(b, buf[:n]...)
				if err != nil {
					break
				}
			}
			v, err := f(anfrage{rw, r, b})
			if err != nil {
				ablehnen(rw, 400, err.Error())
				return
			}
			if v == nil {
				v = map[string]bool{"ok": true}
			}
			antwort(rw, v)
		})
	}
	get := func(name string, f func(url.Values) (any, error)) {
		m.HandleFunc("GET "+pfad+"api/"+name, func(rw http.ResponseWriter, r *http.Request) {
			if !w.angemeldet(r) {
				ablehnen(rw, 401, "Bitte anmelden.")
				return
			}
			v, err := f(r.URL.Query())
			if err != nil {
				ablehnen(rw, 400, err.Error())
				return
			}
			antwort(rw, v)
		})
	}
	w.zugang(post)
	w.heizung(get, post)
	w.geraete(get, post)
	w.system(get, post)
	w.netzwerk(get, post)
	w.licht(get, post)
	w.regeln(get, post)
	w.steckdosen(get, post)
	w.sensoren(get, post)
	return m
}

type postF func(string, bool, func(anfrage) (any, error))
type getF func(string, func(url.Values) (any, error))

func (w *Web) zugang(post postF) {
	z := w.z
	post("einrichten", true, func(a anfrage) (any, error) {
		var q struct{ Passwort string }
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		if len(q.Passwort) < 8 {
			return nil, errors.New("Das Passwort braucht mindestens 8 Zeichen.")
		}
		h := passwortHash(q.Passwort)
		z.mu.Lock()
		if z.k.PasswortHash != "" {
			z.mu.Unlock()
			return nil, errors.New("Es gibt schon ein Passwort.")
		}
		z.k.PasswortHash = h
		err := z.speichern()
		z.mu.Unlock()
		if err != nil {
			return nil, err
		}
		w.anmelden(a.rw, a.r)
		return nil, nil
	})
	post("anmelden", true, func(a anfrage) (any, error) {
		var q struct{ Passwort string }
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		w.mu.Lock()
		gesperrt := time.Now().Before(w.sperre)
		w.mu.Unlock()
		if gesperrt {
			return nil, errors.New("Zu viele Fehlversuche, bitte eine Minute warten.")
		}
		z.mu.Lock()
		h := z.k.PasswortHash
		z.mu.Unlock()
		if !passwortPasst(h, q.Passwort) {
			w.mu.Lock()
			if w.fehlv++; w.fehlv >= 5 {
				w.fehlv, w.sperre = 0, time.Now().Add(time.Minute)
			}
			w.mu.Unlock()
			return nil, errors.New("Das Passwort stimmt nicht.")
		}
		w.mu.Lock()
		w.fehlv = 0
		w.mu.Unlock()
		w.anmelden(a.rw, a.r)
		return nil, nil
	})
	post("abmelden", false, func(a anfrage) (any, error) {
		c, _ := a.r.Cookie("heim")
		w.mu.Lock()
		delete(w.sitz, tokenHash(c.Value))
		speichereJSON(w.sitzDatei(), w.sitz)
		w.mu.Unlock()
		return nil, nil
	})
	post("passwort", false, func(a anfrage) (any, error) {
		var q struct{ Alt, Neu string }
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		z.mu.Lock()
		h := z.k.PasswortHash
		z.mu.Unlock()
		if !passwortPasst(h, q.Alt) {
			return nil, errors.New("Das bisherige Passwort stimmt nicht.")
		}
		if len(q.Neu) < 8 {
			return nil, errors.New("Das Passwort braucht mindestens 8 Zeichen.")
		}
		h = passwortHash(q.Neu)
		z.mu.Lock()
		z.k.PasswortHash = h
		err := z.speichern()
		z.mu.Unlock()
		w.mu.Lock()
		w.sitz = map[string]time.Time{}
		w.mu.Unlock()
		w.anmelden(a.rw, a.r)
		return nil, err
	})
}

type raumAnsicht struct {
	Raum
	Ist        *float64  `json:"ist"`
	Soll       *float64  `json:"soll"`
	Ventil     *float64  `json:"ventil"`
	Feuchte    *float64  `json:"feuchte"`
	Ziel       float64   `json:"ziel"`
	Grund      string    `json:"grund"`
	Bis        time.Time `json:"bis"`
	Hand       bool      `json:"hand"`
	FensterAuf bool      `json:"fensterAuf"`
	Unterwegs  bool      `json:"unterwegs"`
	Stumm      bool      `json:"stumm"` // kein Thermostat des Raums ist erreichbar
}

func (w *Web) heizung(get getF, post postF) {
	z := w.z
	get("zustand", func(url.Values) (any, error) {
		z.mu.Lock()
		defer z.mu.Unlock()
		rs := []raumAnsicht{}
		for i := range z.k.Raeume {
			r := z.k.Raeume[i]
			m := z.messwerte(&r)
			v := raumAnsicht{Raum: r, Ist: m.Ist, Soll: m.Soll, Ventil: m.Ventil, Feuchte: m.Feuchte, Hand: z.hand[r.ID] != nil}
			if st := z.raum[r.ID]; st != nil {
				v.Ziel, v.Grund, v.Bis, v.FensterAuf = st.ziel, st.grund, st.bis, !st.fensterSeit.IsZero()
			}
			z.ccu.mu.RLock()
			v.Stumm = len(r.Thermostate) > 0
			for _, a := range r.Thermostate {
				if t := z.ccu.kanaele[a]; t != nil && !z.ccu.unerreichbar(t) {
					v.Stumm = false
				}
			}
			z.ccu.mu.RUnlock()
			v.Unterwegs = r.Aktiv && m.Soll != nil && !gleich(*m.Soll, v.Ziel)
			rs = append(rs, v)
		}
		ws := []*Warnung{}
		for _, x := range z.warnungen {
			ws = append(ws, x)
		}
		sort.Slice(ws, func(i, j int) bool { return ws[i].Seit.After(ws[j].Seit) })
		ds := []map[string]any{}
		z.ccu.mu.RLock()
		for _, d := range z.ccu.dienste {
			ds = append(ds, map[string]any{"name": d.Name, "verbunden": d.verbunden, "fehlt": d.fehlt, "fehler": d.fehler})
		}
		z.ccu.mu.RUnlock()
		return map[string]any{"raeume": rs, "warnungen": ws, "dienste": ds, "weg": z.k.Weg, "wegTemp": z.k.WegTemp,
			"urlaub": z.k.Urlaub, "heizungAus": z.k.HeizungAus, "version": version, "jetzt": z.jetzt().In(z.k.zone()).Format(time.RFC3339)}, nil
	})
	post("soll", false, func(a anfrage) (any, error) {
		var q struct {
			ID      string
			Temp    float64
			Minuten int
		}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		if q.Minuten < 0 || q.Minuten > 14*24*60 {
			return nil, errors.New("Die Dauer liegt außerhalb des erlaubten Bereichs.")
		}
		return nil, z.setzeHand(q.ID, q.Temp, q.Minuten, "Von Hand")
	})
	post("zeitplan", false, func(a anfrage) (any, error) {
		var q struct{ ID string }
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		z.handLoeschen(q.ID)
		return nil, nil
	})
	post("modus", false, func(a anfrage) (any, error) {
		z.mu.Lock()
		defer z.mu.Unlock()
		q := struct {
			Weg, HeizungAus *bool
			WegTemp         *float64
			Urlaub          *Urlaub
		}{}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		if q.WegTemp != nil && (*q.WegTemp < tempMin || *q.WegTemp > tempMax) || q.Urlaub != nil && (q.Urlaub.Temp < tempMin || q.Urlaub.Temp > tempMax) {
			return nil, errors.New("Die Temperatur muss zwischen 5 und 30 °C liegen.")
		}
		if q.Urlaub != nil && (q.Urlaub.Von != "" || q.Urlaub.Bis != "") {
			v, a := ortszeit(q.Urlaub.Von, z.k.zone())
			b, c := ortszeit(q.Urlaub.Bis, z.k.zone())
			if !a || !c || !b.After(v) {
				return nil, errors.New("Das Ende des Urlaubs muss nach dem Beginn liegen.")
			}
		}
		if q.WegTemp != nil {
			z.k.WegTemp = *q.WegTemp
		}
		if q.Urlaub != nil {
			z.k.Urlaub = *q.Urlaub
		}
		if q.HeizungAus != nil {
			z.k.HeizungAus = *q.HeizungAus
		}
		if q.Weg != nil {
			if *q.Weg && !z.k.Weg {
				z.hand = map[string]*Handwert{}
				z.handSpeichern()
			}
			z.k.Weg = *q.Weg
		}
		z.anstossen()
		return nil, z.speichern()
	})
	post("raum", false, func(a anfrage) (any, error) {
		var r Raum
		if err := a.lies(&r); err != nil {
			return nil, err
		}
		r.Name = strings.TrimSpace(r.Name)
		if r.ID == "" {
			n := neuerRaum(r.Name)
			n.Thermostate, n.Fenster = r.Thermostate, r.Fenster
			r = n
		}
		if err := r.pruefen(); err != nil {
			return nil, err
		}
		if r.Thermostate == nil {
			r.Thermostate = []string{}
		}
		if r.Fenster == nil {
			r.Fenster = []string{}
		}
		z.mu.Lock()
		defer z.mu.Unlock()
		z.ccu.mu.RLock()
		for _, t := range r.Thermostate {
			if k := z.ccu.kanaele[t]; k != nil && !k.istThermostat() {
				z.ccu.mu.RUnlock()
				return nil, fmt.Errorf("%s ist kein Thermostat.", t)
			}
		}
		z.ccu.mu.RUnlock()
		for i := range z.k.Raeume {
			o := &z.k.Raeume[i]
			if o.ID == r.ID {
				continue
			}
			if strings.EqualFold(o.Name, r.Name) {
				return nil, errors.New("Diesen Raumnamen gibt es schon.")
			}
			for _, t := range r.Thermostate { // ein Thermostat gehört in genau einen Raum
				for _, u := range o.Thermostate {
					if t == u {
						return nil, fmt.Errorf("Das Thermostat %s gehört schon zu %s.", t, o.Name)
					}
				}
			}
		}
		var alt []string
		if o := z.raumMit(r.ID); o != nil {
			if o.Aktiv {
				for _, t := range o.Thermostate {
					bleibt := false
					for _, u := range r.Thermostate {
						bleibt = bleibt || (t == u && r.Aktiv)
					}
					if !bleibt {
						alt = append(alt, t)
					}
				}
			}
			*o = r
		} else {
			z.k.Raeume = append(z.k.Raeume, r)
		}
		z.freigeben(alt)
		z.anstossen()
		return map[string]string{"id": r.ID}, z.speichern()
	})
	post("raum-loeschen", false, func(a anfrage) (any, error) {
		var q struct{ ID string }
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		z.mu.Lock()
		defer z.mu.Unlock()
		if len(z.k.Raeume) == 1 {
			return nil, errors.New("Der letzte Raum lässt sich nicht löschen.")
		}
		for i := range z.k.Raeume {
			if z.k.Raeume[i].ID == q.ID {
				if z.k.Raeume[i].Aktiv {
					z.freigeben(z.k.Raeume[i].Thermostate)
				}
				z.k.Raeume = append(z.k.Raeume[:i], z.k.Raeume[i+1:]...)
				delete(z.hand, q.ID)
				delete(z.raum, q.ID)
				z.handSpeichern()
				break
			}
		}
		return nil, z.speichern()
	})
	get("verlauf", func(q url.Values) (any, error) {
		h, _ := strconv.Atoi(q.Get("stunden"))
		if h < 1 || h > verlaufTage*24 {
			h = 24
		}
		return z.verlauf.lesen(q.Get("raum"), h), nil
	})
}

// freigeben gibt Thermostate an ihr eigenes Wochenprogramm zurück; z.mu wird gehalten.
func (z *Zentrale) freigeben(adr []string) {
	for _, a := range adr {
		delete(z.thermo, a)
		go z.ccu.eigenbetrieb(a)
	}
}

func (w *Web) geraete(get getF, post postF) {
	z := w.z
	get("geraete", func(url.Values) (any, error) {
		type kan struct {
			Adresse     string         `json:"adresse"`
			Typ         string         `json:"typ"`
			Name        string         `json:"name"`
			Werte       map[string]any `json:"werte"`
			Thermostat  bool           `json:"thermostat"`
			FensterKont bool           `json:"fenster"`
		}
		type ger struct {
			Adresse string    `json:"adresse"`
			Typ     string    `json:"typ"`
			Name    string    `json:"name"`
			Dienst  string    `json:"dienst"`
			Zuletzt time.Time `json:"zuletzt"`
			Kanaele []kan     `json:"kanaele"`
		}
		z.mu.Lock()
		defer z.mu.Unlock()
		z.ccu.mu.RLock()
		defer z.ccu.mu.RUnlock()
		m := map[string]*ger{}
		for a, k := range z.ccu.kanaele {
			g := m[k.Geraet]
			if g == nil {
				g = &ger{Adresse: k.Geraet, Typ: k.GerTyp, Dienst: k.Dienst}
				m[k.Geraet] = g
			}
			werte := map[string]any{}
			for dp, v := range k.Werte {
				werte[dp] = v
				if k.Zeit[dp].After(g.Zuletzt) {
					g.Zuletzt = k.Zeit[dp]
				}
			}
			if g.Name == "" || strings.HasSuffix(a, ":1") {
				g.Name = z.geraetName(k)
			}
			g.Kanaele = append(g.Kanaele, kan{a, k.Typ, k.Name, werte, k.istThermostat(), k.istFenster()})
		}
		l := []*ger{}
		for _, g := range m {
			sort.Slice(g.Kanaele, func(i, j int) bool {
				a, b := g.Kanaele[i].Adresse, g.Kanaele[j].Adresse
				return len(a) < len(b) || len(a) == len(b) && a < b
			})
			l = append(l, g)
		}
		sort.Slice(l, func(i, j int) bool { return l[i].Name+l[i].Adresse < l[j].Name+l[j].Adresse })
		return l, nil
	})
	get("beschreibung", func(q url.Values) (any, error) { return z.ccu.beschreibung(q.Get("kanal")) })
	post("setze", false, func(a anfrage) (any, error) {
		var q struct {
			Kanal, DP string
			Wert      any
		}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		return nil, z.ccu.setze(q.Kanal, q.DP, q.Wert)
	})
	post("name", false, func(a anfrage) (any, error) {
		var q struct{ Geraet, Name string }
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		z.mu.Lock()
		defer z.mu.Unlock()
		if q.Name = strings.TrimSpace(q.Name); q.Name == "" {
			delete(z.k.Namen, q.Geraet)
		} else {
			z.k.Namen[q.Geraet] = q.Name
		}
		return nil, z.speichern()
	})
}

func (w *Web) system(get getF, post postF) {
	z := w.z
	get("skripte", func(url.Values) (any, error) {
		l := []map[string]any{}
		for _, k := range z.skripte.liste() {
			k.mu.Lock()
			kopf := regelKopf(k.Inhalt)
			l = append(l, map[string]any{"titel": kopf.Titel, "auftrag": kopf.Auftrag, "ablauf": kopf.Ablauf, "name": k.Name, "inhalt": k.Inhalt, "geliefert": k.Geliefer, "an": k.vm != nil, "fehler": k.fehler, "log": append([]string{}, k.log...)})
			k.mu.Unlock()
		}
		return l, nil
	})
	post("skript", false, func(a anfrage) (any, error) {
		var q struct {
			Name     string
			Inhalt   *string
			An       *bool
			Loeschen bool
		}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		if !skriptName.MatchString(q.Name) {
			return nil, errors.New("Der Name darf nur Kleinbuchstaben, Ziffern und Bindestriche enthalten.")
		}
		d := filepath.Join(z.skripte.verz(), q.Name+".js")
		if q.Loeschen {
			if err := os.Remove(d); err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		} else if q.Inhalt != nil {
			if err := schreibeSicher(d, []byte(*q.Inhalt), 0o600); err != nil {
				return nil, err
			}
		}
		z.mu.Lock()
		if q.Loeschen {
			delete(z.k.SkriptAus, q.Name)
		} else if q.An != nil {
			z.k.SkriptAus[q.Name] = !*q.An
		}
		err := z.speichern()
		z.mu.Unlock()
		z.skripte.neuStarten()
		return nil, err
	})
	get("system", func(url.Values) (any, error) {
		u := z.update
		u.mu.Lock()
		up := map[string]any{"version": version, "neueste": u.neueste, "notiz": u.notiz, "geprueft": u.geprueft, "fehler": u.fehler,
			"gesperrt": u.gesperrt(u.neueste), "moeglich": u.basis != "", "gespeichert": u.vorhanden()}
		u.mu.Unlock()
		z.mu.Lock()
		defer z.mu.Unlock()
		up["repo"], up["auto"], up["tokenDa"] = z.k.Update.Repo, z.k.Update.Auto, z.k.Update.Token != ""
		return map[string]any{"update": up, "meldeUrl": z.k.MeldeURL, "meldeFehler": z.meldeErr, "log": w.logbuch.zeilen()}, nil
	})
	post("einstellungen", false, func(a anfrage) (any, error) {
		var q struct {
			Repo, Token, MeldeURL *string
			Auto                  *bool
		}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		if q.Repo != nil {
			*q.Repo = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(*q.Repo), "https://github.com/"), "/")
			if *q.Repo != "" && !repoMuster.MatchString(*q.Repo) {
				return nil, errors.New("Das Repo bitte als Konto/Name angeben.")
			}
		}
		if q.MeldeURL != nil && *q.MeldeURL != "" {
			if u, err := url.Parse(*q.MeldeURL); err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" {
				return nil, errors.New("Die Meldeadresse muss mit https:// beginnen.")
			}
		}
		z.mu.Lock()
		defer z.mu.Unlock()
		if q.Repo != nil {
			z.k.Update.Repo = *q.Repo
		}
		if q.Token != nil {
			z.k.Update.Token = strings.TrimSpace(*q.Token)
		}
		if q.Auto != nil {
			z.k.Update.Auto = *q.Auto
		}
		if q.MeldeURL != nil {
			z.k.MeldeURL = *q.MeldeURL
		}
		return nil, z.speichern()
	})
	post("update", false, func(a anfrage) (any, error) { return nil, z.update.pruefen(true) })
	post("zurueck", false, func(a anfrage) (any, error) { return nil, z.update.zurueck() })
	post("testmeldung", false, func(a anfrage) (any, error) {
		z.mu.Lock()
		u := z.k.MeldeURL
		z.mu.Unlock()
		if u == "" {
			return nil, errors.New("Es ist keine Meldeadresse eingetragen.")
		}
		return nil, z.melde(u, "Testmeldung von der CCU3")
	})
}

func (w *Web) netzwerk(get getF, post postF) {
	z, n := w.z, w.z.netz
	get("netz", func(url.Values) (any, error) {
		l := n.liste()
		z.mu.Lock()
		f, meldeDa := z.k.Fritz, z.k.MeldeURL != ""
		z.mu.Unlock()
		n.mu.Lock()
		defer n.mu.Unlock()
		return map[string]any{"geraete": l, "fehler": n.fehler, "geprueft": n.geprueft, "erfasst": n.Erfasst, "meldeDa": meldeDa,
			"an": f.An, "adresse": f.Adresse, "nutzer": f.Nutzer, "passwortDa": f.Passwort != ""}, nil
	})
	post("netz-geraet", false, func(a anfrage) (any, error) {
		var q struct {
			MAC                       string
			Bekannt, Melden, Behalten *bool
			Loeschen                  bool
		}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		g := n.Geraete[q.MAC]
		if g == nil {
			return nil, errors.New("Dieses Gerät ist nicht mehr in der Liste.")
		}
		if q.Bekannt != nil {
			g.Bekannt = *q.Bekannt
		}
		if q.Melden != nil {
			g.Melden = *q.Melden
		}
		if q.Behalten != nil {
			g.Behalten = *q.Behalten
		}
		if q.Loeschen {
			delete(n.Geraete, q.MAC)
		}
		n.sichern()
		z.anstossen()
		return nil, nil
	})
	post("netz-aufraeumen", false, func(a anfrage) (any, error) {
		return map[string]int{"entfernt": n.aufraeumen()}, nil
	})
	post("fritz", false, func(a anfrage) (any, error) {
		var q struct {
			An              bool
			Adresse, Nutzer string
			Passwort        *string
		}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		q.Adresse = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(q.Adresse), "http://"), "/")
		if !fritzAdresse.MatchString(q.Adresse) {
			return nil, errors.New("Die Adresse bitte wie fritz.box oder 192.168.178.1 eingeben.")
		}
		z.mu.Lock()
		defer z.mu.Unlock()
		f := &z.k.Fritz
		if q.Adresse != f.Adresse && q.Passwort == nil {
			f.Passwort = "" // Kennwort nie ungefragt an ein anderes Gerät schicken
		}
		f.An, f.Adresse, f.Nutzer = q.An, q.Adresse, strings.TrimSpace(q.Nutzer)
		if q.Passwort != nil {
			f.Passwort = *q.Passwort
		}
		n.sofort()
		return nil, z.speichern()
	})
}

func (w *Web) licht(get getF, post postF) {
	g := w.z.govee
	get("licht", func(url.Values) (any, error) {
		l := g.liste()
		g.mu.Lock()
		defer g.mu.Unlock()
		return map[string]any{"lampen": l, "fehler": g.fehler, "jetzt": time.Now()}, nil
	})
	post("licht", false, func(a anfrage) (any, error) {
		var q struct {
			ID string
			LichtBefehl
		}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		return nil, g.stelle(q.ID, q.LichtBefehl)
	})
	post("licht-suchen", false, func(a anfrage) (any, error) {
		g.suchen(true)
		time.Sleep(2500 * time.Millisecond)
		return map[string]int{"gefunden": len(g.liste())}, nil
	})
	post("licht-aendern", false, func(a anfrage) (any, error) {
		var q struct {
			ID, Name string
			Loeschen bool
		}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		q.Name = strings.TrimSpace(q.Name)
		g.mu.Lock()
		defer g.mu.Unlock()
		l := g.lampen[q.ID]
		switch {
		case l == nil:
			return nil, errors.New("Diese Lampe ist nicht bekannt.")
		case q.Loeschen:
			delete(g.lampen, q.ID)
		case q.Name == "" || len(q.Name) > 80:
			return nil, errors.New("Die Lampe braucht einen Namen (höchstens 80 Zeichen).")
		default:
			l.Name = q.Name
		}
		g.sichern()
		return nil, nil
	})
}

func (w *Web) regeln(get getF, post postF) {
	b := w.z.regelbau
	get("regelbau", func(url.Values) (any, error) { return map[string]bool{"schluesselDa": b.schluessel() != ""}, nil })
	post("regelbau-schluessel", false, func(a anfrage) (any, error) {
		var q struct{ Schluessel string }
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		return nil, b.schluesselSetzen(q.Schluessel)
	})
	post("regel-text", false, func(a anfrage) (any, error) {
		var q struct{ ID, Name, Text string }
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		id, err := b.beginnen(q.ID, q.Name, q.Text)
		return map[string]string{"id": id}, err
	})
	get("regel-entwurf", func(q url.Values) (any, error) { return b.lies(q.Get("id")) })
	post("regel-uebernehmen", false, func(a anfrage) (any, error) {
		var q struct{ ID string }
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		n, err := b.uebernehmen(q.ID)
		return map[string]string{"name": n}, err
	})
}
