package main

// Automationen in JavaScript. Jede Datei läuft für sich; ein Fehler hält nur
// diese eine an.

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
)

//go:embed automationen/*.js
var mitgeliefert embed.FS

const skriptLaufzeit = 2 * time.Second

type Skript struct {
	Name     string
	Inhalt   string
	Geliefer bool // kommt aus dem Repo
	mu       sync.Mutex
	vm       *goja.Runtime
	auftrag  chan func() error
	ende     chan struct{}
	horcher  []horcher
	sensoren []horcher
	uhren    []uhr
	fehler   string
	log      []string
	befehle  []time.Time
}
type horcher struct {
	kanal, dp string
	name      string
	fn        goja.Callable
}
type uhr struct {
	min     int
	sonne   int // 0 = feste Uhrzeit, 1 = Aufgang, 2 = Untergang; min zählt dann ab dort
	tage    [7]bool
	fn      goja.Callable
	zuletzt string
}

type Skripte struct {
	mu   sync.Mutex
	z    *Zentrale
	alle map[string]*Skript

	sonneMu    sync.Mutex
	auf, unter int // Minuten seit Mitternacht
}

var sonnenMuster = regexp.MustCompile(`^sonnen(aufgang|untergang)([+-]\d{1,3})?$`)

func uhrLesen(zeit string, tage goja.Value) (u uhr, err error) {
	if m := sonnenMuster.FindStringSubmatch(zeit); m != nil {
		u.sonne = 1
		if m[1] == "untergang" {
			u.sonne = 2
		}
		u.min, _ = strconv.Atoi(m[2])
	} else if uhrzeitMuster.MatchString(zeit) {
		u.min = minuten(zeit)
	} else {
		return u, fmt.Errorf("Uhrzeit nicht erkannt: %s (Beispiele: 06:30, sonnenuntergang-30)", zeit)
	}
	ts := ""
	if tage != nil && !goja.IsUndefined(tage) && !goja.IsNull(tage) {
		ts = tage.String()
	}
	u.tage, err = tageLesen(ts)
	return u, err
}

// sonneLesen fragt die CCU, die ihren Standort aus der Systemsteuerung kennt.
func (s *Skripte) sonneLesen() {
	t, err := s.z.ccu.rega(`WriteLine("S" # system.SunriseTime("%H:%M") # system.SunsetTime("%H:%M"));`)
	if err != nil || len(t) < 11 || t[0] != 'S' || !uhrzeitMuster.MatchString(t[1:6]) || !uhrzeitMuster.MatchString(t[6:11]) {
		return // der letzte Stand bleibt gültig
	}
	s.sonneMu.Lock()
	s.auf, s.unter = minuten(t[1:6]), minuten(t[6:11])
	s.sonneMu.Unlock()
}

// sonnenZeiten nimmt mittlere Werte, solange die CCU noch nichts geliefert hat.
func (s *Skripte) sonnenZeiten() (auf, unter int) {
	s.sonneMu.Lock()
	defer s.sonneMu.Unlock()
	if s.unter == 0 {
		return 7 * 60, 19 * 60
	}
	return s.auf, s.unter
}

func (s *Skripte) sonneWerte() map[string]any {
	a, u := s.sonnenZeiten()
	s.z.mu.Lock()
	t := s.z.jetzt().In(s.z.k.zone())
	s.z.mu.Unlock()
	m := t.Hour()*60 + t.Minute()
	h := func(m int) string { return fmt.Sprintf("%02d:%02d", m/60, m%60) }
	return map[string]any{"aufgang": h(a), "untergang": h(u), "dunkel": m < a || m >= u}
}

