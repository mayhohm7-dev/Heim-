package main

// Govee-Lampen über die lokale LAN-Schnittstelle (UDP, ohne Cloud).
// Suche an Port 4001, Antworten kommen an Port 4002, Befehle gehen an 4003.
// In der Govee-App muss je Gerät „LAN-Steuerung“ eingeschaltet sein.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Lampe struct {
	ID       string    `json:"id"`
	Art      string    `json:"art,omitempty"` // leer = Govee
	NurWeiss bool      `json:"nurWeiss,omitempty"`
	Modell   string    `json:"modell"`
	IP       string    `json:"ip"`
	Name     string    `json:"name"`
	An       bool      `json:"an"`
	Hell     int       `json:"hell"`  // 1 bis 100
	Farbe    string    `json:"farbe"` // #rrggbb
	Weiss    int       `json:"weiss"` // Kelvin, 0 = Farbe
	Gemeldet time.Time `json:"gemeldet"`
}

type Govee struct {
	mu        sync.Mutex
	z         *Zentrale
	datei     string
	lampen    map[string]*Lampe
	sock      *net.UDPConn
	fehler    string
	lausch    string
	gruppe    *net.UDPAddr
	suchPort  int
	stellPort int
	yeeMu     sync.Mutex
	yeePort   int
}

func neuesGovee(z *Zentrale) *Govee {
	g := &Govee{z: z, datei: filepath.Join(z.verz, "lampen.json"), lampen: map[string]*Lampe{}, lausch: "0.0.0.0:4002",
		gruppe: &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 4001}, suchPort: 4001, stellPort: 4003, yeePort: 55443}
	if b, err := os.ReadFile(g.datei); err == nil {
		if json.Unmarshal(b, &g.lampen) != nil || g.lampen == nil {
			log.Print("Lampen nicht lesbar, beginne neu")
			g.lampen = map[string]*Lampe{}
		}
	}
	return g
}

// sichern: g.mu muss gehalten werden.
func (g *Govee) sichern() {
	if err := speichereJSON(g.datei, g.lampen); err != nil {
		log.Printf("Lampen nicht gespeichert: %v", err)
	}
}

func (g *Govee) oeffnen() error {
	a, err := net.ResolveUDPAddr("udp4", g.lausch)
	if err != nil {
		return err
	}
	s, err := net.ListenUDP("udp4", a)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		g.fehler = "Port 4002 ist belegt, vermutlich nutzt ihn ein anderes Programm (" + err.Error() + ")"
		return err
	}
	g.sock, g.fehler = s, ""
	go g.empfangen(s)
	return nil
}

func (g *Govee) lauf() {
	go g.yeeLauf()
	for g.oeffnen() != nil {
		time.Sleep(time.Minute)
	}
	for i := 0; ; i++ {
		if i%20 == 0 { // alle 10 Minuten: neue Lampen und geänderte Adressen
			g.suchen(false)
		}
		for _, l := range g.liste() {
			if l.Art != "" {
				continue
			}
			g.sende(l.IP, g.stellPort, "devStatus", map[string]any{})
		}
		time.Sleep(30 * time.Second)
	}
}

func (g *Govee) sende(ip string, port int, cmd string, daten any) error {
	a := net.ParseIP(ip)
	g.mu.Lock()
	s := g.sock
	g.mu.Unlock()
	if s == nil {
		return errors.New("Die Verbindung zu den Lampen ist noch nicht offen.")
	}
	if a == nil {
		return fmt.Errorf("Ungültige Adresse %q", ip)
	}
	b, _ := json.Marshal(map[string]any{"msg": map[string]any{"cmd": cmd, "data": daten}})
	_, err := s.WriteToUDP(b, &net.UDPAddr{IP: a, Port: port})
	return err
}

// suchen fragt per Rundruf, bei gruendlich zusätzlich jedes Gerät im Heimnetz
// einzeln, denn manche WLANs halten Rundrufe zurück.
func (g *Govee) suchen(gruendlich bool) {
	if gruendlich {
		g.yeeSuchen()
	}
	frage := map[string]any{"account_topic": "reserve"}
	g.sende(g.gruppe.IP.String(), g.gruppe.Port, "scan", frage)
	ziele := map[string]bool{}
	for _, l := range g.liste() {
		if l.Art == "" {
			ziele[l.IP] = true
		}
	}
	if gruendlich && g.z.netz != nil {
		for _, n := range g.z.netz.liste() {
			if n.Da && n.IP != "" {
				ziele[n.IP] = true
			}
		}
	}
	for ip := range ziele {
		g.sende(ip, g.suchPort, "scan", frage)
	}
}

func (g *Govee) empfangen(s *net.UDPConn) {
	buf := make([]byte, 4096)
	for {
		n, von, err := s.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(time.Second)
			continue
		}
		g.antwort(append([]byte(nil), buf[:n]...), von.IP.String())
	}
}

var goveeID = regexp.MustCompile(`^[0-9A-Fa-f:]{11,30}$`)

