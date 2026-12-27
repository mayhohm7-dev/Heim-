package main

// Meldungen der Zigbee-Geräte: RedMatic schickt sie über den Ablauf „Heim“
// (addon/redmatic-ablauf.json) an den Rückkanal auf 127.0.0.1. Hier werden aus
// den Rohwerten des Funks verständliche Werte, und Regeln erfahren davon.

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Was ein Sensor melden kann, in der Reihenfolge der Anzeige.
var sensorWerte = []string{"temperatur", "feuchte", "druck", "offen", "bewegung", "wasser", "rauch", "vibration", "alarm", "helligkeit", "dunkel", "taste", "batterie"}

type Sensor struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Modell    string         `json:"modell"`
	Versteckt bool           `json:"versteckt"`
	Werte     map[string]any `json:"werte"`
	Zuletzt   time.Time      `json:"zuletzt"`
	Funk      int            `json:"funk"` // Empfangsgüte 0 bis 255
	Roh       string         `json:"roh"`  // letzte Meldung unverändert, zum Nachsehen
	zone      int
	ruhe      *time.Timer // beendet Bewegung, wenn der Melder das nicht selbst tut
}

type Sensoren struct {
	mu       sync.Mutex
	z        *Zentrale
	datei    string
	alle     map[string]*Sensor
	geprueft time.Time // letzte Nachfrage nach unbekannten Geräten
	gehoert  time.Time // letzte Meldung überhaupt
	stand    time.Time // zuletzt gespeichert
}

func neueSensoren(z *Zentrale) *Sensoren {
	s := &Sensoren{z: z, datei: filepath.Join(z.verz, "sensoren.json"), alle: map[string]*Sensor{}}
	if b, err := os.ReadFile(s.datei); err == nil && json.Unmarshal(b, &s.alle) != nil {
		log.Print("Sensoren nicht lesbar, beginne neu")
	}
	if s.alle == nil {
		s.alle = map[string]*Sensor{}
	}
	return s
}

// sichern: s.mu muss gehalten werden.
func (s *Sensoren) sichern() {
	s.stand = time.Now()
	if err := speichereJSON(s.datei, s.alle); err != nil {
		log.Printf("Sensoren nicht gespeichert: %v", err)
	}
}

type zigbeeMeldung struct {
	Type, IeeeAddr, Name, Cluster string
	Data                          json.RawMessage
	Linkquality                   int
}

// empfang nimmt die Meldungen aus RedMatic an. Der Rückkanal lauscht nur auf
// 127.0.0.1 und wird nicht nach außen weitergereicht.
func (s *Sensoren) empfang(rw http.ResponseWriter, r *http.Request) {
	var m zigbeeMeldung
	if r.Method != http.MethodPost || json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&m) != nil || m.IeeeAddr == "" {
		http.Error(rw, "Meldung nicht lesbar", 400)
		return
	}
	s.melden(m)
	rw.WriteHeader(204)
}

func (s *Sensoren) melden(m zigbeeMeldung) {
	var d map[string]any
	json.Unmarshal(m.Data, &d) // Befehle ohne Inhalt schicken auch eine leere Liste
	s.mu.Lock()
	s.gehoert = time.Now()
	x := s.alle[m.IeeeAddr]
	fragen := x == nil && time.Since(s.geprueft) > 20*time.Second
	if fragen {
		s.geprueft = time.Now()
	}
	s.mu.Unlock()
	if m.Cluster == "genOnOff" && m.Type == "attributeReport" && s.z.zigbee != nil {
		if w, da := fkZahl(d["onOff"]); da {
			n := int(w)
			s.z.zigbee.gemeldet(m.IeeeAddr, n)
		}
	}
	if fragen && s.z.zigbee != nil {
		s.z.zigbee.erkennen() // legt neue Sensoren an
	}
	s.mu.Lock()
	x = s.alle[m.IeeeAddr]
	if x == nil {
		s.mu.Unlock()
		return
	}
	x.Zuletzt, x.Funk = time.Now(), m.Linkquality
	x.Roh = m.Cluster + " " + m.Type + " " + string(m.Data)
	if len(x.Roh) > 300 {
		x.Roh = x.Roh[:300]
	}
	neu := deuten(x, m.Cluster, m.Type, d)
	id := x.ID
	alt := map[string]any{}
	for k, w := range neu {
		alt[k] = x.Werte[k]
		x.Werte[k] = w
	}
	if b, da := neu["bewegung"].(bool); da {
		if x.ruhe != nil {
			x.ruhe.Stop()
			x.ruhe = nil
		}
		if b && strings.HasPrefix(x.Modell, "lumi.") {
			x.ruhe = time.AfterFunc(90*time.Second, func() { s.beruhigt(id) })
		}
	}
	if time.Since(s.stand) > 10*time.Minute {
		s.sichern()
	}
	s.mu.Unlock()
	for _, k := range sensorWerte {
		if w, da := neu[k]; da {
			s.z.skripte.sensorEreignis(id, k, w, alt[k])
		}
	}
}

