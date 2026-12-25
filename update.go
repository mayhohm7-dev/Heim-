package main

// Selbstaktualisierung aus GitHub-Releases. Ablauf:
//  1. neue Version laden, Prüfsumme vergleichen, Selbsttest laufen lassen
//  2. „probe“ mit der alten Version anlegen, „aktuell“ umstellen, beenden
//  3. start.sh startet die neue Version; bestätigt sie sich nicht binnen
//     3 Minuten, stellt start.sh die alte wieder her und sperrt die neue.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const codeNeustart = 42 // Zeichen an start.sh: gewollter Wechsel

type Updater struct {
	mu       sync.Mutex
	z        *Zentrale
	basis    string // /usr/local/addons/heim, leer = kein Selbstupdate
	api      string
	neueste  string
	notiz    string
	geprueft time.Time
	fehler   string
	arbeitet bool
	beenden  func()
}

var (
	versionMuster = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	repoMuster    = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)
)

func neuer(a, b string) bool { // a neuer als b?
	if !versionMuster.MatchString(a) {
		return false
	}
	if !versionMuster.MatchString(b) {
		return true
	}
	x, y := strings.Split(a[1:], "."), strings.Split(b[1:], ".")
	for i := range x {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m > n
		}
	}
	return false
}

func (u *Updater) zeilen(datei string) []string {
	b, _ := os.ReadFile(filepath.Join(u.basis, datei))
	return strings.Fields(string(b))
}
func (u *Updater) gesperrt(v string) bool { return slices.Contains(u.zeilen("gesperrt"), v) }

func (u *Updater) vorhanden() []string {
	d, _ := os.ReadDir(filepath.Join(u.basis, "versionen"))
	l := []string{}
	for _, e := range d {
		if versionMuster.MatchString(e.Name()) {
			l = append(l, e.Name())
		}
	}
	sort.Slice(l, func(i, j int) bool { return neuer(l[i], l[j]) })
	return l
}

type release struct {
	Tag    string `json:"tag_name"`
	Text   string `json:"body"`
	Assets []struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	} `json:"assets"`
}

func (u *Updater) anfrage(url, accept, token string, warte time.Duration) (*http.Response, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "heim/"+version)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: warte}).Do(req)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case 200:
		return resp, nil
	case 404:
		err = errors.New("Auf GitHub liegt noch keine Version (oder das Repo ist privat und der Zugriffsschlüssel fehlt).")
	case 401:
		err = errors.New("GitHub lehnt den Zugriffsschlüssel ab.")
	case 403, 429:
		err = errors.New("GitHub hat das Abruflimit erreicht, nächster Versuch folgt.")
	default:
		err = fmt.Errorf("GitHub antwortet mit HTTP %d", resp.StatusCode)
	}
	resp.Body.Close()
	return nil, err
}

// pruefen fragt nach der neuesten Version; installieren=true spielt sie ein.
func (u *Updater) pruefen(installieren bool) (err error) {
	u.mu.Lock()
	if u.arbeitet {
		u.mu.Unlock()
		return errors.New("Es läuft schon eine Prüfung.")
	}
	u.arbeitet = true
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.arbeitet, u.geprueft, u.fehler = false, time.Now(), ""
		if err != nil {
			u.fehler = err.Error()
		}
		u.mu.Unlock()
	}()
	u.z.mu.Lock()
	k := u.z.k.Update
	u.z.mu.Unlock()
	if !repoMuster.MatchString(k.Repo) {
		return errors.New("Es ist noch kein GitHub-Repo eingetragen.")
	}
	resp, err := u.anfrage(u.api+"/repos/"+k.Repo+"/releases/latest", "application/vnd.github+json", k.Token, 30*time.Second)
	if err != nil {
		return err
	}
	var r release
	err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&r)
	resp.Body.Close()
	if err != nil {
		return err
	}
	if !versionMuster.MatchString(r.Tag) {
		return fmt.Errorf("Versionsname nicht erkannt: %s", r.Tag)
	}
	u.mu.Lock()
	u.neueste, u.notiz = r.Tag, r.Text
	u.mu.Unlock()
	if !installieren || u.basis == "" || !neuer(r.Tag, version) || u.gesperrt(r.Tag) {
		return nil
	}
	if _, e := os.Stat(filepath.Join(u.basis, "probe")); e == nil {
		return errors.New("Die laufende Version ist noch in der Probezeit, bitte in 3 Minuten erneut.")
	}
	return u.einspielen(r, k.Token)
}