// raumWerte ist die Momentaufnahme eines Raums für Regeln, nil wenn es ihn nicht gibt.
func (z *Zentrale) raumWerte(name string) map[string]any {
	z.mu.Lock()
	defer z.mu.Unlock()
	for i := range z.k.Raeume {
		r := z.k.Raeume[i]
		if !strings.EqualFold(r.Name, name) {
			continue
		}
		m := z.messwerte(&r)
		erg := map[string]any{"id": r.ID, "name": r.Name, "ist": nil, "soll": nil, "ventil": nil, "feuchte": nil, "fensterOffen": false}
		for n, p := range map[string]*float64{"ist": m.Ist, "soll": m.Soll, "ventil": m.Ventil, "feuchte": m.Feuchte} {
			if p != nil {
				erg[n] = *p
			}
		}
		if st := z.raum[r.ID]; st != nil {
			erg["fensterOffen"] = !st.fensterSeit.IsZero()
		}
		return erg
	}
	return nil
}

var skriptName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

func (s *Skripte) verz() string { return filepath.Join(s.z.verz, "automationen") }

func (s *Skripte) lesen() map[string]*Skript {
	m := map[string]*Skript{}
	ein, _ := mitgeliefert.ReadDir("automationen")
	for _, e := range ein {
		b, _ := mitgeliefert.ReadFile("automationen/" + e.Name())
		n := strings.TrimSuffix(e.Name(), ".js")
		m[n] = &Skript{Name: n, Inhalt: string(b), Geliefer: true}
	}
	eigene, _ := filepath.Glob(filepath.Join(s.verz(), "*.js"))
	for _, d := range eigene {
		if b, err := os.ReadFile(d); err == nil {
			n := strings.TrimSuffix(filepath.Base(d), ".js")
			m[n] = &Skript{Name: n, Inhalt: string(b)} // eigene Fassung geht vor
		}
	}
	return m
}

func (s *Skripte) neuStarten() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.alle {
		k.stopp()
	}
	s.alle = s.lesen()
	s.z.mu.Lock()
	aus := map[string]bool{}
	for n, sk := range s.alle {
		a, gesetzt := s.z.k.SkriptAus[n]
		aus[n] = a || (!gesetzt && sk.Geliefer) // Beispiele starten ausgeschaltet
	}
	s.z.mu.Unlock()
	for n, k := range s.alle {
		if !aus[n] {
			k.start(s.z)
		}
	}
}

func (s *Skripte) liste() []*Skript {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := []*Skript{}
	for _, k := range s.alle {
		l = append(l, k)
	}
	sort.Slice(l, func(i, j int) bool { return l[i].Name < l[j].Name })
	return l
}

func (s *Skripte) ereignis(e Ereignis) {
	for _, k := range s.liste() {
		k.mu.Lock()
		hs := append([]horcher(nil), k.horcher...)
		k.mu.Unlock()
		for _, h := range hs {
			if h.dp != e.DP {
				continue
			}
			kanal := h.kanal
			if kanal == "" {
				kanal = s.z.finde(h.name, h.dp)
			}
			if kanal != e.Kanal {
				continue
			}
			k.gib(func() error {
				_, err := h.fn(goja.Undefined(), k.vm.ToValue(e.Wert), k.vm.ToValue(e.Alt))
				return err
			})
		}
	}
}

func (s *Skripte) sensorEreignis(id, wert string, neu, alt any) {
	for _, k := range s.liste() {
		k.mu.Lock()
		hs := append([]horcher(nil), k.sensoren...)
		k.mu.Unlock()
		for _, h := range hs {
			if h.dp != wert {
				continue
			}
			if x := s.z.sensoren.finde(h.name); x == nil || x.ID != id {
				continue
			}
			k.gib(func() error {
				_, err := h.fn(goja.Undefined(), k.vm.ToValue(neu), k.vm.ToValue(alt))
				return err
			})
		}
	}
}

func (z *Zentrale) finde(name, dp string) string {
	z.mu.Lock()
	n := map[string]string{}
	for a, b := range z.k.Namen {
		n[a] = b
	}
	z.mu.Unlock()
	return z.ccu.finde(name, dp, n)
}

