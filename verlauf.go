package main

// Verlauf: alle 5 Minuten ein Punkt je Raum. Geschrieben wird nur alle
// 30 Minuten gesammelt, das schont die Speicherkarte.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const verlaufTage = 60

type Punkt struct {
	Z int64    `json:"z"` // Unix-Sekunden
	R string   `json:"r,omitempty"`
	I *float64 `json:"i,omitempty"` // Ist
	S *float64 `json:"s,omitempty"` // Soll
	V *float64 `json:"v,omitempty"` // Ventil in Prozent
	F bool     `json:"f,omitempty"` // Fenster offen
}

type Verlauf struct {
	mu     sync.Mutex
	verz   string
	letzte int64
	puffer []Punkt
	fluss  time.Time
}

func neuerVerlauf(verz string) *Verlauf {
	os.MkdirAll(verz, 0o755)
	os.WriteFile(filepath.Join(verz, ".nobackup"), nil, 0o644) // nicht ins CCU-Backup
	return &Verlauf{verz: verz, fluss: time.Now()}
}

func (v *Verlauf) takt(z *Zentrale, jetzt time.Time) {
	fenster := jetzt.Unix() / 300
	v.mu.Lock()
	if fenster == v.letzte {
		v.mu.Unlock()
		return
	}
	v.letzte = fenster
	v.mu.Unlock()
	var neu []Punkt
	z.mu.Lock()
	for i := range z.k.Raeume {
		m := z.messwerte(&z.k.Raeume[i])
		if m.Ist == nil && m.Soll == nil {
			continue
		}
		st := z.raum[z.k.Raeume[i].ID]
		neu = append(neu, Punkt{Z: jetzt.Unix(), R: z.k.Raeume[i].ID, I: m.Ist, S: m.Soll, V: m.Ventil, F: st != nil && !st.fensterSeit.IsZero()})
	}
	z.mu.Unlock()
	v.mu.Lock()
	v.puffer = append(v.puffer, neu...)
	faellig := jetzt.Sub(v.fluss) > 30*time.Minute
	v.mu.Unlock()
	if faellig {
		v.schreiben()
	}
}

func (v *Verlauf) datei(t time.Time) string {
	return filepath.Join(v.verz, t.UTC().Format("2006-01-02")+".jsonl")
}

func (v *Verlauf) schreiben() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.fluss = time.Now()
	tage := map[string][]byte{}
	for _, p := range v.puffer {
		b, _ := json.Marshal(p)
		d := v.datei(time.Unix(p.Z, 0))
		tage[d] = append(append(tage[d], b...), '\n')
	}
	for d, b := range tage {
		f, err := os.OpenFile(d, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		_, err = f.Write(b)
		if e := f.Close(); err != nil || e != nil {
			return
		}
	}
	v.puffer = nil
	alle, _ := filepath.Glob(filepath.Join(v.verz, "*.jsonl"))
	grenze := time.Now().UTC().AddDate(0, 0, -verlaufTage).Format("2006-01-02")
	for _, d := range alle {
		if strings.TrimSuffix(filepath.Base(d), ".jsonl") < grenze {
			os.Remove(d)
		}
	}
}

func (v *Verlauf) lesen(raum string, stunden int) []Punkt {
	v.mu.Lock()
	defer v.mu.Unlock()
	ab := time.Now().Add(-time.Duration(stunden) * time.Hour)
	erg := []Punkt{}
	nimm := func(p Punkt) {
		if p.I != nil && *p.I == 0 { // Version 1.0.2 schrieb Nullen für Geräte ohne Verbindung
			return
		}
		if p.R == raum && p.Z >= ab.Unix() {
			p.R = ""
			erg = append(erg, p)
		}
	}
	for t := ab.UTC(); t.Format("2006-01-02") <= time.Now().UTC().Format("2006-01-02"); t = t.AddDate(0, 0, 1) {
		f, err := os.Open(v.datei(t))
		if err != nil {
			continue
		}
		s := bufio.NewScanner(f)
		for s.Scan() {
			var p Punkt
			if json.Unmarshal(s.Bytes(), &p) == nil {
				nimm(p)
			}
		}
		f.Close()
	}
	for _, p := range v.puffer {
		nimm(p)
	}
	sort.SliceStable(erg, func(i, j int) bool { return erg[i].Z < erg[j].Z })
	if n := len(erg)/600 + 1; n > 1 { // höchstens etwa 600 Punkte ans Handy
		duenn := erg[:0:0]
		for i := 0; i < len(erg); i += n {
			duenn = append(duenn, erg[i])
		}
		erg = duenn
	}
	return erg
}

type Messwerte struct {
	Ist, Soll, Ventil, Feuchte *float64
}

// messwerte fasst die Geräte eines Raums zusammen; z.mu muss gehalten werden.
func (z *Zentrale) messwerte(r *Raum) (m Messwerte) {
	z.ccu.mu.RLock()
	defer z.ccu.mu.RUnlock()
	var summe float64
	var n int
	var wand bool
	for _, a := range r.Thermostate {
		k := z.ccu.kanaele[a]
		if k == nil || z.ccu.unerreichbar(k) { // alte oder leere Werte nicht als Messung ausgeben
			continue
		}
		if t, ok := zahl(k.Werte["ACTUAL_TEMPERATURE"]); ok {
			w := k.istWandthermostat() // misst im Raum statt am Heizkörper
			if w && !wand {
				summe, n, wand = 0, 0, true
			}
			if w == wand {
				summe += t
				n++
			}
		}
		if s, ok := zahl(k.Werte[k.sollDP()]); ok && m.Soll == nil {
			m.Soll = &s
		}
		v, ok := zahl(k.Werte["LEVEL"])
		v *= 100
		if !ok {
			v, ok = zahl(k.Werte["VALVE_STATE"])
			ok = ok && !k.hmip()
		}
		if ok && v >= 0 && !k.istWandthermostat() && (m.Ventil == nil || v > *m.Ventil) {
			m.Ventil = &v
		}
		if h, ok := zahl(k.Werte["HUMIDITY"]); ok && k.istWandthermostat() {
			m.Feuchte = &h
		} else if h, ok := zahl(k.Werte["ACTUAL_HUMIDITY"]); ok {
			m.Feuchte = &h
		}
	}
	if n > 0 {
		i := float64(int(summe/float64(n)*10+0.5)) / 10
		m.Ist = &i
	}
	return
}

func (z *Zentrale) handLaden() {
	b, err := os.ReadFile(filepath.Join(z.verz, "handwerte.json"))
	if err == nil {
		if err = json.Unmarshal(b, &z.hand); err != nil || z.hand == nil {
			fmt.Fprintln(os.Stderr, "Handwerte nicht lesbar, beginne leer")
			z.hand = map[string]*Handwert{}
		}
	}
}
