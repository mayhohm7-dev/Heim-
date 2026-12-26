package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

// Schaltpunkt: ab dieser Uhrzeit gilt diese Temperatur.
type Schaltpunkt struct {
	Ab   string  `json:"ab"`
	Temp float64 `json:"temp"`
}

type Raum struct {
	ID               string           `json:"id"`
	Name             string           `json:"name"`
	Aktiv            bool             `json:"aktiv"` // steuert Heim diesen Raum?
	Thermostate      []string         `json:"thermostate"`
	Fenster          []string         `json:"fenster"`
	Profil           [7][]Schaltpunkt `json:"profil"` // 0 = Montag
	FensterTemp      float64          `json:"fensterTemp"`
	FensterWarteSek  int              `json:"fensterWarteSek"`
	FensterWarnenMin int              `json:"fensterWarnenMin"`
}

type Urlaub struct {
	Von  string  `json:"von"` // 2027-07-01T10:00
	Bis  string  `json:"bis"`
	Temp float64 `json:"temp"`
}

type UpdateKonfig struct {
	Repo  string `json:"repo"`
	Token string `json:"token"`
	Auto  bool   `json:"auto"`
}

// Konfig ist alles, was der Nutzer einstellt. Liegt nur auf der CCU.
type Konfig struct {
	PasswortHash string            `json:"passwortHash"`
	Zeitzone     string            `json:"zeitzone"`
	HeizungAus   bool              `json:"heizungAus"` // Sommerbetrieb
	Weg          bool              `json:"weg"`
	WegTemp      float64           `json:"wegTemp"`
	Urlaub       Urlaub            `json:"urlaub"`
	Raeume       []Raum            `json:"raeume"`
	Namen        map[string]string `json:"namen"`
	MeldeURL     string            `json:"meldeUrl"`
	Update       UpdateKonfig      `json:"update"`
	SkriptAus    map[string]bool   `json:"skriptAus"`
	Fritz        FritzKonfig       `json:"fritz"`
	KISchluessel string            `json:"kiSchluessel,omitempty"` // Claude-API, verlässt die CCU nur dorthin
}

func standardProfil() [7][]Schaltpunkt {
	var p [7][]Schaltpunkt
	for i := range p {
		if i < 5 {
			p[i] = []Schaltpunkt{{"06:00", 21}, {"22:00", 17}}
		} else {
			p[i] = []Schaltpunkt{{"07:30", 21}, {"23:00", 17}}
		}
	}
	return p
}

func neueKonfig() *Konfig {
	return &Konfig{
		Zeitzone: "Europe/Berlin", WegTemp: 17,
		Urlaub: Urlaub{Temp: 15},
		Update: UpdateKonfig{Repo: standardRepo, Auto: true},
		Fritz:  FritzKonfig{An: true, Adresse: "fritz.box"},
		Namen:  map[string]string{}, SkriptAus: map[string]bool{},
	}
}

func ladeKonfig(datei string) (*Konfig, error) {
	k := neueKonfig()
	b, err := os.ReadFile(datei)
	if errors.Is(err, os.ErrNotExist) {
		return k, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, k); err != nil {
		return nil, err
	}
	if k.Namen == nil {
		k.Namen = map[string]string{}
	}
	if k.SkriptAus == nil {
		k.SkriptAus = map[string]bool{}
	}
	return k, nil
}

// schreibeSicher schreibt erst eine neue Datei und tauscht dann: ein
// Stromausfall hinterlässt entweder den alten oder den neuen Stand.
func schreibeSicher(datei string, b []byte, rechte os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(datei), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(datei), ".neu-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		if err = f.Chmod(rechte); err == nil {
			err = f.Sync()
		}
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), datei)
}

func speichereJSON(datei string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return schreibeSicher(datei, b, 0o600)
}

var uhrzeitMuster = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

func (r *Raum) pruefen() error {
	if r.Name == "" || len(r.Name) > 80 {
		return errors.New("Der Raum braucht einen Namen (höchstens 80 Zeichen).")
	}
	if r.FensterTemp < tempMin || r.FensterTemp > tempMax {
		return errors.New("Die Temperatur bei offenem Fenster muss zwischen 5 und 30 °C liegen.")
	}
	if r.FensterWarteSek < 0 || r.FensterWarteSek > 3600 || r.FensterWarnenMin < 0 || r.FensterWarnenMin > 1440 {
		return errors.New("Die Fensterzeiten liegen außerhalb des erlaubten Bereichs.")
	}
	for i := range r.Profil {
		if len(r.Profil[i]) > 24 {
			return errors.New("Mehr als 24 Schaltpunkte pro Tag sind nicht möglich.")
		}
		gesehen := map[string]bool{}
		for _, s := range r.Profil[i] {
			if !uhrzeitMuster.MatchString(s.Ab) {
				return errors.New("Uhrzeit nicht erkannt: " + s.Ab)
			}
			if gesehen[s.Ab] {
				return errors.New("Die Uhrzeit " + s.Ab + " kommt an einem Tag doppelt vor.")
			}
			gesehen[s.Ab] = true
			if s.Temp < tempMin || s.Temp > tempMax {
				return errors.New("Temperaturen müssen zwischen 5 und 30 °C liegen.")
			}
		}
		sort.Slice(r.Profil[i], func(a, b int) bool { return r.Profil[i][a].Ab < r.Profil[i][b].Ab })
		if r.Profil[i] == nil {
			r.Profil[i] = []Schaltpunkt{}
		}
	}
	return nil
}

func (k *Konfig) zone() *time.Location {
	if l, err := time.LoadLocation(k.Zeitzone); err == nil {
		return l
	}
	return time.Local
}

// kopie über JSON: Konfig enthält nur Daten.
func (k *Konfig) kopie() *Konfig {
	b, _ := json.Marshal(k)
	n := &Konfig{}
	json.Unmarshal(b, n)
	return n
}