func (s *Skripte) uhrLauf() {
	var gelesen time.Time
	for {
		if time.Since(gelesen) > time.Hour {
			gelesen = time.Now()
			go s.sonneLesen()
		}
		time.Sleep(5 * time.Second)
		s.z.mu.Lock()
		t := s.z.jetzt().In(s.z.k.zone())
		s.z.mu.Unlock()
		stempel := t.Format("2006-01-02 15:04")
		auf, unter := s.sonnenZeiten()
		for _, k := range s.liste() {
			k.mu.Lock()
			for i := range k.uhren {
				u := &k.uhren[i]
				min := u.min + []int{0, auf, unter}[u.sonne]
				if min == t.Hour()*60+t.Minute() && u.tage[(int(t.Weekday())+6)%7] && u.zuletzt != stempel {
					u.zuletzt = stempel
					fn := u.fn
					go k.gib(func() error { _, err := fn(goja.Undefined()); return err })
				}
			}
			k.mu.Unlock()
		}
	}
}

func (k *Skript) notiz(t string) {
	k.mu.Lock()
	k.log = append(k.log, time.Now().Format("15:04:05 ")+t)
	if len(k.log) > 50 {
		k.log = k.log[len(k.log)-50:]
	}
	k.mu.Unlock()
}

func (k *Skript) gib(f func() error) {
	if k.auftrag == nil {
		return
	}
	select {
	case k.auftrag <- f:
	case <-k.ende:
	default:
		k.notiz("überlastet, ein Ereignis ausgelassen")
	}
}

func (k *Skript) stopp() {
	if k.ende != nil {
		close(k.ende)
		k.vm.Interrupt("angehalten")
	}
}

func (k *Skript) ausfuehren(f func() error) (ok bool) {
	k.vm.ClearInterrupt()
	t := time.AfterFunc(skriptLaufzeit, func() { k.vm.Interrupt("läuft länger als 2 Sekunden, abgebrochen") })
	defer t.Stop()
	defer func() {
		if r := recover(); r != nil {
			k.fehlerMelden(fmt.Errorf("%v", r))
			ok = false
		}
	}()
	if err := f(); err != nil {
		k.fehlerMelden(err)
		return false
	}
	return true
}

func (k *Skript) fehlerMelden(err error) {
	t := err.Error()
	var ex *goja.Exception
	if errors.As(err, &ex) {
		t = ex.String()
	}
	k.mu.Lock()
	k.fehler = strings.TrimSpace(t)
	k.mu.Unlock()
	k.notiz("Fehler: " + t)
	log.Printf("Automation %s: %s", k.Name, t)
}

func tageLesen(s string) (t [7]bool, err error) {
	namen := []string{"mo", "di", "mi", "do", "fr", "sa", "so"}
	idx := func(n string) int {
		for i, x := range namen {
			if x == strings.TrimSpace(n) {
				return i
			}
		}
		return -1
	}
	if strings.TrimSpace(s) == "" {
		return [7]bool{true, true, true, true, true, true, true}, nil
	}
	for _, teil := range strings.Split(strings.ToLower(s), ",") {
		a, b, bereich := strings.Cut(teil, "-")
		i, j := idx(a), idx(a)
		if bereich {
			j = idx(b)
		}
		if i < 0 || j < 0 {
			return t, fmt.Errorf("Tage nicht erkannt: %q (Beispiel: mo-fr)", s)
		}
		for ; ; i = (i + 1) % 7 {
			t[i] = true
			if i == j {
				break
			}
		}
	}
	return t, nil
}

