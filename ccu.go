package main

// Verbindung zu den Funkdiensten (HmIP-RF, BidCos-RF) und zur ReGa (Namen,
// Räume, letzte bekannte Werte). Funk und Anlernen bleiben Sache der CCU.

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Kanal struct {
	Adresse string
	Typ     string
	Geraet  string // Adresse des Geräts
	GerTyp  string
	Dienst  string
	Name    string
	Werte   map[string]any
	Zeit    map[string]time.Time
}

func (k *Kanal) istThermostat() bool {
	switch k.Typ {
	case "HEATING_CLIMATECONTROL_TRANSCEIVER", "CLIMATECONTROL_RT_TRANSCEIVER", "THERMALCONTROL_TRANSMIT":
		return true
	}
	return false
}
func (k *Kanal) istWandthermostat() bool {
	return k.Typ == "THERMALCONTROL_TRANSMIT" || strings.Contains(k.GerTyp, "WTH") || strings.Contains(k.GerTyp, "STH") || strings.Contains(k.GerTyp, "BWTH")
}
func (k *Kanal) istFenster() bool {
	return strings.HasPrefix(k.Typ, "SHUTTER_CONTACT") || strings.HasPrefix(k.Typ, "ROTARY_HANDLE")
}
func (k *Kanal) hmip() bool { return k.Typ == "HEATING_CLIMATECONTROL_TRANSCEIVER" }
func (k *Kanal) sollDP() string {
	if k.hmip() {
		return "SET_POINT_TEMPERATURE"
	}
	return "SET_TEMPERATURE"
}

// offen: SHUTTER_CONTACT liefert bool oder 0/1, Drehgriffe 0/1 (gekippt)/2 (offen).
func (k *Kanal) offen() bool {
	switch v := k.Werte["STATE"].(type) {
	case bool:
		return v
	case int:
		return v > 0
	case float64:
		return v > 0
	}
	return false
}

// unerreichbar: meldet der Wartungskanal eine gestörte Verbindung? c.mu wird gehalten.
func (c *CCU) unerreichbar(k *Kanal) bool {
	w := c.kanaele[k.Geraet+":0"]
	if w == nil {
		return false
	}
	b, _ := w.Werte["UNREACH"].(bool)
	return b
}

func zahl(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	}
	return 0, false
}

type Dienst struct {
	Name      string
	URL       string
	verbunden bool
	fehlt     bool // Dienst läuft auf dieser CCU nicht
	ereignis  time.Time
	fehler    string
}

type Ereignis struct {
	Kanal string
	DP    string
	Wert  any
	Alt   any
}

type CCU struct {
	mu       sync.RWMutex
	dienste  []*Dienst
	regaURL  string
	rueckURL string
	kanaele  map[string]*Kanal
	raeume   map[string][]string // ReGa-Räume: Name -> Kanaladressen
	beschr   map[string]map[string]any
	hoerer   []func(Ereignis)
	bereit   bool
	neuLesen chan struct{}
}

func neueCCU(host, hmipPort, bidcosPort, regaPort, rueckURL string) *CCU {
	return &CCU{
		dienste: []*Dienst{
			{Name: "HmIP-RF", URL: "http://" + host + ":" + hmipPort},
			{Name: "BidCos-RF", URL: "http://" + host + ":" + bidcosPort},
		},
		regaURL: "http://" + host + ":" + regaPort + "/heim.exe", rueckURL: rueckURL,
		kanaele: map[string]*Kanal{}, raeume: map[string][]string{}, beschr: map[string]map[string]any{},
		neuLesen: make(chan struct{}, 1),
	}
}

func (c *CCU) dienst(name string) *Dienst {
	for _, d := range c.dienste {
		if d.Name == name {
			return d
		}
	}
	return nil
}

