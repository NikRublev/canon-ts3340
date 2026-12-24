package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Diag struct {
	Live   Live     `json:"live"`
	Facts  []string `json:"facts"`
	Report string   `json:"report"`
	Path   string   `json:"path"`
}

// diagnose только читает: состояние, настройки и возможности принтера.
func (a *app) diagnose() (Diag, error) {
	var d Diag
	d.Facts = []string{}
	var b strings.Builder
	fmt.Fprintf(&b, "Диагностика TS3340, %s\n", time.Now().Format("2006-01-02 15:04:05"))
	err := withIVEC(func(l ivecLink) error {
		for _, q := range [][2]string{{"GetStatus", "print"}, {"GetStatus", "device"}, {"GetStatus", "maintenance"},
			{"GetConfiguration", "device"}, {"GetConfiguration", "print"}, {"GetCapability", "device"}, {"GetCapability", "maintenance"}} {
			x, err := ask(l, q[0], ivecCmd(q[0], q[1], "", false))
			fmt.Fprintf(&b, "\n=== %s %s\n", q[0], q[1])
			if err != nil {
				fmt.Fprintln(&b, err)
				continue
			}
			b.WriteString(strings.ReplaceAll(x, "><", ">\n<") + "\n")
			if q[0]+q[1] == "GetStatusprint" {
				d.Live = parseLive(x)
				for _, k := range d.Live.Inks {
					d.Facts = append(d.Facts, "Опознан "+k.Model)
				}
			}
		}
		return nil
	})
	if err != nil {
		fmt.Fprintln(&b, "Канал команд:", err)
	}
	if c := a.cur(); c != nil {
		dump := func(t string, g ippGroup, e error) {
			fmt.Fprintf(&b, "\n=== %s %v\n", t, e)
			var k []string
			for n := range g.Attrs {
				k = append(k, n)
			}
			sort.Strings(k)
			for _, n := range k {
				fmt.Fprintf(&b, "%s = %v\n", n, g.Attrs[n])
			}
		}
		if c.IPP != "" {
			g, e := getPrinter(lanClient, c.IPP, "ipp"+strings.TrimPrefix(c.IPP, "http"))
			dump("IPP принтера", g, e)
		}
		if c.Queue != "" {
			g, e := cupsPrinter(c.Queue)
			dump("Очередь macOS", g, e)
			o, _ := run(8*time.Second, "lpstat", "-W", "completed", "-o", c.Queue)
			fmt.Fprintf(&b, "\n=== Последние задания\n%s", o)
		}
	}
	d.Report = b.String()
	d.Path = a.saveReport("report", d.Report)
	return d, err
}

func (a *app) saveReport(name, text string) string {
	dir := confDir
	if e, err := os.Executable(); err == nil && strings.Contains(e, ".app/") { // рядом с программой, чтобы легко найти
		dir = filepath.Join(filepath.Dir(e[:strings.Index(e, ".app/")]), "TS3340-diag")
	}
	os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, name+"-"+time.Now().Format("150405")+".txt")
	if os.WriteFile(p, []byte(text), 0o600) != nil {
		return ""
	}
	a.mu.Lock()
	a.saved[p] = true
	a.mu.Unlock()
	return p
}

// blackTest печатает страницу одним чёрным картриджем и записывает, что в это время сообщал принтер.
// Канал команд не открываем: он сам делает принтер «занятым».
func (a *app) blackTest(q string) (Diag, error) {
	d := Diag{Facts: []string{}}
	t0 := time.Now()
	var tr []string
	add := func(s string) { tr = append(tr, fmt.Sprintf("%5.1f с  %s", time.Since(t0).Seconds(), s)) }
	state := func() (string, bool) {
		c := a.cur()
		if c == nil || c.IPP == "" {
			return "нет связи по IPP", false
		}
		g, err := getPrinter(lanClient, c.IPP, "ipp"+strings.TrimPrefix(c.IPP, "http"))
		if err != nil {
			return err.Error(), false
		}
		n := g.num("printer-state", 0)
		return fmt.Sprintf("состояние %d %v", n, g.strs("printer-state-reasons")), n == 4
	}
	for range 20 { // ждём, пока принтер отпустит канал команд
		s, busy := state()
		if !busy {
			add("перед печатью: " + s)
			break
		}
		time.Sleep(time.Second)
	}
	p := filepath.Join(workDir, randHex(6)+".pdf")
	if err := os.WriteFile(p, blackPDF(), 0o600); err != nil {
		return d, err
	}
	defer os.Remove(p)
	if err := printFile(q, p, "Чёрный тест", PrintOpts{Copies: 1, Gray: true, Quality: "high", Media: "A4", Fit: true}); err != nil {
		return d, err
	}
	add("задание отправлено")
	last, busyFor, idle := "", 0, 0
	for time.Since(t0) < 4*time.Minute && idle < 8 {
		time.Sleep(time.Second)
		s, busy := state()
		jobs := len(cupsJobs(q))
		if s = fmt.Sprintf("%s, заданий: %d", s, jobs); s != last {
			add(s)
			last = s
		}
		if busy {
			busyFor++
		}
		if !busy && jobs == 0 {
			idle++
		} else {
			idle = 0
		}
	}
	jobOK := false
	gs, err := ippCall(cupsClient, "http://localhost/printers/"+q, 0x000A, []ippReqAttr{
		{0x45, "printer-uri", []string{"ipp://localhost/printers/" + q}}, {0x42, "requesting-user-name", []string{userName()}},
		{0x44, "which-jobs", []string{"completed"}},
		{0x44, "requested-attributes", []string{"job-id", "job-name", "job-state", "job-state-reasons", "job-printer-state-message", "job-media-sheets-completed", "job-impressions-completed"}}})
	if g := groupsOf(gs, 2); err == nil && len(g) > 0 {
		jobOK = g[0].num("job-state", 0) == 9
		for i, x := range g {
			if i < 6 {
				add(fmt.Sprintf("задание macOS: %v", x.Attrs))
			}
		}
	}
	time.Sleep(time.Second)
	d.Live, _, err = liveStatus()
	add(fmt.Sprintf("после печати: код %q, %v %v", d.Live.Code, d.Live.Inks, err))
	d.Report = strings.Join(tr, "\n")
	d.Path = a.saveReport("black", d.Report)
	if d.Live.Code != "" {
		return d, errors.New(d.Live.Text)
	}
	if !jobOK {
		return d, errors.New("macOS не подтвердила, что страница напечатана")
	}
	d.Facts = append(d.Facts, fmt.Sprintf("Принтер работал %d с, ошибок не сообщил", busyFor))
	return d, nil
}