func (k *Skript) start(z *Zentrale) {
	vm := goja.New()
	k.vm, k.auftrag, k.ende = vm, make(chan func() error, 64), make(chan struct{})
	wirf := func(f string, a ...any) { panic(vm.NewGoError(fmt.Errorf(f, a...))) }
	fn := func(v goja.Value) goja.Callable {
		c, ok := goja.AssertFunction(v)
		if !ok {
			wirf("hier wird eine Funktion erwartet")
		}
		return c
	}
	kanal := func(name, dp string) string {
		a := z.finde(name, dp)
		if a == "" {
			wirf("Gerät „%s“ nicht gefunden", name)
		}
		return a
	}
	// Schutz vor Endlosschleifen: der Funk darf nur 1 % der Zeit senden.
	bremse := func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		grenze := time.Now().Add(-time.Minute)
		b := k.befehle[:0]
		for _, t := range k.befehle {
			if t.After(grenze) {
				b = append(b, t)
			}
		}
		k.befehle = append(b, time.Now())
		if len(k.befehle) > 10 {
			panic(vm.NewGoError(errors.New("mehr als 10 Befehle pro Minute, zum Schutz des Funks gestoppt")))
		}
	}
	vm.Set("wenn", func(name, dp string, f goja.Value) {
		h := horcher{name: name, dp: dp, fn: fn(f)}
		k.mu.Lock()
		k.horcher = append(k.horcher, h)
		k.mu.Unlock()
	})
	vm.Set("wennSensor", func(name, wert string, f goja.Value) {
		if z.sensoren.finde(name) == nil {
			wirf("Sensor „%s“ nicht gefunden", name)
		}
		h := horcher{name: name, dp: wert, fn: fn(f)}
		k.mu.Lock()
		k.sensoren = append(k.sensoren, h)
		k.mu.Unlock()
	})
	vm.Set("sensor", func(name string) map[string]any {
		x := z.sensoren.finde(name)
		if x == nil {
			wirf("Sensor „%s“ nicht gefunden", name)
		}
		return x.fuerRegel()
	})
	vm.Set("um", func(zeit string, f goja.Value, tage goja.Value) {
		u, err := uhrLesen(zeit, tage)
		if err != nil {
			wirf("%v", err)
		}
		u.fn = fn(f)
		k.mu.Lock()
		k.uhren = append(k.uhren, u)
		k.mu.Unlock()
	})
	vm.Set("alle", func(min float64, f goja.Value) {
		c := fn(f)
		if !(min >= 0.1) {
			wirf("kürzester Abstand ist 0.1 Minuten")
		}
		go func() {
			t := time.NewTicker(time.Duration(min * float64(time.Minute)))
			defer t.Stop()
			for {
				select {
				case <-t.C:
					k.gib(func() error { _, err := c(goja.Undefined()); return err })
				case <-k.ende:
					return
				}
			}
		}()
	})
	vm.Set("nach", func(sek float64, f goja.Value) {
		c := fn(f)
		go func() {
			select {
			case <-time.After(time.Duration(sek * float64(time.Second))):
				k.gib(func() error { _, err := c(goja.Undefined()); return err })
			case <-k.ende:
			}
		}()
	})
	vm.Set("wert", func(name, dp string) any {
		a := kanal(name, dp)
		z.ccu.mu.RLock()
		defer z.ccu.mu.RUnlock()
		return z.ccu.kanaele[a].Werte[dp]
	})
	vm.Set("setze", func(name, dp string, w goja.Value) {
		a := kanal(name, dp)
		bremse()
		v := w.Export()
		go func() {
			if err := z.ccu.setze(a, dp, v); err != nil {
				k.fehlerMelden(err)
			}
		}()
	})
	vm.Set("raum", func(name string) map[string]any {
		erg := z.raumWerte(name)
		if erg == nil {
			wirf("Raum „%s“ nicht gefunden", name)
		}
		id := erg["id"].(string)
		erg["setze"] = func(temp float64, min int) {
			bremse()
			if err := z.setzeHand(id, temp, min, "Automation "+k.Name); err != nil {
				wirf("%v", err)
			}
		}
		erg["zeitplan"] = func() { z.handLoeschen(id) }
		return erg
	})
	vm.Set("sonne", func() map[string]any { return z.skripte.sonneWerte() })
	vm.Set("abwesend", func(v goja.Value) bool {
		z.mu.Lock()
		defer z.mu.Unlock()
		if v != nil && !goja.IsUndefined(v) && z.k.Weg != v.ToBoolean() {
			z.k.Weg = v.ToBoolean()
			z.speichern()
			z.anstossen()
		}
		return z.k.Weg
	})
	lichter := make(chan func(), 32)
	go func(ende chan struct{}) {
		for {
			select {
			case <-ende:
				return
			case f := <-lichter:
				f()
			}
		}
	}(k.ende)
	vm.Set("licht", func(name string) map[string]any {
		id := z.govee.finde(name)
		if id == "" {
			wirf("Lampe „%s“ nicht gefunden", name)
		}
		tu := func(b LichtBefehl) { // der Reihe nach, sonst überholt „hell“ das „an“
			select {
			case lichter <- func() {
				if err := z.govee.stelle(id, b); err != nil {
					k.fehlerMelden(err)
				}
			}:
			default:
				wirf("zu viele Lichtbefehle auf einmal")
			}
		}
		ja, nein := true, false
		m := map[string]any{
			"an":    func() { tu(LichtBefehl{An: &ja}) },
			"aus":   func() { tu(LichtBefehl{An: &nein}) },
			"hell":  func(n int) { tu(LichtBefehl{Hell: &n}) },
			"farbe": func(f string) { tu(LichtBefehl{Farbe: &f}) },
			"weiss": func(n int) { tu(LichtBefehl{Weiss: &n}) },
		}
		for _, l := range z.govee.liste() {
			if l.ID == id {
				m["istAn"], m["helligkeit"] = l.An, l.Hell
			}
		}
		return m
	})
	vm.Set("steckdose", func(name string) map[string]any {
		if _, bekannt := z.zigbee.finde(name); !bekannt {
			wirf("Steckdose „%s“ nicht gefunden", name)
		}
		tu := func(an bool) {
			select {
			case lichter <- func() {
				d, _ := z.zigbee.finde(name) // erst jetzt, sie kann umgesteckt sein
				if d == nil {
					k.notiz(name + " hängt gerade an keiner Steckdose, nichts geschaltet")
				} else if err := z.zigbee.stelle(d.ID, an); err != nil {
					k.fehlerMelden(err)
				}
			}:
			default:
				wirf("zu viele Schaltbefehle auf einmal")
			}
		}
		m := map[string]any{"an": func() { tu(true) }, "aus": func() { tu(false) }, "istAn": false}
		if d, _ := z.zigbee.finde(name); d != nil {
			m["istAn"] = d.An
		}
		return m
	})
	vm.Set("imNetz", func(name string) bool {
		da, gefunden := z.netz.imNetz(name)
		if !gefunden {
			wirf("Netzgerät „%s“ nicht gefunden", name)
		}
		return da
	})
	vm.Set("melde", func(t string) {
		bremse()
		k.notiz("Meldung: " + t)
		z.mu.Lock()
		u := z.k.MeldeURL
		z.mu.Unlock()
		go z.melde(u, t)
	})
	vm.Set("log", func(a ...goja.Value) {
		t := []string{}
		for _, v := range a {
			t = append(t, v.String())
		}
		k.notiz(strings.Join(t, " "))
	})
	vm.Set("hole", func(url string, f goja.Value) {
		c := fn(f)
		go func() {
			t := ""
			resp, err := (&http.Client{Timeout: 15 * time.Second}).Get(url)
			if err == nil {
				var b []byte
				b, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				resp.Body.Close()
				t = string(b)
			}
			if err != nil {
				k.notiz("hole: " + err.Error())
			}
			k.gib(func() error {
				if err != nil {
					_, e := c(goja.Undefined(), goja.Null())
					return e
				}
				_, e := c(goja.Undefined(), vm.ToValue(t))
				return e
			})
		}()
	})
	go func() {
		k.ausfuehren(func() error { _, err := vm.RunScript(k.Name+".js", k.Inhalt); return err })
		for {
			select {
			case <-k.ende:
				return
			case f := <-k.auftrag:
				k.ausfuehren(f)
			}
		}
	}()
}

func (z *Zentrale) handLoeschen(id string) {
	z.mu.Lock()
	delete(z.hand, id)
	z.handSpeichern()
	z.mu.Unlock()
	z.anstossen()
}
