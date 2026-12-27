// Heim: Heizungssteuerung und offene Hausautomation für die CCU3.
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // die CCU bringt keine Zeitzonen für Go mit
)

var version = "entwicklung" // setzt der Build

const standardRepo = "mayhohm7-dev/Heim-"

// Logbuch behält die letzten Zeilen für die Oberfläche.
type Logbuch struct {
	mu sync.Mutex
	z  []string
}

func (l *Logbuch) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.z = append(l.z, strings.TrimSpace(string(b)))
	if len(l.z) > 200 {
		l.z = l.z[len(l.z)-200:]
	}
	return len(b), nil
}
func (l *Logbuch) zeilen() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string{}, l.z...)
}

func main() {
	daten := flag.String("daten", "/usr/local/addons/heim/daten", "Datenverzeichnis")
	basis := flag.String("basis", "", "Installationsverzeichnis für Selbstupdates")
	web := flag.String("web", "127.0.0.1:2180", "Adresse der Oberfläche")
	rueck := flag.String("rueck", "127.0.0.1:2181", "Adresse für Ereignisse der Funkdienste")
	ccu := flag.String("ccu", "127.0.0.1", "Adresse der CCU")
	hmip := flag.String("hmip-port", "32010", "Port HmIP-RF")
	bidcos := flag.String("bidcos-port", "32001", "Port BidCos-RF")
	regaP := flag.String("rega-port", "8183", "Port der ReGa")
	api := flag.String("github", "https://api.github.com", "GitHub-Adresse")
	claude := flag.String("claude", "https://api.anthropic.com", "Adresse der Claude-API")
	redmatic := flag.String("redmatic", "http://127.0.0.1:1880/addons/red/", "Adresse von RedMatic (Zigbee-Stick)")
	selbsttest := flag.Bool("selbsttest", false, "Konfiguration prüfen und beenden")
	freigeben := flag.Bool("freigeben", false, "alle Thermostate an ihr eigenes Wochenprogramm zurückgeben")
	zeigeVersion := flag.Bool("version", false, "Version anzeigen")
	flag.Parse()
	if *zeigeVersion {
		fmt.Println(version)
		return
	}
	k, err := ladeKonfig(filepath.Join(*daten, "konfig.json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "Konfiguration nicht lesbar:", err)
		os.Exit(1)
	}
	if *selbsttest {
		for i := range k.Raeume {
			if err := k.Raeume[i].pruefen(); err != nil {
				fmt.Fprintln(os.Stderr, k.Raeume[i].Name+":", err)
				os.Exit(1)
			}
		}
		fmt.Println("ok", version)
		return
	}
	c := neueCCU(*ccu, *hmip, *bidcos, *regaP, "http://"+*rueck)
	if *freigeben {
		for _, d := range c.dienste {
			c.geraeteLesen(d)
		}
		for _, r := range k.Raeume {
			if r.Aktiv {
				for _, a := range r.Thermostate {
					c.eigenbetrieb(a)
				}
			}
		}
		return
	}
	if os.Getenv("HEIM_SIMULATION") != "" {
		simStarten() // nur mit Build-Tag „simulation“ wirksam
	}
	time.Local = k.zone() // new Date() in Regeln soll die Ortszeit liefern
	lb := &Logbuch{}
	log.SetFlags(0)
	log.SetOutput(io.MultiWriter(zeitstempel{os.Stderr, k.zone()}, zeitstempel{lb, k.zone()}))
	log.Printf("Heim %s startet", version)

	z := neueZentrale(*daten, k, c)
	z.verlauf = neuerVerlauf(filepath.Join(*daten, "verlauf"))
	z.skripte = &Skripte{z: z}
	z.update = &Updater{z: z, basis: *basis, api: *api}
	var einmal sync.Once
	z.update.beenden = func() {
		einmal.Do(func() {
			z.verlauf.schreiben()
			os.Exit(codeNeustart)
		})
	}
	z.netz = neuesNetz(z)
	z.govee = neuesGovee(z)
	z.sensoren = neueSensoren(z)
	z.zigbee = neuesZigbee(z)
	z.zigbee.url = *redmatic
	z.regelbau = neuerRegelbau(z)
	z.regelbau.url = *claude
	z.skripte.neuStarten()

	go func() {
		m := http.NewServeMux()
		m.Handle("/", rpcServer(c.rueckruf))
		m.HandleFunc("/zigbee", z.sensoren.empfang)
		s := &http.Server{Addr: *rueck, Handler: m, ReadHeaderTimeout: 10 * time.Second}
		log.Fatalf("Rückkanal: %v", s.ListenAndServe())
	}()
	go func() {
		s := &http.Server{Addr: *web, Handler: neuesWeb(z, lb).handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
		log.Fatalf("Oberfläche: %v", s.ListenAndServe())
	}()
	go c.lauf()
	go z.lauf()
	go z.skripte.uhrLauf()
	go z.netz.lauf()
	go z.govee.lauf()
	go z.zigbee.lauf()
	go z.update.bestaetigen("http://" + *web + pfad + "api/lebt")
	if *basis != "" {
		go z.update.lauf()
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	z.verlauf.schreiben()
	log.Printf("Heim beendet")
}

type zeitstempel struct {
	w io.Writer
	l *time.Location
}

func (s zeitstempel) Write(b []byte) (int, error) {
	_, err := io.WriteString(s.w, time.Now().In(s.l).Format("02.01. 15:04:05 ")+string(b))
	return len(b), err
}
