package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Сертификат у принтера самоподписанный, проверить его нечем. Используется только для принтера в локальной сети.
func printerTLS() *tls.Config { return &tls.Config{InsecureSkipVerify: true} }

type Device struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Host  string `json:"host"`
	IPP   string `json:"ipp"`  // http://host:631/ipp/print
	Scan  string `json:"scan"` // http://host/eSCL
	Admin string `json:"admin"`
	Queue string `json:"queue"`
	URI   string `json:"uri"`
	USB   bool   `json:"usb"`
	svcs  []string
}

type svc struct {
	name, host string
	port       int
	txt        map[string]string
}

var decEsc = regexp.MustCompile(`\\([0-9]{3})|\\(.)`)

func unescape(s string) string {
	var b strings.Builder
	last := 0
	for _, m := range decEsc.FindAllStringSubmatchIndex(s, -1) {
		b.WriteString(s[last:m[0]])
		if m[2] >= 0 {
			n, _ := strconv.Atoi(s[m[2]:m[3]])
			b.WriteByte(byte(n))
		} else {
			b.WriteString(s[m[4]:m[5]])
		}
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

var txtItem = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`)

// parseZone разбирает вывод `dns-sd -Z`.
func parseZone(lines []string, typ string) map[string]*svc {
	out := map[string]*svc{}
	get := func(n string) *svc {
		if out[n] == nil {
			out[n] = &svc{name: unescape(n), txt: map[string]string{}}
		}
		return out[n]
	}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 3 || strings.HasPrefix(l, ";") {
			continue
		}
		i := strings.Index(f[0], "."+typ)
		if i < 0 {
			continue
		}
		n := f[0][:i]
		switch f[1] {
		case "SRV":
			if len(f) >= 6 {
				s := get(n)
				s.port, _ = strconv.Atoi(f[4])
				s.host = strings.TrimSuffix(unescape(f[5]), ".")
			}
		case "TXT":
			s := get(n)
			for _, m := range txtItem.FindAllStringSubmatch(l, -1) {
				k, v, _ := strings.Cut(unescape(m[1]), "=")
				s.txt[strings.ToLower(k)] = v
			}
		}
	}
	return out
}

func browse(typ string, d time.Duration) map[string]*svc {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	c := exec.CommandContext(ctx, tool("dns-sd"), "-Z", typ, "local")
	c.WaitDelay = time.Second
	p, err := c.StdoutPipe()
	if err != nil {
		return nil
	}
	if c.Start() != nil {
		return nil
	}
	var lines []string
	sc := bufio.NewScanner(p)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	c.Wait()
	return parseZone(lines, typ)
}

func httpHost(host string, port, def int) string {
	if strings.Contains(host, ":") {
		host = "[" + strings.Trim(host, "[]") + "]"
	}
	if port == def || port == 0 {
		return host
	}
	return host + ":" + strconv.Itoa(port)
}

func discover(manual string) []*Device {
	var wg sync.WaitGroup
	res := make([]map[string]*svc, 3)
	for i, t := range []string{"_ipp._tcp", "_uscan._tcp", "_uscans._tcp"} {
		wg.Add(1)
		go func() { defer wg.Done(); res[i] = browse(t, 3*time.Second) }()
	}
	var queues []Queue
	wg.Add(1)
	go func() { defer wg.Done(); queues, _ = cupsQueues() }()
	wg.Wait()

	by := map[string]*Device{}
	var order []*Device
	add := func(name, host string) *Device {
		k := strings.ToLower(host)
		if by[k] == nil {
			by[k] = &Device{ID: k, Name: name, Host: host}
			order = append(order, by[k])
		}
		return by[k]
	}
	label := func(s *svc) string {
		if t := s.txt["ty"]; t != "" {
			return t
		}
		return s.name
	}
	for _, s := range res[0] {
		if s.host == "" {
			continue
		}
		d := add(label(s), s.host)
		d.svcs = append(d.svcs, s.name)
		rp := s.txt["rp"]
		if rp == "" {
			rp = "ipp/print"
		}
		d.IPP = "http://" + httpHost(s.host, s.port, 80) + "/" + strings.TrimPrefix(rp, "/")
		if strings.HasPrefix(s.txt["adminurl"], "http") {
			d.Admin = s.txt["adminurl"]
		}
	}
	for i, m := range res[1:] {
		for _, s := range m {
			if s.host == "" {
				continue
			}
			d := add(label(s), s.host)
			d.svcs = append(d.svcs, s.name)
			if d.Scan != "" {
				continue
			}
			rs := strings.Trim(s.txt["rs"], "/")
			if rs == "" {
				rs = "eSCL"
			}
			if i == 0 {
				d.Scan = "http://" + httpHost(s.host, s.port, 80) + "/" + rs
			} else {
				d.Scan = "https://" + httpHost(s.host, s.port, 443) + "/" + rs
			}
		}
	}
	if manual != "" && by[strings.ToLower(manual)] == nil {
		d := add("Принтер "+manual, manual)
		d.IPP = "http://" + httpHost(manual, 631, 80) + "/ipp/print"
		d.Scan = "http://" + httpHost(manual, 80, 80) + "/eSCL"
	}
	for _, d := range order {
		if d.Admin == "" {
			d.Admin = "http://" + httpHost(d.Host, 80, 80) + "/"
		}
	}
	// Связываем системные очереди с устройствами в сети.
	for _, q := range queues {
		u, err := url.PathUnescape(q.URI)
		if err != nil {
			u = q.URI
		}
		var hit *Device
		for _, d := range order {
			if strings.Contains(strings.ToLower(u), strings.ToLower(d.Host)) {
				hit = d
			}
			for _, n := range d.svcs { // dnssd://Имя._ipp._tcp.local./
				if strings.Contains(u, "://"+n+"._") {
					hit = d
				}
			}
		}
		usb := strings.HasPrefix(q.URI, "usb:") || strings.HasPrefix(q.URI, "ippusb:")
		if hit != nil && usb && hit.Host == "localhost" { // тот же принтер, macOS пробросила его по USB
			hit.USB, hit.Queue, hit.URI, hit.ID = true, q.Name, q.URI, "q:"+q.Name
			continue
		}
		if hit != nil && !usb {
			if hit.Queue == "" {
				hit.Queue = q.Name
			}
			continue
		}
		n := q.Info
		if n == "" {
			n = q.Name
		}
		order = append(order, &Device{ID: "q:" + q.Name, Name: n, Queue: q.Name, URI: q.URI, USB: usb})
	}
	// Canon TS33xx впереди остальных, а найденный прямо сейчас — впереди старых очередей.
	score := func(d *Device) int {
		s, l := 0, strings.ToLower(d.Name+d.Queue)
		if strings.Contains(l, "ts33") {
			s += 8
		} else if strings.Contains(l, "canon") {
			s += 4
		}
		if d.IPP != "" || d.USB {
			s += 2
		}
		if d.Queue != "" {
			s++
		}
		return s
	}
	for i := 1; i < len(order); i++ {
		for j := i; j > 0 && score(order[j]) > score(order[j-1]); j-- {
			order[j], order[j-1] = order[j-1], order[j]
		}
	}
	return order
}