func text(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func (c *CCU) anfordernNeuLesen() {
	select {
	case c.neuLesen <- struct{}{}:
	default:
	}
}

// lauf hält die Anmeldung bei allen Diensten am Leben.
func (c *CCU) lauf() {
	for {
		for _, d := range c.dienste {
			c.mu.RLock()
			still := time.Since(d.ereignis)
			v := d.verbunden
			c.mu.RUnlock()
			// Lange keine Meldung: neu anmelden schadet nicht und heilt einen
			// neu gestarteten Funkdienst.
			if !v || still > 10*time.Minute {
				c.anmelden(d)
			}
		}
		select {
		case <-time.After(15 * time.Second):
		case <-c.neuLesen:
			time.Sleep(2 * time.Second) // Anlernen meldet Kanäle stückweise
			for _, d := range c.dienste {
				c.geraeteLesen(d)
			}
			c.regaLesen()
		}
	}
}

func (c *CCU) anmelden(d *Dienst) {
	err := c.geraeteLesen(d)
	if err == nil {
		c.regaLesen()
		c.fehlendeWerte(d)
		_, err = rpcAufruf(d.URL, "init", c.rueckURL, "heim_"+d.Name)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if d.fehler != err.Error() {
			log.Printf("%s: nicht verbunden: %v", d.Name, err)
		}
		d.fehler, d.verbunden = err.Error(), false
		d.fehlt = strings.Contains(err.Error(), "connection refused")
		return
	}
	if !d.verbunden {
		log.Printf("%s: verbunden", d.Name)
	}
	d.verbunden, d.fehlt, d.fehler, d.ereignis = true, false, "", time.Now()
	c.bereit = true
}

func (c *CCU) abmelden() {
	for _, d := range c.dienste {
		if d.verbunden {
			rpcAufruf(d.URL, "init", c.rueckURL, "")
		}
	}
}

func (c *CCU) geraeteLesen(d *Dienst) error {
	v, err := rpcAufruf(d.URL, "listDevices")
	if err != nil {
		return err
	}
	liste, ok := v.([]any)
	if !ok {
		return fmt.Errorf("Geräteliste hat ein unbekanntes Format")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	da := map[string]bool{}
	for _, e := range liste {
		m, _ := e.(map[string]any)
		adr, eltern := text(m, "ADDRESS"), text(m, "PARENT")
		if adr == "" || eltern == "" {
			continue
		}
		da[adr] = true
		k := c.kanaele[adr]
		if k == nil {
			k = &Kanal{Adresse: adr, Werte: map[string]any{}, Zeit: map[string]time.Time{}}
			c.kanaele[adr] = k
		}
		k.Typ, k.Geraet, k.GerTyp, k.Dienst = text(m, "TYPE"), eltern, text(m, "PARENT_TYPE"), d.Name
	}
	for a, k := range c.kanaele {
		if k.Dienst == d.Name && !da[a] {
			delete(c.kanaele, a)
		}
	}
	return nil
}

const regaSkript = `
string id; string ch;
foreach(id, dom.GetObject(ID_CHANNELS).EnumUsedIDs()) {
  object o = dom.GetObject(id);
  if (o) { WriteLine("K\t" # o.Address() # "\t" # o.Name()); }
}
foreach(id, dom.GetObject(ID_DEVICES).EnumUsedIDs()) {
  object g = dom.GetObject(id);
  if (g) { WriteLine("K\t" # g.Address() # "\t" # g.Name()); }
}
foreach(id, dom.GetObject(ID_ROOMS).EnumUsedIDs()) {
  object r = dom.GetObject(id);
  if (r) {
    foreach(ch, r.EnumUsedIDs()) {
      object k = dom.GetObject(ch);
      if (k) { WriteLine("R\t" # r.Name() # "\t" # k.Address()); }
    }
  }
}
foreach(id, dom.GetObject(ID_DATAPOINTS).EnumUsedIDs()) {
  object p = dom.GetObject(id);
  if (p) {
    if (p.Timestamp().ToInteger() > 0) {
      WriteLine("W\t" # p.Name() # "\t" # p.ValueType() # "\t" # p.Timestamp().ToInteger() # "\t" # p.Value());
    }
  }
}
WriteLine("ENDE");
`

func (c *CCU) rega(skript string) (string, error) {
	cl := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	r, err := cl.Post(c.regaURL, "text/plain; charset=iso-8859-1", strings.NewReader(skript))
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	return vonLatin1(b), err
}

func (c *CCU) regaLesen() {
	t, err := c.rega(regaSkript)
	if err != nil || !strings.Contains(t, "ENDE") {
		log.Printf("ReGa: Namen und Räume nicht lesbar (%v)", err)
		return
	}
	c.regaUebernehmen(t)
}

func (c *CCU) regaUebernehmen(t string) {
	namen := map[string]string{}
	raeume := map[string][]string{}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, z := range strings.Split(t, "\n") {
		f := strings.Split(strings.TrimRight(z, "\r"), "\t")
		switch {
		case f[0] == "K" && len(f) >= 3:
			namen[f[1]] = f[2]
		case f[0] == "R" && len(f) >= 3:
			raeume[f[1]] = append(raeume[f[1]], f[2])
		case f[0] == "W" && len(f) >= 5:
			c.regaWert(f[1], f[2], f[3], f[4])
		}
	}
	c.raeume = raeume
	for a, k := range c.kanaele {
		k.Name = namen[a]
		if g := namen[k.Geraet]; g != "" && (k.Name == "" || strings.HasSuffix(k.Name, a)) {
			k.Name = g
		}
	}
}

// regaWert trägt einen gespeicherten Wert nach, aber nie über einen neueren.
func (c *CCU) regaWert(voll, typ, zeit, wert string) {
	i := strings.Index(voll, ".")
	j := strings.LastIndex(voll, ".")
	if i < 0 || j <= i {
		return
	}
	k := c.kanaele[voll[i+1:j]]
	if k == nil {
		return
	}
	sek, _ := strconv.ParseInt(zeit, 10, 64)
	z := time.Unix(sek, 0)
	dp := voll[j+1:]
	if alt, da := k.Zeit[dp]; da && !z.After(alt) {
		return
	}
	var v any = wert
	switch typ { // ReGa: 2 bool, 4 float, 8 int, 16 int, 20 string
	case "2":
		v = wert == "true" || wert == "1"
	case "4":
		f, err := strconv.ParseFloat(wert, 64)
		if err != nil {
			return
		}
		v = f
	case "8", "16":
		n, err := strconv.Atoi(wert)
		if err != nil {
			return
		}
		v = n
	}
	k.Werte[dp], k.Zeit[dp] = v, z
}

// fehlendeWerte holt Soll, Ist und Fensterzustand direkt beim Funkdienst,
// falls die ReGa sie noch nicht kennt. Für HmIP antwortet der Dienst aus
// seinem Speicher, ohne zu funken.
func (c *CCU) fehlendeWerte(d *Dienst) {
	type frage struct{ kanal, dp string }
	var fragen []frage
	c.mu.RLock()
	for _, k := range c.kanaele {
		if k.Dienst != d.Name {
			continue
		}
		var dps []string
		if k.istThermostat() {
			dps = []string{k.sollDP(), "ACTUAL_TEMPERATURE"}
			if k.hmip() {
				dps = append(dps, "SET_POINT_MODE")
			}
		} else if k.istFenster() {
			dps = []string{"STATE"}
		}
		for _, dp := range dps {
			if _, da := k.Werte[dp]; !da {
				fragen = append(fragen, frage{k.Adresse, dp})
			}
		}
	}
	c.mu.RUnlock()
	for _, f := range fragen {
		v, err := rpcAufruf(d.URL, "getValue", f.kanal, f.dp)
		if err != nil {
			continue
		}
		if t, ok := zahl(v); ok && t == 0 && f.dp == "ACTUAL_TEMPERATURE" {
			continue // Platzhalter des Funkdienstes, das Gerät hat noch nichts gemeldet
		}
		c.mu.Lock()
		if k := c.kanaele[f.kanal]; k != nil {
			if _, da := k.Werte[f.dp]; !da {
				k.Werte[f.dp], k.Zeit[f.dp] = v, time.Now()
			}
		}
		c.mu.Unlock()
	}
}

// rueckruf verarbeitet, was die Funkdienste melden.
func (c *CCU) rueckruf(methode string, p []any) (any, error) {
	switch methode {
	case "event":
		if len(p) < 4 {
			return "", nil
		}
		id, _ := p[0].(string)
		adr, _ := p[1].(string)
		dp, _ := p[2].(string)
		c.ereignis(strings.TrimPrefix(id, "heim_"), adr, dp, p[3])
		return "", nil
	case "listDevices":
		return []any{}, nil
	case "newDevices", "deleteDevices", "updateDevice", "replaceDevice", "readdedDevice":
		c.anfordernNeuLesen()
		return "", nil
	case "system.listMethods":
		return []any{"event", "listDevices", "newDevices", "deleteDevices", "updateDevice", "replaceDevice", "readdedDevice", "system.listMethods", "system.multicall"}, nil
	}
	return "", nil
}

func (c *CCU) ereignis(dienst, adr, dp string, wert any) {
	c.mu.Lock()
	if d := c.dienst(dienst); d != nil {
		d.ereignis = time.Now()
	}
	k := c.kanaele[adr]
	if k == nil {
		c.mu.Unlock()
		return
	}
	alt := k.Werte[dp]
	k.Werte[dp], k.Zeit[dp] = wert, time.Now()
	c.mu.Unlock()
	for _, h := range c.hoerer {
		h(Ereignis{adr, dp, wert, alt})
	}
}

// beschreibung nennt Typ, Grenzen und Schreibrecht jedes Datenpunkts.
func (c *CCU) beschreibung(adr string) (map[string]any, error) {
	c.mu.RLock()
	b, da := c.beschr[adr]
	k := c.kanaele[adr]
	c.mu.RUnlock()
	if da {
		return b, nil
	}
	if k == nil {
		return nil, fmt.Errorf("Kanal %s ist nicht bekannt", adr)
	}
	v, err := rpcAufruf(c.dienst(k.Dienst).URL, "getParamsetDescription", adr, "VALUES")
	if err != nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	c.mu.Lock()
	c.beschr[adr] = m
	c.mu.Unlock()
	return m, nil
}

// setze schreibt einen Datenpunkt und passt den Wert an den Typ an, den das
// Gerät erwartet.
func (c *CCU) setze(adr, dp string, wert any) error {
	b, err := c.beschreibung(adr)
	if err != nil {
		return err
	}
	m, _ := b[dp].(map[string]any)
	if m == nil {
		return fmt.Errorf("%s hat keinen Datenpunkt %s", adr, dp)
	}
	if op, ok := m["OPERATIONS"].(int); ok && op&2 == 0 {
		return fmt.Errorf("%s lässt sich nicht schreiben", dp)
	}
	w, err := passend(text(m, "TYPE"), wert)
	if err != nil {
		return err
	}
	if f, ok := zahl(w); ok {
		if lo, ok := zahl(m["MIN"]); ok && f < lo {
			return fmt.Errorf("%s: kleinster Wert ist %v", dp, lo)
		}
		if hi, ok := zahl(m["MAX"]); ok && f > hi {
			return fmt.Errorf("%s: größter Wert ist %v", dp, hi)
		}
	}
	return c.roh(adr, dp, w)
}

func passend(typ string, wert any) (any, error) {
	s, istText := wert.(string)
	switch typ {
	case "BOOL", "ACTION":
		switch v := wert.(type) {
		case bool:
			return v, nil
		case string:
			return v == "true" || v == "1", nil
		}
		f, _ := zahl(wert)
		return f != 0, nil
	case "FLOAT", "INTEGER", "ENUM":
		f, ok := zahl(wert)
		if b, istBool := wert.(bool); istBool {
			ok = true
			if b {
				f = 1
			}
		}
		if istText {
			var err error
			f, err = strconv.ParseFloat(strings.Replace(strings.TrimSpace(s), ",", ".", 1), 64)
			ok = err == nil
		}
		if !ok || f != f {
			return nil, fmt.Errorf("„%v“ ist keine Zahl", wert)
		}
		if typ == "FLOAT" {
			return f, nil
		}
		return int(f), nil
	}
	return fmt.Sprint(wert), nil
}

func (c *CCU) roh(adr, dp string, wert any) error {
	c.mu.RLock()
	k := c.kanaele[adr]
	c.mu.RUnlock()
	if k == nil {
		return fmt.Errorf("Kanal %s ist nicht bekannt", adr)
	}
	_, err := rpcAufruf(c.dienst(k.Dienst).URL, "setValue", adr, dp, wert)
	return err
}

// solltemperatur stellt ein Thermostat fest auf eine Temperatur und schaltet
// es dabei auf „Manuell“, damit sein eigenes Wochenprogramm nicht dazwischenfunkt.
func (c *CCU) solltemperatur(adr string, temp float64) error {
	c.mu.RLock()
	k := c.kanaele[adr]
	var typHmip, manuell bool
	var url string
	if k != nil {
		typHmip, manuell, url = k.hmip(), k.manuell(), c.dienst(k.Dienst).URL
	}
	c.mu.RUnlock()
	if k == nil {
		return fmt.Errorf("Thermostat %s ist nicht bekannt", adr)
	}
	var err error
	switch {
	case manuell:
		_, err = rpcAufruf(url, "setValue", adr, map[bool]string{true: "SET_POINT_TEMPERATURE", false: "SET_TEMPERATURE"}[typHmip], temp)
	case typHmip:
		_, err = rpcAufruf(url, "putParamset", adr, "VALUES", map[string]any{"CONTROL_MODE": 1, "SET_POINT_TEMPERATURE": temp})
	default:
		_, err = rpcAufruf(url, "setValue", adr, "MANU_MODE", temp)
	}
	return err
}

func (k *Kanal) manuell() bool {
	dp := "CONTROL_MODE"
	if k.hmip() {
		dp = "SET_POINT_MODE"
	}
	f, ok := zahl(k.Werte[dp])
	return ok && f == 1
}

// eigenbetrieb gibt das Thermostat an sein eigenes Wochenprogramm zurück.
func (c *CCU) eigenbetrieb(adr string) error {
	c.mu.RLock()
	k := c.kanaele[adr]
	c.mu.RUnlock()
	if k == nil {
		return nil
	}
	if k.hmip() {
		return c.roh(adr, "CONTROL_MODE", 0)
	}
	return c.roh(adr, "AUTO_MODE", true)
}

// finde sucht einen Kanal nach Adresse oder Name; dp grenzt mehrere Kanäle
// eines gleichnamigen Geräts ein.
func (c *CCU) finde(name, dp string, eigene map[string]string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.kanaele[name] != nil {
		return name
	}
	var treffer []string
	for a, k := range c.kanaele {
		if strings.EqualFold(k.Name, name) || strings.EqualFold(eigene[k.Geraet], name) || k.Geraet == name {
			treffer = append(treffer, a)
		}
	}
	sort.Strings(treffer)
	for _, a := range treffer {
		if _, da := c.kanaele[a].Werte[dp]; da {
			return a
		}
	}
	for _, a := range treffer {
		if b := c.beschr[a]; b[dp] != nil {
			return a
		}
	}
	if len(treffer) > 0 {
		return treffer[0]
	}
	return ""
}
