//go:build simulation

package main

// Nachgebaute Funkdienste für Tests und Vorschau ohne CCU:
//   go run -tags simulation . -sim ...

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

type simGeraet struct {
	adr, typ string
	kanaele  []string // Typ je Kanal, ab 0
}

type Sim struct {
	mu      sync.Mutex
	name    string
	ger     []simGeraet
	werte   map[string]map[string]any
	rueck   map[string]string // interface_id -> URL
	befehle []string
	taub    bool // nimmt Befehle an, führt sie aber nicht aus
}

func neueSim(name string, ger []simGeraet) *Sim {
	s := &Sim{name: name, ger: ger, werte: map[string]map[string]any{}, rueck: map[string]string{}}
	for _, g := range ger {
		for i, t := range g.kanaele {
			w := map[string]any{}
			switch t {
			case "MAINTENANCE":
				w["UNREACH"], w["CONFIG_PENDING"] = false, false
				if name == "HmIP-RF" {
					w["LOW_BAT"] = false
				} else {
					w["LOWBAT"] = false
				}
			case "HEATING_CLIMATECONTROL_TRANSCEIVER":
				w["SET_POINT_TEMPERATURE"], w["ACTUAL_TEMPERATURE"], w["SET_POINT_MODE"], w["LEVEL"] = 19.0, 20.3, 0, 0.23
			case "CLIMATECONTROL_RT_TRANSCEIVER":
				w["SET_TEMPERATURE"], w["ACTUAL_TEMPERATURE"], w["CONTROL_MODE"], w["VALVE_STATE"] = 18.0, 18.6, 0, 12
			case "SHUTTER_CONTACT":
				if name == "HmIP-RF" {
					w["STATE"] = 0
				} else {
					w["STATE"] = false
				}
			}
			s.werte[fmt.Sprintf("%s:%d", g.adr, i)] = w
		}
	}
	return s
}

func simTyp(v any) string {
	switch v.(type) {
	case bool:
		return "BOOL"
	case int:
		return "INTEGER"
	}
	return "FLOAT"
}

func (s *Sim) beschr(adr string) map[string]any {
	m := map[string]any{}
	add := func(dp, typ string, op int, lo, hi, def any, einheit string) {
		m[dp] = map[string]any{"ID": dp, "TYPE": typ, "OPERATIONS": op, "MIN": lo, "MAX": hi, "DEFAULT": def, "UNIT": einheit, "FLAGS": 1, "TAB_ORDER": len(m), "CONTROL": ""}
	}
	for dp, w := range s.werte[adr] {
		switch {
		case strings.HasPrefix(dp, "SET_") && strings.HasSuffix(dp, "TEMPERATURE"):
			add(dp, "FLOAT", 7, 4.5, 30.5, 20.0, "C")
		case simTyp(w) == "BOOL":
			add(dp, "BOOL", 5, false, true, false, "")
		case simTyp(w) == "INTEGER":
			add(dp, "INTEGER", 5, 0, 100, 0, "")
		default:
			add(dp, "FLOAT", 5, -40.0, 100.0, 0.0, "")
		}
	}
	if s.werte[adr]["SET_POINT_TEMPERATURE"] != nil {
		add("CONTROL_MODE", "INTEGER", 2, 0, 3, 0, "")
	}
	if s.werte[adr]["SET_TEMPERATURE"] != nil {
		add("MANU_MODE", "FLOAT", 2, 4.5, 30.5, 20.0, "C")
		add("AUTO_MODE", "ACTION", 2, false, true, false, "")
	}
	return m
}

func (s *Sim) melde(adr, dp string, w any) {
	s.mu.Lock()
	s.werte[adr][dp] = w
	r := map[string]string{}
	for id, u := range s.rueck {
		r[id] = u
	}
	s.mu.Unlock()
	for id, u := range r {
		rpcAufruf(u, "system.multicall", []any{map[string]any{"methodName": "event", "params": []any{id, adr, dp, w}}})
	}
}

func (s *Sim) setze(adr string, m map[string]any) {
	s.mu.Lock()
	s.befehle = append(s.befehle, fmt.Sprint(adr, " ", m))
	taub := s.taub
	s.mu.Unlock()
	if taub {
		return
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		for dp, w := range m {
			switch dp {
			case "CONTROL_MODE":
				s.melde(adr, "SET_POINT_MODE", w)
			case "MANU_MODE":
				s.melde(adr, "CONTROL_MODE", 1)
				s.melde(adr, "SET_TEMPERATURE", w)
			case "AUTO_MODE":
				s.melde(adr, "CONTROL_MODE", 0)
			default:
				s.melde(adr, dp, w)
			}
		}
	}()
}

func (s *Sim) zahlBefehle() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.befehle) }

