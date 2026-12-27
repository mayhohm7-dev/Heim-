package main

// Zigbee-Steckdosen über den Stick, den RedMatic auf der CCU betreibt.
// Heim nutzt dessen vorhandene Schnittstelle und ändert keine Abläufe dort.
// Regeln gelten für den Zweck („Weihnachtsbaum“), nicht für die Steckdose:
// Wer umsteckt, ordnet nur neu zu.

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed addon/redmatic-ablauf.json
var ablaufVorlage string

const anlernDauer = 4 * time.Minute

type Steckdose struct {
	ID       string    `json:"id"` // Zigbee-Adresse
	Name     string    `json:"name"`
	Zweck    string    `json:"zweck"` // was gerade daran hängt, leer = frei
	Modell   string    `json:"modell"`
	Punkt    int       `json:"punkt"` // Zigbee-Endpunkt mit dem Schalter
	An       bool      `json:"an"`
	Stumm    bool      `json:"stumm"`
	Gemeldet time.Time `json:"gemeldet"`
	naechste time.Time
}

type Zigbee struct {
	mu       sync.Mutex
	z        *Zentrale
	datei    string
	url      string
	stick    string // Kennung des Stick-Knotens in RedMatic
	fehler   string
	anlernen time.Time // bis wann der Stick offen ist
	funk     sync.Mutex
	st       struct {
		Dosen  map[string]*Steckdose `json:"dosen"`
		Zwecke []string              `json:"zwecke"` // auch die, die gerade nirgends hängen
		Ablauf string                `json:"ablauf"` // Kennung des Ablaufs, den Heim in RedMatic angelegt hat
	}
}

func neuesZigbee(z *Zentrale) *Zigbee {
	b := &Zigbee{z: z, datei: filepath.Join(z.verz, "steckdosen.json"), url: "http://127.0.0.1:1880/addons/red/"}
	if t, err := os.ReadFile(b.datei); err == nil && json.Unmarshal(t, &b.st) != nil {
		log.Print("Steckdosen nicht lesbar, beginne neu")
	}
	if b.st.Dosen == nil {
		b.st.Dosen = map[string]*Steckdose{}
	}
	return b
}

// sichern: b.mu muss gehalten werden.
func (b *Zigbee) sichern() {
	if err := speichereJSON(b.datei, b.st); err != nil {
		log.Printf("Steckdosen nicht gespeichert: %v", err)
	}
}

func (b *Zigbee) ruf(methode, pfad string, daten, ziel any) error {
	var k io.Reader
	if daten != nil {
		j, _ := json.Marshal(daten)
		k = bytes.NewReader(j)
	}
	r, err := http.NewRequest(methode, b.url+pfad, k)
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{Timeout: 25 * time.Second}).Do(r)
	if err != nil {
		return errors.New("RedMatic antwortet nicht, darüber läuft der Zigbee-Stick.")
	}
	defer resp.Body.Close()
	t, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	switch {
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return errors.New("RedMatic verlangt eine Anmeldung und lässt Heim nicht an den Zigbee-Stick.")
	case resp.StatusCode != 200:
		return fmt.Errorf("Zigbee meldet: %.200s", t)
	}
	if ziel != nil && json.Unmarshal(t, ziel) != nil {
		return errors.New("Die Antwort von RedMatic war nicht lesbar.")
	}
	return nil
}

// stickPfad hängt die Kennung des Sticks an, die RedMatic bei jedem Aufruf will.
func (b *Zigbee) stickRuf(methode, was, mehr string, daten, ziel any) error {
	b.mu.Lock()
	s := b.stick
	b.mu.Unlock()
	if s == "" {
		var f []struct{ ID, Type string }
		if err := b.ruf("GET", "flows", nil, &f); err != nil {
			return err
		}
		for _, n := range f {
			if n.Type == "zigbee-shepherd" {
				s = n.ID
				break
			}
		}
		if s == "" {
			return errors.New("In RedMatic ist kein Zigbee-Stick eingerichtet.")
		}
		b.mu.Lock()
		b.stick = s
		b.mu.Unlock()
	}
	err := b.ruf(methode, "zigbee-shepherd/"+was+"?id="+url.QueryEscape(s)+mehr, daten, ziel)
	if err != nil && strings.Contains(err.Error(), "Unknown Herdsman") {
		b.mu.Lock()
		b.stick = "" // in RedMatic neu angelegt
		b.mu.Unlock()
	}
	return err
}