func (u *Updater) einspielen(r release, token string) error {
	name := "heim-linux-" + runtime.GOARCH
	urls := map[string]string{}
	for _, a := range r.Assets {
		urls[a.Name] = a.URL
	}
	if urls[name] == "" || urls[name+".sha256"] == "" {
		return errors.New("Die Version auf GitHub ist unvollständig, nächster Versuch folgt.")
	}
	resp, err := u.anfrage(urls[name+".sha256"], "application/octet-stream", token, 30*time.Second)
	if err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	resp.Body.Close()
	if err != nil {
		return err
	}
	f := strings.Fields(string(b))
	if len(f) == 0 || len(f[0]) != 64 {
		return errors.New("Die Prüfsumme ist nicht lesbar.")
	}
	soll := f[0]
	if resp, err = u.anfrage(urls[name], "application/octet-stream", token, 10*time.Minute); err != nil {
		return err
	}
	defer resp.Body.Close()
	ziel := filepath.Join(u.basis, "versionen", r.Tag)
	tmp := filepath.Join(u.basis, "versionen", ".laden")
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	d, err := os.OpenFile(filepath.Join(tmp, "heim"), os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(d, h), io.LimitReader(resp.Body, 200<<20))
	if err == nil {
		err = d.Sync()
	}
	if e := d.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), soll) {
		return errors.New("Die Prüfsumme stimmt nicht, Download verworfen.")
	}
	ctx, stopp := context.WithTimeout(context.Background(), 60*time.Second)
	defer stopp()
	aus, err := exec.CommandContext(ctx, filepath.Join(tmp, "heim"), "-selbsttest", "-daten", u.z.verz).CombinedOutput()
	if err != nil {
		return fmt.Errorf("Selbsttest der neuen Version fehlgeschlagen: %s", strings.TrimSpace(string(aus)))
	}
	os.RemoveAll(ziel)
	if err := os.Rename(tmp, ziel); err != nil {
		return err
	}
	return u.wechseln(r.Tag, true)
}

func (u *Updater) wechseln(v string, probe bool) error {
	if probe {
		if err := schreibeSicher(filepath.Join(u.basis, "probe"), []byte(version+"\n"), 0o644); err != nil {
			return err
		}
	}
	if err := schreibeSicher(filepath.Join(u.basis, "aktuell"), []byte(v+"\n"), 0o644); err != nil {
		return err
	}
	log.Printf("Wechsel von %s auf %s", version, v)
	go func() { time.Sleep(time.Second); u.beenden() }()
	return nil
}

// zurueck nimmt die nächstältere Version und sperrt die laufende, damit die
// Automatik sie nicht gleich wieder holt.
func (u *Updater) zurueck() error {
	for _, v := range u.vorhanden() {
		if neuer(version, v) && !u.gesperrt(v) {
			g := append(u.zeilen("gesperrt"), version)
			if err := schreibeSicher(filepath.Join(u.basis, "gesperrt"), []byte(strings.Join(g, "\n")+"\n"), 0o644); err != nil {
				return err
			}
			os.Remove(filepath.Join(u.basis, "probe"))
			return u.wechseln(v, false)
		}
	}
	return errors.New("Es ist keine ältere Version gespeichert.")
}

// bestaetigen beendet die Probezeit, wenn Oberfläche und Regelung laufen.
func (u *Updater) bestaetigen(selbst string) {
	if u.basis == "" {
		return
	}
	start := time.Now()
	for time.Since(start) < 170*time.Second {
		time.Sleep(5 * time.Second)
		if time.Since(start) < 45*time.Second {
			continue
		}
		resp, err := (&http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}).Get(selbst)
		if err != nil {
			continue
		}
		resp.Body.Close()
		u.z.mu.Lock()
		lebt := time.Since(u.z.takt) < 30*time.Second
		u.z.mu.Unlock()
		if resp.StatusCode != 200 || !lebt {
			continue
		}
		p := filepath.Join(u.basis, "probe")
		if _, err := os.Stat(p); err == nil {
			os.Remove(p)
			log.Printf("Version %s bestätigt", version)
		}
		u.aufraeumen()
		return
	}
	log.Printf("Version %s konnte sich nicht bestätigen", version)
}

func (u *Updater) aufraeumen() {
	behalten := 0
	for _, v := range u.vorhanden() {
		if v == version {
			continue
		}
		if behalten++; behalten > 2 {
			os.RemoveAll(filepath.Join(u.basis, "versionen", v))
		}
	}
}

func (u *Updater) lauf() {
	time.Sleep(90 * time.Second)
	for {
		u.z.mu.Lock()
		auto := u.z.k.Update.Auto
		u.z.mu.Unlock()
		if auto {
			if err := u.pruefen(true); err != nil {
				log.Printf("Update: %v", err)
			}
		}
		time.Sleep(10 * time.Minute)
	}
}