func (s *Sim) liste() []any {
	l := []any{}
	for _, g := range s.ger {
		kinder := []any{}
		for i := range g.kanaele {
			kinder = append(kinder, fmt.Sprintf("%s:%d", g.adr, i))
		}
		l = append(l, map[string]any{"ADDRESS": g.adr, "TYPE": g.typ, "PARENT": "", "CHILDREN": kinder, "VERSION": 1, "FLAGS": 1, "FIRMWARE": "1.0", "PARAMSETS": []any{"MASTER"}, "RX_MODE": 1, "INTERFACE": s.name, "RF_ADDRESS": 1})
		for i, t := range g.kanaele {
			l = append(l, map[string]any{"ADDRESS": fmt.Sprintf("%s:%d", g.adr, i), "TYPE": t, "PARENT": g.adr, "PARENT_TYPE": g.typ, "INDEX": i, "VERSION": 1, "FLAGS": 1, "PARAMSETS": []any{"MASTER", "VALUES"}, "AES_ACTIVE": 0, "DIRECTION": 1, "LINK_SOURCE_ROLES": "", "LINK_TARGET_ROLES": ""})
		}
	}
	return l
}

func (s *Sim) ruf(methode string, p []any) (any, error) {
	str := func(i int) string {
		if i < len(p) {
			t, _ := p[i].(string)
			return t
		}
		return ""
	}
	switch methode {
	case "listDevices":
		return s.liste(), nil
	case "init":
		s.mu.Lock()
		if str(1) != "" {
			s.rueck[str(1)] = str(0)
		}
		s.mu.Unlock()
		if str(1) != "" && !strings.HasPrefix(str(1), "heim_") { // ReGa will die Geräte gemeldet bekommen
			go func() {
				time.Sleep(500 * time.Millisecond)
				rpcAufruf(str(0), "newDevices", str(1), s.liste())
			}()
		}
		return "", nil
	case "getParamsetDescription":
		s.mu.Lock()
		defer s.mu.Unlock()
		if str(1) != "VALUES" {
			return map[string]any{}, nil
		}
		return s.beschr(str(0)), nil
	case "getValue":
		s.mu.Lock()
		defer s.mu.Unlock()
		if w, da := s.werte[str(0)][str(1)]; da {
			return w, nil
		}
		return nil, rpcFehler{-5, "Unknown Parameter"}
	case "getParamset":
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.werte[str(0)], nil
	case "setValue":
		s.setze(str(0), map[string]any{str(1): p[2]})
		return "", nil
	case "putParamset":
		m, _ := p[2].(map[string]any)
		s.setze(str(0), m)
		return "", nil
	case "system.listMethods":
		return []any{"init", "listDevices", "getParamsetDescription", "getValue", "setValue", "putParamset"}, nil
	}
	return "", nil
}

func simHmIP() *Sim {
	t := []string{"MAINTENANCE", "HEATING_CLIMATECONTROL_TRANSCEIVER"}
	f := []string{"MAINTENANCE", "SHUTTER_CONTACT"}
	return neueSim("HmIP-RF", []simGeraet{{"000A1BE9900001", "HmIP-eTRV-2", t}, {"000A1BE9900002", "HmIP-eTRV-2", t}, {"00109BE9900003", "HmIP-SWDO", f}, {"00109BE9900004", "HmIP-SWDO", f}})
}
func simBidCos() *Sim {
	return neueSim("BidCos-RF", []simGeraet{{"MEQ0000001", "HM-CC-RT-DN", []string{"MAINTENANCE", "WEATHER_RECEIVER", "CLIMATECONTROL_RECEIVER", "WINDOW_SWITCH_RECEIVER", "CLIMATECONTROL_RT_TRANSCEIVER"}}, {"MEQ0000002", "HM-Sec-SCo", []string{"MAINTENANCE", "SHUTTER_CONTACT"}}})
}

func simStarten() {
	for port, s := range map[string]*Sim{"32010": simHmIP(), "32001": simBidCos()} {
		h := rpcServer(s.ruf)
		sim := s
		mux := http.NewServeMux()
		mux.HandleFunc("/sim", func(w http.ResponseWriter, r *http.Request) { // /sim?a=ADRESSE&d=DP&z=1.5
			q := r.URL.Query()
			var v any
			switch sim.werte[q.Get("a")][q.Get("d")].(type) {
			case bool:
				v = q.Get("z") == "1"
			case int:
				var n int
				fmt.Sscan(q.Get("z"), &n)
				v = n
			default:
				var f float64
				fmt.Sscan(q.Get("z"), &f)
				v = f
			}
			sim.melde(q.Get("a"), q.Get("d"), v)
			sim.mu.Lock()
			fmt.Fprintln(w, strings.Join(sim.befehle, "\n"))
			sim.mu.Unlock()
		})
		mux.Handle("/", h)
		go http.ListenAndServe("127.0.0.1:"+port, mux)
	}
}