// ablaufAnlegen fügt RedMatic einmalig den Ablauf hinzu, der die Meldungen des
// Sticks an Heim weiterleitet. Bestehende Abläufe bleiben unberührt. Löscht der
// Nutzer ihn später, legt Heim ihn nicht wieder an.
func (b *Zigbee) ablaufAnlegen() error {
	b.mu.Lock()
	fertig := b.st.Ablauf != ""
	b.mu.Unlock()
	if fertig {
		return nil
	}
	if err := b.stickRuf("GET", "status", "", nil, nil); err != nil && !strings.Contains(err.Error(), "nicht lesbar") {
		return err
	}
	var alle []map[string]any
	if err := b.ruf("GET", "flows", nil, &alle); err != nil {
		return err
	}
	kennung := ""
	for _, n := range alle {
		if u, _ := n["url"].(string); strings.HasSuffix(u, ":2181/zigbee") {
			kennung, _ = n["z"].(string)
		}
	}
	if kennung == "" {
		if err := speichereJSON(filepath.Join(b.z.verz, "redmatic-sicherung.json"), alle); err != nil {
			return err
		}
		b.mu.Lock()
		stick := b.stick
		b.mu.Unlock()
		t := strings.ReplaceAll(ablaufVorlage, "STICK", stick)
		for _, n := range []string{"e1", "e2", "e3"} {
			t = strings.ReplaceAll(t, `"`+n+`"`, `"`+zufall(4)+"."+zufall(3)+`"`)
		}
		var antwort struct{ ID string }
		if err := b.ruf("POST", "flow", json.RawMessage(t), &antwort); err != nil {
			return err
		}
		if kennung = antwort.ID; kennung == "" {
			return errors.New("RedMatic hat den Ablauf nicht angelegt.")
		}
		log.Print("Zigbee: Ablauf „Heim“ in RedMatic angelegt")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.st.Ablauf = kennung
	b.sichern()
	return nil
}

func (b *Zigbee) lauf() {
	go func() {
		for i := 0; i < 20; i++ { // RedMatic braucht nach einem Neustart der CCU einige Minuten
			time.Sleep(30 * time.Second)
			err := b.ablaufAnlegen()
			if err == nil {
				return
			}
			if i == 19 {
				log.Printf("Zigbee: Ablauf in RedMatic fehlt: %v", err)
			}
		}
	}()
	time.Sleep(5 * time.Second)
	var j struct{ Permit bool }
	if b.stickRuf("GET", "joinPermitted", "", nil, &j) == nil && j.Permit {
		b.mu.Lock()
		b.anlernen = time.Now().Add(anlernDauer) // Neustart mitten im Anlernen: weitermachen
		b.mu.Unlock()
	}
	b.erkennen()
	for {
		b.runde()
		time.Sleep(5 * time.Second)
	}
}

func (b *Zigbee) runde() {
	b.mu.Lock()
	offen, bis := !b.anlernen.IsZero(), b.anlernen
	b.mu.Unlock()
	if offen {
		if time.Now().After(bis) {
			b.schliessen()
		}
		b.erkennen()
	}
	for _, d := range b.liste() {
		if time.Now().After(d.naechste) {
			b.lesen(d)
		}
	}
}

type zigbeeGeraet struct {
	IeeeAddr           string
	ModelID            string
	Type               string
	InterviewCompleted bool
	LastSeen           int64
	Meta               struct{ Name string }
	Endpoints          []struct {
		ID            int
		InputClusters []int
		Clusters      map[string]struct{ Attributes map[string]any }
	}
}

// erkennen nimmt alles auf, was schaltet und kein Licht ist.
func (b *Zigbee) erkennen() {
	var l []zigbeeGeraet
	err := b.stickRuf("GET", "devices", "", nil, &l)
	if b.z.sensoren != nil {
		for _, g := range l {
			if g.Type == "EndDevice" && g.ModelID != "" && g.InterviewCompleted {
				b.z.sensoren.aufnehmen(g)
			}
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fehler = ""
	if err != nil {
		b.fehler = err.Error()
		return
	}
	for _, g := range l {
		if g.Type != "Router" || !g.InterviewCompleted || b.st.Dosen[g.IeeeAddr] != nil {
			continue
		}
		for _, e := range g.Endpoints {
			if slices.Contains(e.InputClusters, 6) && !slices.Contains(e.InputClusters, 8) && !slices.Contains(e.InputClusters, 768) {
				b.st.Dosen[g.IeeeAddr] = &Steckdose{ID: g.IeeeAddr, Name: b.freierName(), Modell: g.ModelID, Punkt: e.ID}
				b.sichern()
				log.Printf("Steckdose angelernt: %s (%s)", b.st.Dosen[g.IeeeAddr].Name, g.ModelID)
				break
			}
		}
	}
}

func (b *Zigbee) freierName() string {
	for i := 1; ; i++ {
		n := fmt.Sprintf("Neue Steckdose %d", i)
		if !slices.ContainsFunc(b.dosen(), func(d Steckdose) bool { return d.Name == n }) {
			return n
		}
	}
}

func (b *Zigbee) oeffnen() error {
	if err := b.stickRuf("GET", "join", "&permit=true", nil, nil); err != nil {
		return err
	}
	b.mu.Lock()
	b.anlernen = time.Now().Add(anlernDauer)
	b.mu.Unlock()
	log.Print("Zigbee: Anlernen geöffnet")
	return nil
}

func (b *Zigbee) schliessen() error {
	if err := b.stickRuf("GET", "join", "&permit=false", nil, nil); err != nil {
		return err
	}
	b.mu.Lock()
	b.anlernen = time.Time{}
	b.mu.Unlock()
	log.Print("Zigbee: Anlernen beendet")
	return nil
}

func (b *Zigbee) befehl(d Steckdose, daten map[string]any, ziel any) error {
	daten["ieeeAddr"], daten["ep"], daten["cid"] = d.ID, d.Punkt, "genOnOff"
	j, _ := json.Marshal(daten)
	b.funk.Lock() // der Stick verkraftet nicht viel auf einmal
	defer b.funk.Unlock()
	return b.stickRuf("POST", "cmd", "", map[string]string{"cmd": string(j)}, ziel)
}

// gemeldet: Die Steckdose hat ihren Zustand von selbst geschickt.
func (b *Zigbee) gemeldet(id string, an int) {
	b.merken(id, &an)
}

// merken trägt das Ergebnis ein; an ist nil, wenn die Steckdose schweigt.
func (b *Zigbee) merken(id string, an *int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.st.Dosen[id]
	if d == nil {
		return
	}
	d.Stumm = an == nil
	d.naechste = time.Now().Add(time.Minute)
	if d.Stumm {
		d.naechste = time.Now().Add(3 * time.Minute) // vermutlich ausgesteckt
		return
	}
	d.An, d.Gemeldet = *an == 1, time.Now()
}

func (b *Zigbee) lesen(d Steckdose) error {
	var w struct{ OnOff *int }
	err := b.befehl(d, map[string]any{"cmdType": "read", "attributes": []string{"onOff"}}, &w)
	b.merken(d.ID, w.OnOff)
	return err
}

func (b *Zigbee) stelle(id string, an bool) error {
	b.mu.Lock()
	x := b.st.Dosen[id]
	if x == nil {
		b.mu.Unlock()
		return errors.New("Diese Steckdose ist nicht bekannt.")
	}
	d := *x
	b.mu.Unlock()
	was := "off"
	if an {
		was = "on"
	}
	var err error
	for i := 0; i < 3; i++ {
		if err = b.befehl(d, map[string]any{"cmdType": "command", "cmd": was, "payload": map[string]any{}}, nil); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		b.merken(id, nil)
		log.Printf("%s: %v", d.anzeige(), err)
		return fmt.Errorf("%s antwortet nicht. Steckt die Steckdose und hat sie Empfang?", d.anzeige())
	}
	if b.lesen(d) == nil {
		for _, n := range b.liste() {
			if n.ID == id && n.An != an {
				return fmt.Errorf("%s hat den Befehl angenommen, aber nicht geschaltet.", d.anzeige())
			}
		}
	}
	return nil
}

func (d Steckdose) anzeige() string {
	if d.Zweck != "" {
		return d.Zweck + " (" + d.Name + ")"
	}
	return d.Name
}

// dosen: b.mu muss gehalten werden.
func (b *Zigbee) dosen() []Steckdose {
	l := []Steckdose{}
	for _, d := range b.st.Dosen {
		l = append(l, *d)
	}
	sort.Slice(l, func(i, j int) bool { return l[i].Name+l[i].ID < l[j].Name+l[j].ID })
	return l
}

func (b *Zigbee) liste() []Steckdose {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dosen()
}

// finde sucht nach dem Zweck, sonst nach dem Namen. d ist nil, wenn der Zweck
// bekannt ist, aber gerade an keiner Steckdose hängt.
func (b *Zigbee) finde(name string) (d *Steckdose, bekannt bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, x := range b.dosen() {
		if x.Zweck != "" && strings.EqualFold(x.Zweck, name) {
			return &x, true
		}
	}
	for _, z := range b.st.Zwecke {
		if strings.EqualFold(z, name) {
			return nil, true
		}
	}
	for _, x := range b.dosen() {
		if strings.EqualFold(x.Name, name) {
			return &x, true
		}
	}
	return nil, false
}

// ordne benennt eine Steckdose und sagt, was daran hängt. Hing der Zweck
// vorher an einer anderen, wird diese frei.
func (b *Zigbee) ordne(id, name, zweck string) error {
	name, zweck = eineZeile(name), eineZeile(zweck)
	if name == "" || len(name) > 60 || len(zweck) > 60 {
		return errors.New("Die Steckdose braucht einen Namen (höchstens 60 Zeichen).")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.st.Dosen[id]
	if d == nil {
		return errors.New("Diese Steckdose ist nicht bekannt.")
	}
	for _, x := range b.st.Dosen {
		if x != d && strings.EqualFold(x.Name, name) {
			return errors.New("So heißt schon eine andere Steckdose.")
		}
	}
	if zweck != "" {
		i := slices.IndexFunc(b.st.Zwecke, func(z string) bool { return strings.EqualFold(z, zweck) })
		if i >= 0 {
			zweck = b.st.Zwecke[i]
		} else {
			b.st.Zwecke = append(b.st.Zwecke, zweck)
		}
		for _, x := range b.st.Dosen {
			if x.Zweck == zweck {
				x.Zweck = ""
			}
		}
	}
	d.Name, d.Zweck = name, zweck
	b.sichern()
	return nil
}

func (b *Zigbee) zweckVergessen(zweck string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.st.Zwecke = slices.DeleteFunc(b.st.Zwecke, func(z string) bool { return z == zweck })
	for _, d := range b.st.Dosen {
		if d.Zweck == zweck {
			d.Zweck = ""
		}
	}
	b.sichern()
}

func (b *Zigbee) entfernen(id string) error {
	b.mu.Lock()
	_, da := b.st.Dosen[id]
	delete(b.st.Dosen, id)
	b.sichern()
	b.mu.Unlock()
	if !da {
		return errors.New("Diese Steckdose ist nicht bekannt.")
	}
	// RedMatic antwortet hierauf im Erfolgsfall nie, deshalb nicht warten.
	go b.stickRuf("GET", "remove", "&ieeeAddr="+url.QueryEscape(id), nil, nil)
	return nil
}

func (w *Web) steckdosen(get getF, post postF) {
	b := w.z.zigbee
	get("steckdosen", func(url.Values) (any, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		rest := 0
		if !b.anlernen.IsZero() {
			rest = max(1, int(time.Until(b.anlernen).Seconds()))
		}
		return map[string]any{"dosen": b.dosen(), "zwecke": append([]string{}, b.st.Zwecke...), "anlernen": rest, "fehler": b.fehler}, nil
	})
	post("steckdose", false, func(a anfrage) (any, error) {
		var q struct {
			ID string
			An bool
		}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		return nil, b.stelle(q.ID, q.An)
	})
	post("steckdose-aendern", false, func(a anfrage) (any, error) {
		var q struct {
			ID, Name, Zweck string
			Loeschen        bool
		}
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		if q.Loeschen {
			return nil, b.entfernen(q.ID)
		}
		return nil, b.ordne(q.ID, q.Name, q.Zweck)
	})
	post("zweck-vergessen", false, func(a anfrage) (any, error) {
		var q struct{ Zweck string }
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		b.zweckVergessen(q.Zweck)
		return nil, nil
	})
	post("steckdosen-anlernen", false, func(a anfrage) (any, error) {
		var q struct{ An bool }
		if err := a.lies(&q); err != nil {
			return nil, err
		}
		if q.An {
			return nil, b.oeffnen()
		}
		return nil, b.schliessen()
	})
}
