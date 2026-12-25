package main

// XML-RPC, so wie es die Funkdienste der CCU sprechen (Client und Rückkanal).

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type rpcFehler struct {
	Code int
	Text string
}

func (f rpcFehler) Error() string { return fmt.Sprintf("CCU-Fehler %d: %s", f.Code, f.Text) }

func rpcWert(b *bytes.Buffer, v any) {
	b.WriteString("<value>")
	switch x := v.(type) {
	case nil:
		b.WriteString("<string></string>")
	case bool:
		n := 0
		if x {
			n = 1
		}
		fmt.Fprintf(b, "<boolean>%d</boolean>", n)
	case int:
		fmt.Fprintf(b, "<i4>%d</i4>", x)
	case float64:
		fmt.Fprintf(b, "<double>%s</double>", strconv.FormatFloat(x, 'f', 6, 64))
	case string:
		b.WriteString("<string>")
		xmlLatin1(b, x)
		b.WriteString("</string>")
	case []any:
		b.WriteString("<array><data>")
		for _, e := range x {
			rpcWert(b, e)
		}
		b.WriteString("</data></array>")
	case map[string]any:
		b.WriteString("<struct>")
		for k, e := range x {
			b.WriteString("<member><name>")
			xmlLatin1(b, k)
			b.WriteString("</name>")
			rpcWert(b, e)
			b.WriteString("</member>")
		}
		b.WriteString("</struct>")
	default:
		b.WriteString("<string>")
		xmlLatin1(b, fmt.Sprint(x))
		b.WriteString("</string>")
	}
	b.WriteString("</value>")
}

// Alles außerhalb von ASCII wird als Zeichenreferenz geschrieben, damit die
// Kodierung keine Rolle spielt.
func xmlLatin1(b *bytes.Buffer, s string) {
	for _, r := range s {
		switch {
		case r == '<':
			b.WriteString("&lt;")
		case r == '>':
			b.WriteString("&gt;")
		case r == '&':
			b.WriteString("&amp;")
		case r > 126:
			fmt.Fprintf(b, "&#%d;", r)
		default:
			b.WriteRune(r)
		}
	}
}

// latin1Leser wandelt ISO-8859-1 nach UTF-8.
type latin1Leser struct {
	r    io.Reader
	rest []byte
}

func (l *latin1Leser) Read(p []byte) (int, error) {
	if len(l.rest) == 0 {
		buf := make([]byte, 2048)
		n, err := l.r.Read(buf)
		if n == 0 {
			return 0, err
		}
		l.rest = []byte(vonLatin1(buf[:n]))
	}
	n := copy(p, l.rest)
	l.rest = l.rest[n:]
	return n, nil
}

func vonLatin1(b []byte) string {
	out := make([]byte, 0, len(b)+16)
	for _, c := range b {
		out = utf8.AppendRune(out, rune(c))
	}
	return string(out)
}

func rpcDecoder(r io.Reader) *xml.Decoder {
	d := xml.NewDecoder(r)
	d.CharsetReader = func(cs string, in io.Reader) (io.Reader, error) {
		if strings.HasPrefix(strings.ToLower(cs), "iso-8859") {
			return &latin1Leser{r: in}, nil
		}
		return in, nil
	}
	return d
}

type rpcXMLWert struct {
	Text    string       `xml:",chardata"`
	String  *string      `xml:"string"`
	Int     *string      `xml:"int"`
	I4      *string      `xml:"i4"`
	Bool    *string      `xml:"boolean"`
	Double  *string      `xml:"double"`
	Array   *rpcXMLArray `xml:"array"`
	Struct  *rpcXMLStru  `xml:"struct"`
	DatumRo *string      `xml:"dateTime.iso8601"`
}
type rpcXMLArray struct {
	Werte []rpcXMLWert `xml:"data>value"`
}
type rpcXMLStru struct {
	Member []struct {
		Name string     `xml:"name"`
		Wert rpcXMLWert `xml:"value"`
	} `xml:"member"`
}