func (s *Sensoren) beruhigt(id string) {
	s.mu.Lock()
	x := s.alle[id]
	if x == nil || x.Werte["bewegung"] != true {
		s.mu.Unlock()
		return
	}
	x.Werte["bewegung"] = false
	s.mu.Unlock()
	s.z.skripte.sensorEreignis(id, "bewegung", false, true)
}

func fkZahl(v any) (float64, bool) { f, ok := v.(float64); return f, ok }

func runden(f float64, stellen int) float64 {
	p := math.Pow10(stellen)
	return math.Round(f*p) / p
}

// deuten übersetzt eine Funkmeldung in verständliche Werte.
func deuten(x *Sensor, cluster, art string, d map[string]any) map[string]any {
	n := map[string]any{}
	v, da := fkZahl(d["measuredValue"])
	lumi := strings.HasPrefix(x.Modell, "lumi.")
	switch cluster {
	case "msTemperatureMeasurement":
		if da && v > -8000 && v < 15000 { // −100 °C und Ähnliches sind Aussetzer
			n["temperatur"] = runden(v/100, 1)
		}
	case "msRelativeHumidity":
		if da && v > 0 && v <= 10000 {
			n["feuchte"] = runden(v/100, 0)
		}
	case "msPressureMeasurement":
		if g, ok := fkZahl(d["scaledValue"]); ok {
			if e, ok := fkZahl(d["scale"]); ok && e >= -3 && e <= 3 {
				v, da = g*math.Pow(10, e), true
			}
		}
		if da && v > 300 && v < 1200 {
			n["druck"] = runden(v, 0)
		}
	case "msIlluminanceMeasurement":
		if da && lumi {
			n["helligkeit"] = v
		} else if da && v > 0 && v < 65535 {
			n["helligkeit"] = runden(math.Pow(10, (v-1)/10000), 0)
		}
	case "msOccupancySensing":
		if b, ok := fkZahl(d["occupancy"]); ok {
			n["bewegung"] = int(b)&1 == 1
		}
	case "genPowerCfg":
		if p, ok := fkZahl(d["batteryPercentageRemaining"]); ok && p <= 200 {
			n["batterie"] = runden(p/2, 0)
		}
	case "genBasic":
		if e, ok := d["65281"].(map[string]any); ok { // Lebenszeichen von Xiaomi
			if mv, ok := fkZahl(e["1"]); ok {
				n["batterie"] = knopfzelle(mv)
			}
		}
	case "genOnOff":
		tasten(n, x.Modell, art, d)
	case "genMultistateInput", "genLevelCtrl", "genScenes":
		if art != "attributeReport" && strings.HasPrefix(art, "command") {
			n["taste"] = strings.ToLower(strings.TrimPrefix(art, "command"))
		} else if w, ok := fkZahl(d["presentValue"]); ok {
			n["taste"] = map[int]string{0: "lang", 1: "einfach", 2: "doppelt", 3: "dreifach", 16: "lang", 18: "schütteln", 255: "losgelassen"}[int(w)]
			if n["taste"] == "" {
				delete(n, "taste")
			}
		}
	case "ssIasZone":
		z, ok := fkZahl(d["zonestatus"])
		if !ok {
			z, ok = fkZahl(d["zoneStatus"])
		}
		if ok {
			was := map[int]string{13: "bewegung", 21: "offen", 40: "rauch", 42: "wasser", 45: "vibration"}[x.zone]
			if was == "" {
				was = "alarm"
			}
			n[was] = int(z)&3 != 0
		}
	case "64529": // Sonoff: hell oder dunkel
		if w, ok := fkZahl(d["8193"]); ok {
			n["dunkel"] = w == 0
		}
	}
	return n
}

func tasten(n map[string]any, modell, art string, d map[string]any) {
	sonoff := strings.HasPrefix(modell, "SNZB-01") || modell == "WB01" || modell == "WB-01"
	switch art {
	case "commandOn", "commandOff", "commandToggle":
		n["taste"] = map[string]string{"commandOn": "an", "commandOff": "aus", "commandToggle": "umschalten"}[art]
		if sonoff {
			n["taste"] = map[string]string{"commandToggle": "einfach", "commandOn": "doppelt", "commandOff": "lang"}[art]
		}
	case "attributeReport":
		w, da := fkZahl(d["onOff"])
		switch {
		case da && (strings.Contains(modell, "magnet") || strings.Contains(modell, "SNZB-04")):
			n["offen"] = w == 1
		case strings.Contains(modell, "switch") || strings.Contains(modell, "remote"):
			if k, ok := fkZahl(d["32768"]); ok {
				n["taste"] = map[int]string{1: "einfach", 2: "doppelt", 3: "dreifach", 4: "vierfach"}[int(k)]
				if n["taste"] == "" {
					n["taste"] = "vielfach"
				}
			} else if da && (w == 1 || strings.Contains(modell, "aq2") && w == 0) {
				n["taste"] = "einfach"
			}
		}
	}
}