func (g *Govee) antwort(b []byte, ip string) {
	var m struct {
		Msg struct {
			Cmd  string `json:"cmd"`
			Data struct {
				Device     string `json:"device"`
				Sku        string `json:"sku"`
				OnOff      *int   `json:"onOff"`
				Brightness int    `json:"brightness"`
				Color      struct{ R, G, B uint8 }
				Kelvin     int `json:"colorTemInKelvin"`
			} `json:"data"`
		} `json:"msg"`
	}
	if json.Unmarshal(b, &m) != nil {
		return
	}
	d := m.Msg.Data
	name := ""
	if m.Msg.Cmd == "scan" && g.z.netz != nil {
		name = g.z.netz.nameVon(ip)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch m.Msg.Cmd {
	case "scan":
		if !goveeID.MatchString(d.Device) || len(d.Sku) > 20 {
			return
		}
		l := g.lampen[d.Device]
		if l == nil {
			if len(g.lampen) >= 50 {
				return
			}
			if name == "" {
				name = "Govee " + d.Sku
			}
			l = &Lampe{ID: d.Device, Modell: d.Sku, IP: ip, Name: name, Hell: 100, Farbe: "#ffffff"}
			g.lampen[d.Device] = l
			g.sichern()
			log.Printf("Lampe gefunden: %s (%s, %s)", name, d.Sku, ip)
		} else if l.IP != ip {
			l.IP = ip
			g.sichern()
		}
		l.Gemeldet = time.Now()
	case "devStatus":
		if d.OnOff == nil {
			return
		}
		for _, l := range g.lampen {
			if l.IP == ip && l.Art == "" {
				l.An, l.Hell, l.Weiss, l.Gemeldet = *d.OnOff == 1, d.Brightness, d.Kelvin, time.Now()
				l.Farbe = fmt.Sprintf("#%02x%02x%02x", d.Color.R, d.Color.G, d.Color.B)
			}
		}
	}
}

func (g *Govee) liste() []Lampe {
	g.mu.Lock()
	defer g.mu.Unlock()
	l := []Lampe{}
	for _, x := range g.lampen {
		l = append(l, *x)
	}
	sort.Slice(l, func(i, j int) bool { return l[i].Name+l[i].ID < l[j].Name+l[j].ID })
	return l
}

func (g *Govee) finde(name string) string {
	for _, l := range g.liste() {
		if l.ID == name || strings.EqualFold(l.Name, name) {
			return l.ID
		}
	}
	return ""
}

type LichtBefehl struct {
	An    *bool
	Hell  *int
	Farbe *string
	Weiss *int
}

var farbMuster = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

func (b LichtBefehl) pruefen() error {
	if b.Hell != nil && (*b.Hell < 1 || *b.Hell > 100) {
		return errors.New("Die Helligkeit muss zwischen 1 und 100 liegen.")
	}
	if b.Farbe != nil && !farbMuster.MatchString(*b.Farbe) {
		return errors.New("Die Farbe bitte wie #ff8800 angeben.")
	}
	if b.Weiss != nil && (*b.Weiss < 2000 || *b.Weiss > 9000) {
		return errors.New("Der Weißton muss zwischen 2000 und 9000 Kelvin liegen.")
	}
	return nil
}

func (g *Govee) stelle(id string, b LichtBefehl) error {
	g.mu.Lock()
	l := g.lampen[id]
	ip, stand := "", Lampe{}
	if l != nil {
		ip, stand = l.IP, *l
	}
	g.mu.Unlock()
	if l == nil {
		return errors.New("Diese Lampe ist nicht bekannt.")
	}
	if err := b.pruefen(); err != nil {
		return err
	}
	if b == (LichtBefehl{}) {
		return errors.New("Kein Befehl angegeben.")
	}
	if stand.Art == yeelight {
		return g.yeeStelle(stand, b)
	}
	type schritt struct {
		cmd   string
		daten map[string]any
	}
	var s []schritt
	if b.An != nil {
		w := 0
		if *b.An {
			w = 1
		}
		s = append(s, schritt{"turn", map[string]any{"value": w}})
	}
	if b.Farbe != nil {
		n, _ := strconv.ParseUint((*b.Farbe)[1:], 16, 32)
		s = append(s, schritt{"colorwc", map[string]any{"color": map[string]any{"r": n >> 16, "g": n >> 8 & 255, "b": n & 255}, "colorTemInKelvin": 0}})
	}
	if b.Weiss != nil {
		s = append(s, schritt{"colorwc", map[string]any{"color": map[string]any{"r": 0, "g": 0, "b": 0}, "colorTemInKelvin": *b.Weiss}})
	}
	if b.Hell != nil {
		s = append(s, schritt{"brightness", map[string]any{"value": *b.Hell}})
	}
	for i, x := range s {
		if i > 0 {
			time.Sleep(100 * time.Millisecond) // die Lampen verschlucken sonst Befehle
		}
		if err := g.sende(ip, g.stellPort, x.cmd, x.daten); err != nil {
			return err
		}
	}
	go func() {
		time.Sleep(700 * time.Millisecond)
		g.sende(ip, g.stellPort, "devStatus", map[string]any{})
	}()
	return nil
}