func (w rpcXMLWert) wert() any {
	switch {
	case w.String != nil:
		return *w.String
	case w.Int != nil, w.I4 != nil:
		p := w.Int
		if p == nil {
			p = w.I4
		}
		n, _ := strconv.Atoi(strings.TrimSpace(*p))
		return n
	case w.Bool != nil:
		t := strings.TrimSpace(*w.Bool)
		return t == "1" || t == "true"
	case w.Double != nil:
		f, _ := strconv.ParseFloat(strings.TrimSpace(*w.Double), 64)
		return f
	case w.Array != nil:
		a := make([]any, 0, len(w.Array.Werte))
		for _, e := range w.Array.Werte {
			a = append(a, e.wert())
		}
		return a
	case w.Struct != nil:
		m := map[string]any{}
		for _, e := range w.Struct.Member {
			m[e.Name] = e.Wert.wert()
		}
		return m
	case w.DatumRo != nil:
		return *w.DatumRo
	}
	return w.Text
}

var rpcHTTP = &http.Client{Timeout: 40 * time.Second, Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 1, DisableKeepAlives: true}}

func rpcAufruf(url, methode string, params ...any) (any, error) {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="ISO-8859-1"?><methodCall><methodName>` + methode + `</methodName><params>`)
	for _, p := range params {
		b.WriteString("<param>")
		rpcWert(&b, p)
		b.WriteString("</param>")
	}
	b.WriteString("</params></methodCall>")
	resp, err := rpcHTTP.Post(url, "text/xml", &b)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("Funkdienst antwortet mit HTTP %d", resp.StatusCode)
	}
	var a struct {
		XMLName xml.Name     `xml:"methodResponse"`
		Params  []rpcXMLWert `xml:"params>param>value"`
		Fehler  *rpcXMLWert  `xml:"fault>value"`
	}
	if err := rpcDecoder(resp.Body).Decode(&a); err != nil {
		return nil, fmt.Errorf("Antwort nicht lesbar: %w", err)
	}
	if a.Fehler != nil {
		m, _ := a.Fehler.wert().(map[string]any)
		c, _ := m["faultCode"].(int)
		return nil, rpcFehler{c, fmt.Sprint(m["faultString"])}
	}
	if len(a.Params) == 0 {
		return "", nil
	}
	return a.Params[0].wert(), nil
}

// rpcServer nimmt Aufrufe entgegen (Ereignisse der Funkdienste).
func rpcServer(f func(methode string, params []any) (any, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "nur POST", http.StatusMethodNotAllowed)
			return
		}
		var c struct {
			XMLName xml.Name     `xml:"methodCall"`
			Methode string       `xml:"methodName"`
			Params  []rpcXMLWert `xml:"params>param>value"`
		}
		var erg any
		err := rpcDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&c)
		if err == nil {
			p := make([]any, 0, len(c.Params))
			for _, e := range c.Params {
				p = append(p, e.wert())
			}
			erg, err = rpcVerteilen(f, strings.TrimSpace(c.Methode), p)
		}
		var b bytes.Buffer
		b.WriteString(`<?xml version="1.0" encoding="ISO-8859-1"?><methodResponse>`)
		if err != nil {
			b.WriteString("<fault>")
			rpcWert(&b, map[string]any{"faultCode": -1, "faultString": err.Error()})
			b.WriteString("</fault>")
		} else {
			b.WriteString("<params><param>")
			rpcWert(&b, erg)
			b.WriteString("</param></params>")
		}
		b.WriteString("</methodResponse>")
		w.Header().Set("Content-Type", "text/xml")
		w.Header().Set("Content-Length", strconv.Itoa(b.Len()))
		w.Write(b.Bytes())
	})
}

func rpcVerteilen(f func(string, []any) (any, error), methode string, p []any) (any, error) {
	if methode != "system.multicall" {
		return f(methode, p)
	}
	if len(p) == 0 {
		return nil, errors.New("multicall ohne Inhalt")
	}
	aufrufe, _ := p[0].([]any)
	erg := []any{}
	for _, a := range aufrufe {
		m, _ := a.(map[string]any)
		name, _ := m["methodName"].(string)
		q, _ := m["params"].([]any)
		v, err := f(name, q)
		if err != nil {
			erg = append(erg, map[string]any{"faultCode": -1, "faultString": err.Error()})
		} else {
			erg = append(erg, []any{v})
		}
	}
	return erg, nil
}