// knopfzelle schätzt aus der Spannung einer 3-Volt-Zelle den Rest in Prozent.
func knopfzelle(mv float64) float64 {
	p := [][2]float64{{2100, 0}, {2440, 6}, {2740, 18}, {2900, 42}, {3000, 100}}
	if mv <= p[0][0] {
		return 0
	}
	for i := 1; i < len(p); i++ {
		if mv <= p[i][0] {
			return runden(p[i-1][1]+(mv-p[i-1][0])*(p[i][1]-p[i-1][1])/(p[i][0]-p[i-1][0]), 0)
		}
	}
	return 100
}

// aufnehmen legt ein Gerät an, das RedMatic kennt, mit seinen letzten Werten.
func (s *Sensoren) aufnehmen(g zigbeeGeraet) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.alle[g.IeeeAddr]
	neu := x == nil
	if neu {
		n := strings.Join(strings.FieldsFunc(strings.TrimPrefix(g.Meta.Name, "Sensor."), func(r rune) bool { return r == '.' || r == '_' }), " ")
		if n == "" {
			n = "Neuer Sensor " + g.IeeeAddr[max(0, len(g.IeeeAddr)-4):]
		}
		x = &Sensor{ID: g.IeeeAddr, Name: n, Werte: map[string]any{}, Zuletzt: time.UnixMilli(g.LastSeen)}
		s.alle[x.ID] = x
	}
	x.Modell = g.ModelID
	if x.Werte == nil {
		x.Werte = map[string]any{}
	}
	for _, e := range g.Endpoints {
		if z, ok := fkZahl(e.Clusters["ssIasZone"].Attributes["zoneType"]); ok {
			x.zone = int(z)
		}
	}
	if !neu {
		return
	}
	for _, e := range g.Endpoints {
		for c, a := range e.Clusters {
			if c != "genMultistateInput" {
				for k, w := range deuten(x, c, "attributeReport", a.Attributes) {
					if k != "taste" && k != "bewegung" {
						x.Werte[k] = w
					}
				}
			}
		}
	}
	s.sichern()
	log.Printf("Sensor aufgenommen: %s (%s)", x.Name, x.Modell)
}

func (s *Sensoren) liste() []Sensor {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := []Sensor{}
	for _, x := range s.alle {
		k := *x
		k.Werte = map[string]any{}
		for n, w := range x.Werte {
			k.Werte[n] = w
		}
		l = append(l, k)
	}
	sort.Slice(l, func(i, j int) bool { return l[i].Name+l[i].ID < l[j].Name+l[j].ID })
	return l
}

func (s *Sensoren) finde(name string) *Sensor {
	for _, x := range s.liste() {
		if strings.EqualFold(x.Name, name) || x.ID == name {
			return &x
		}
	}
	return nil
}

// fuerRegel: alle Werte, die es gibt, dazu das Alter der letzten Meldung.
func (x *Sensor) fuerRegel() map[string]any {
	m := map[string]any{"name": x.Name, "alter": math.Floor(time.Since(x.Zuletzt).Minutes())}
	for _, k := range sensorWerte {
		m[k] = x.Werte[k]
	}
	return m
}

func (w *Web) sensoren(get getF, post postF) {
	s := w.z.sensoren
	get("sensoren", func(url.Values) (any, error) {
		l := s.liste()
		s.mu.Lock()
		defer s.mu.Unlock()
		return map[string]any{"sensoren": l, "gehoert": s.gehoert}, nil
	})
	post("sensor-aendern", false, func(a anfrage) (any, error) {
		var q struct {
			ID, Name  string
			Versteckt bool
		}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		q.Name = eineZeile(q.Name)
		s.mu.Lock()
		defer s.mu.Unlock()
		x := s.alle[q.ID]
		if x == nil {
			return nil, errors.New("Dieser Sensor ist nicht bekannt.")
		}
		if q.Name == "" || len(q.Name) > 60 {
			return nil, errors.New("Der Sensor braucht einen Namen (höchstens 60 Zeichen).")
		}
		for _, y := range s.alle {
			if y != x && strings.EqualFold(y.Name, q.Name) {
				return nil, errors.New("So heißt schon ein anderer Sensor.")
			}
		}
		x.Name, x.Versteckt = q.Name, q.Versteckt
		s.sichern()
		return nil, nil
	})
}
