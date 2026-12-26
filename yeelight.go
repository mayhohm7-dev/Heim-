package main

// Yeelight-Lampen über ihre LAN-Steuerung: JSON-Zeilen über TCP, Port 55443.
// Die Lampen stehen in derselben Liste wie die von Govee (Art "yeelight").

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"time"
)

const yeelight = "yeelight"

var yeeFragen = []any{"power", "bright", "color_mode", "ct", "rgb", "active_mode", "nl_br"}

type yeeDraht struct {
	c  net.Conn
	r  *bufio.Reader
	nr int
}

func yeeVerbinden(ip string, port int) (*yeeDraht, error) {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(port)), 1500*time.Millisecond)
	if err != nil {
		return nil, errors.New("Die Lampe antwortet nicht. Ist sie am Strom und die LAN-Steuerung eingeschaltet?")
	}
	return &yeeDraht{c: c, r: bufio.NewReaderSize(c, 8192)}, nil
}

func (d *yeeDraht) ruf(methode string, param ...any) ([]string, error) {
	d.nr++
	b, _ := json.Marshal(map[string]any{"id": d.nr, "method": methode, "params": param})
	d.c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := d.c.Write(append(b, '\r', '\n')); err != nil {
		return nil, err
	}
	for {
		z, err := d.r.ReadSlice('\n')
		if err != nil {
			return nil, errors.New("Die Lampe hat den Befehl nicht bestätigt.")
		}
		var a struct {
			ID     int
			Result []any
			Error  *struct{ Message string }
		}
		if json.Unmarshal(z, &a) != nil || a.ID != d.nr {
			continue // zwischendurch meldet die Lampe geänderte Werte
		}
		if a.Error != nil {
			return nil, fmt.Errorf("Die Lampe lehnt ab: %s", a.Error.Message)
		}
		l := []string{}
		for _, x := range a.Result {
			l = append(l, fmt.Sprint(x))
		}
		return l, nil
	}
}

// lies überträgt den Zustand in l; g.mu darf dabei nicht gehalten werden.
func (d *yeeDraht) lies(l *Lampe) error {
	w, err := d.ruf("get_prop", yeeFragen...)
	if err != nil {
		return err
	}
	if len(w) != len(yeeFragen) || w[0] != "on" && w[0] != "off" {
		return errors.New("Das Gerät antwortet nicht wie eine Yeelight-Lampe.")
	}
	zahl := func(i int) int { n, _ := strconv.Atoi(w[i]); return n }
	l.An, l.Hell, l.Weiss, l.Gemeldet = w[0] == "on", zahl(1), 0, time.Now()
	if w[5] == "1" && zahl(6) > 0 {
		l.Hell = zahl(6) // Mondlicht hat eine eigene Helligkeit
	}
	l.NurWeiss = zahl(4) == 0
	if l.NurWeiss || w[2] == "2" {
		l.Weiss = zahl(3)
	} else {
		l.Farbe = fmt.Sprintf("#%06x", zahl(4)&0xffffff)
	}
	return nil
}

// yeeSuchen klopft bei jedem Gerät an, das gerade im Heimnetz ist.
func (g *Govee) yeeSuchen() {
	if g.z.netz == nil {
		return
	}
	for _, n := range g.z.netz.liste() {
		if n.Da && net.ParseIP(n.IP) != nil {
			go g.yeePruefen(n)
		}
	}
}

func (g *Govee) yeePruefen(n NetzGeraet) {
	d, err := yeeVerbinden(n.IP, g.yeePort)
	if err != nil {
		return
	}
	defer d.c.Close()
	neu := Lampe{ID: "yee-" + n.MAC, Art: yeelight, Modell: "Yeelight", IP: n.IP, Name: n.anzeige(), Farbe: "#ffffff"}
	if d.lies(&neu) != nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lampen[neu.ID] != nil || len(g.lampen) >= 50 {
		return // bekannte Lampen hält yeeLauf aktuell
	}
	g.lampen[neu.ID] = &neu
	g.sichern()
	log.Printf("Lampe gefunden: %s (Yeelight, %s)", neu.Name, neu.IP)
}

func (g *Govee) yeeLauf() {
	for {
		g.yeeAbfragen()
		time.Sleep(30 * time.Second)
	}
}

func (g *Govee) yeeAbfragen() {
	adr := map[string]string{} // die FRITZ!Box kann neue Adressen vergeben
	if g.z.netz != nil {
		for _, n := range g.z.netz.liste() {
			adr["yee-"+n.MAC] = n.IP
		}
	}
	for _, l := range g.liste() {
		if l.Art != yeelight {
			continue
		}
		if ip := adr[l.ID]; ip != "" && ip != l.IP {
			l.IP = ip
			g.mu.Lock()
			if x := g.lampen[l.ID]; x != nil {
				x.IP = ip
				g.sichern()
			}
			g.mu.Unlock()
		}
		g.yeeMu.Lock()
		if d, err := yeeVerbinden(l.IP, g.yeePort); err == nil {
			if d.lies(&l) == nil {
				g.yeeMerken(l)
			}
			d.c.Close()
		}
		g.yeeMu.Unlock()
	}
}

func (g *Govee) yeeMerken(l Lampe) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if x := g.lampen[l.ID]; x != nil {
		x.An, x.Hell, x.Farbe, x.Weiss, x.NurWeiss, x.Gemeldet = l.An, l.Hell, l.Farbe, l.Weiss, l.NurWeiss, l.Gemeldet
	}
}

func (g *Govee) yeeStelle(l Lampe, b LichtBefehl) error {
	if b.Farbe != nil && l.NurWeiss {
		return errors.New("Diese Lampe kann nur Weiß, keine Farben.")
	}
	g.yeeMu.Lock()
	defer g.yeeMu.Unlock()
	d, err := yeeVerbinden(l.IP, g.yeePort)
	if err != nil {
		return err
	}
	defer d.c.Close()
	if b.An != nil && !*b.An {
		_, err = d.ruf("set_power", "off", "smooth", 300)
	} else {
		// Eine ausgeschaltete Yeelight nimmt nur das Einschalten an.
		modus := 0
		if b.Weiss != nil {
			modus = 1
		}
		if b.Farbe != nil {
			modus = 2
		}
		_, err = d.ruf("set_power", "on", "smooth", 300, modus)
		if err == nil && b.Farbe != nil {
			n, _ := strconv.ParseUint(strings.TrimPrefix(*b.Farbe, "#"), 16, 32)
			_, err = d.ruf("set_rgb", max(n, 1), "smooth", 300)
		}
		if err == nil && b.Weiss != nil {
			unten := 1700
			if l.NurWeiss {
				unten = 2700
			}
			_, err = d.ruf("set_ct_abx", min(max(*b.Weiss, unten), 6500), "smooth", 300)
		}
		if err == nil && b.Hell != nil {
			_, err = d.ruf("set_bright", *b.Hell, "smooth", 300)
		}
	}
	if err == nil && d.lies(&l) == nil {
		g.yeeMerken(l)
	}
	return err
}
