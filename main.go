package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed ui/index.html
var indexHTML string

var workDir, confDir, scanDir string

func randHex(n int) string { b := make([]byte, n); rand.Read(b); return hex.EncodeToString(b) }

type upload struct{ Path, Name string }

type app struct {
	mu       sync.Mutex
	token    string
	addr     string
	devices  []*Device
	sel      string
	manual   string
	searched bool
	disc     sync.Mutex
	uploads  map[string]upload
	pages    map[string]*Page
	scanMu   sync.Mutex
	cancel   context.CancelFunc
	lastSeen time.Time
	lastDisc time.Time
	saved    map[string]bool
}

type config struct {
	Selected string `json:"selected"`
	Manual   string `json:"manual"`
}

func (a *app) saveConf() {
	b, _ := json.Marshal(config{a.sel, a.manual})
	os.WriteFile(filepath.Join(confDir, "config.json"), b, 0o600)
}

func (a *app) refresh() {
	a.disc.Lock()
	defer a.disc.Unlock()
	a.mu.Lock()
	m := a.manual
	a.mu.Unlock()
	d := discover(m)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastDisc = time.Now()
	a.devices, a.searched = d, true
}

func (a *app) cur() *Device {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, d := range a.devices {
		if d.ID == a.sel {
			c := *d
			return &c
		}
	}
	if len(a.devices) > 0 {
		c := *a.devices[0]
		return &c
	}
	return nil
}

type marker struct {
	Name  string `json:"name"`
	Color string `json:"color"`
	Level int    `json:"level"`
	Low   int    `json:"low"`
}
type status struct {
	Searched bool      `json:"searched"`
	Devices  []*Device `json:"devices"`
	Device   *Device   `json:"device"`
	Online   bool      `json:"online"`
	USBKnown bool      `json:"usbKnown"`
	Source   string    `json:"source"` // printer | system
	State    int       `json:"state"`
	Reasons  []string  `json:"reasons"`
	Message  string    `json:"message"`
	Firmware string    `json:"firmware"`
	Markers  []marker  `json:"markers"`
	Jobs     []Job     `json:"jobs"`
	Time     string    `json:"time"`
}

func (a *app) status() status {
	a.mu.Lock()
	s := status{Searched: a.searched, Devices: a.devices, Reasons: []string{}, Markers: []marker{}, Jobs: []Job{}, Time: time.Now().Format("15:04")}
	a.mu.Unlock()
	if s.Devices == nil {
		s.Devices = []*Device{}
	}
	d := a.cur()
	s.Device = d
	s.USBKnown = usb != nil
	seen := false // принтер виден на шине USB прямо сейчас
	if d != nil && pickUSB(d) != "" {
		seen, d.Scan = true, "usb"
	}
	if d == nil {
		return s
	}
	var g ippGroup
	err := errors.New("нет сети")
	if d.IPP != "" {
		if g, err = getPrinter(lanClient, d.IPP, "ipp"+strings.TrimPrefix(d.IPP, "http")); err == nil {
			s.Online, s.Source = true, "printer"
		}
	}
	// macOS открывает принтеру по USB локальный порт не сразу и может его сменить, тогда ищем заново.
	if err != nil && d.USB {
		a.mu.Lock()
		stale := a.searched && time.Since(a.lastDisc) > 15*time.Second
		if stale {
			a.lastDisc = time.Now()
		}
		a.mu.Unlock()
		if stale {
			go a.refresh()
		}
	}
	if err != nil && d.Queue != "" {
		if g, err = cupsPrinter(d.Queue); err == nil {
			s.Source = "system"
			s.Online = d.USB && (usb == nil || seen)
		}
	}
	if err == nil {
		s.State = g.num("printer-state", 0)
		s.Message = g.str("printer-state-message")
		s.Firmware = g.str("printer-firmware-string-version")
		for _, r := range g.strs("printer-state-reasons") {
			if r != "none" {
				s.Reasons = append(s.Reasons, r)
			}
			if strings.HasPrefix(r, "offline") {
				s.Online = false
			}
		}
		n, c, l, lo := g.strs("marker-names"), g.strs("marker-colors"), g.nums("marker-levels"), g.nums("marker-low-levels")
		for i, v := range l {
			m := marker{Level: v, Low: 10}
			if i < len(n) {
				m.Name = n[i]
			}
			if i < len(c) {
				m.Color = c[i]
			}
			if i < len(lo) && lo[i] > 0 {
				m.Low = lo[i]
			}
			s.Markers = append(s.Markers, m)
		}
	}
	if d.Queue != "" {
		s.Jobs = cupsJobs(d.Queue)
	}
	return s
}

// ensureQueue добавляет найденный в сети принтер в систему, если его там ещё нет.
func (a *app) ensureQueue(d *Device) (string, error) {
	if d.Queue != "" {
		return d.Queue, nil
	}
	if d.IPP == "" {
		return "", errors.New("Сначала добавьте принтер в системных настройках")
	}
	name := regexp.MustCompile(`[^A-Za-z0-9_]+`).ReplaceAllString(d.Name, "_")
	name = strings.Trim(name, "_")
	if name == "" {
		name = "Canon_TS3340"
	}
	if _, err := run(40*time.Second, "lpadmin", "-p", name, "-E", "-v", "ipp"+strings.TrimPrefix(d.IPP, "http"), "-m", "everywhere"); err != nil {
		return "", errors.New("Не получилось добавить принтер в систему. Добавьте его вручную: Системные настройки, Принтеры и сканеры (" + err.Error() + ")")
	}
	a.mu.Lock()
	for _, x := range a.devices {
		if x.ID == d.ID {
			x.Queue = name
		}
	}
	a.mu.Unlock()
	return name, nil
}

func (a *app) scanBase(d *Device) (string, ScanCaps, error) {
	if d.Scan == "" {
		return "", ScanCaps{}, errors.New("no-escl")
	}
	c, err := scanCaps(d.Scan)
	if err == nil {
		return d.Scan, c, nil
	}
	if alt := "https://" + httpHost(d.Host, 443, 443) + "/eSCL"; alt != d.Scan {
		if c, e2 := scanCaps(alt); e2 == nil {
			return alt, c, nil
		}
	}
	return "", c, err
}

func scanUSB(ctx context.Context, name string, o ScanOpts) ([]byte, int, error) {
	f, dpi, err := usb.Scan(ctx, name, o, workDir)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			err = errors.New(err.Error() + "\n\n" + usb.Trace())
		}
		return nil, 0, err
	}
	defer os.Remove(f)
	b, err := os.ReadFile(f)
	if err == nil && (len(b) < 2 || b[0] != 0xFF || b[1] != 0xD8) { // драйвер отдал не JPEG
		out := filepath.Join(workDir, randHex(6)+".jpg")
		if _, err = run(60*time.Second, "sips", "-s", "format", "jpeg", f, "--out", out); err == nil {
			b, err = os.ReadFile(out)
			os.Remove(out)
		}
	}
	return b, dpi, err
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		w.WriteHeader(422)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(v)
}

func body(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

func saveUnique(dir, base, ext string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	for i := 1; i < 1000; i++ {
		n := base
		if i > 1 {
			n += " " + strconv.Itoa(i)
		}
		p := filepath.Join(dir, n+ext)
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = f.Write(data)
		if e := f.Close(); err == nil {
			err = e
		}
		return p, err
	}
	return "", errors.New("Слишком много файлов с таким именем")
}

func (a *app) pick(ids []string) ([]*Page, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*Page
	for _, id := range ids {
		if p := a.pages[id]; p != nil {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("Сначала отсканируйте страницу")
	}
	return out, nil
}

func (a *app) routes() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) { reply(w, a.status(), nil) })
	m.HandleFunc("POST /api/refresh", func(w http.ResponseWriter, r *http.Request) { a.refresh(); reply(w, a.status(), nil) })
	m.HandleFunc("POST /api/select", func(w http.ResponseWriter, r *http.Request) {
		var v struct{ ID string }
		if err := body(r, &v); err != nil {
			reply(w, nil, err)
			return
		}
		a.mu.Lock()
		a.sel = v.ID
		a.saveConf()
		a.mu.Unlock()
		reply(w, a.status(), nil)
	})
	m.HandleFunc("POST /api/manual", func(w http.ResponseWriter, r *http.Request) {
		var v struct{ Host string }
		if err := body(r, &v); err != nil {
			reply(w, nil, err)
			return
		}
		h := strings.TrimSpace(v.Host)
		if h != "" && !regexp.MustCompile(`^[A-Za-z0-9.\-]+$`).MatchString(h) {
			reply(w, nil, errors.New("Нужен адрес вида 192.168.1.40"))
			return
		}
		a.mu.Lock()
		a.manual, a.sel = h, strings.ToLower(h)
		a.saveConf()
		a.mu.Unlock()
		a.refresh()
		reply(w, a.status(), nil)
	})
	m.HandleFunc("POST /api/choose", func(w http.ResponseWriter, r *http.Request) {
		s, err := run(10*time.Minute, "osascript", "-e", "activate", "-e",
			`set fs to choose file with prompt "Что напечатать?" of type {"public.image", "com.adobe.pdf", "public.plain-text"} with multiple selections allowed`,
			"-e", `set out to ""`, "-e", `repeat with f in fs`, "-e", `set out to out & POSIX path of f & linefeed`, "-e", `end repeat`, "-e", `return out`)
		out := []map[string]string{}
		if err != nil {
			if strings.Contains(err.Error(), "-128") { // нажали «Отменить»
				err = nil
			}
			reply(w, out, err)
			return
		}
		for _, p := range strings.Split(strings.TrimSpace(s), "\n") {
			if p == "" {
				continue
			}
			id := randHex(8)
			a.mu.Lock()
			a.uploads[id] = upload{p, filepath.Base(p)}
			a.mu.Unlock()
			out = append(out, map[string]string{"id": id, "name": filepath.Base(p)})
		}
		reply(w, out, nil)
	})
	m.HandleFunc("POST /api/upload", func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Query().Get("name"))
		ext := strings.ToLower(filepath.Ext(name))
		if !printable[ext] {
			reply(w, nil, fmt.Errorf("«%s» напрямую не печатается. Сохраните файл как PDF и добавьте снова", name))
			return
		}
		id := randHex(8)
		p := filepath.Join(workDir, id+ext)
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = io.Copy(f, io.LimitReader(r.Body, 1<<30))
			f.Close()
		}
		if err != nil {
			reply(w, nil, err)
			return
		}
		a.mu.Lock()
		a.uploads[id] = upload{p, name}
		a.mu.Unlock()
		reply(w, map[string]string{"id": id, "name": name}, nil)
	})
	m.HandleFunc("POST /api/print", func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			Files []string
			Pages []string
			Test  bool
			Opts  PrintOpts
		}
		if err := body(r, &v); err != nil {
			reply(w, nil, err)
			return
		}
		d := a.cur()
		if d == nil {
			reply(w, nil, errors.New("Принтер не найден"))
			return
		}
		q, err := a.ensureQueue(d)
		if err != nil {
			reply(w, nil, err)
			return
		}
		tmp := func(b []byte) (string, error) {
			p := filepath.Join(workDir, randHex(6)+".pdf")
			return p, os.WriteFile(p, b, 0o600)
		}
		switch {
		case v.Test:
			p, e := tmp(testPDF())
			if err = e; err == nil {
				err = printFile(q, p, "Тестовая страница", v.Opts)
				os.Remove(p)
			}
		case len(v.Pages) > 0:
			var pg []*Page
			if pg, err = a.pick(v.Pages); err == nil {
				p, e := tmp(pagesPDF(pg))
				if err = e; err == nil {
					err = printFile(q, p, "Копия", v.Opts)
					os.Remove(p)
				}
			}
		default:
			if len(v.Files) == 0 {
				err = errors.New("Сначала добавьте файл")
			}
			done := []string{}
			for _, id := range v.Files {
				a.mu.Lock()
				u, ok := a.uploads[id]
				a.mu.Unlock()
				if !ok {
					continue
				}
				if e := printFile(q, u.Path, u.Name, v.Opts); e != nil {
					err = fmt.Errorf("%s: %w", u.Name, e)
					break
				}
				done = append(done, id)
			}
			if err != nil && len(done) > 0 {
				w.Header().Set("X-Done", strings.Join(done, ","))
			}
		}
		reply(w, map[string]bool{"ok": true}, err)
	})
	m.HandleFunc("POST /api/cancel", func(w http.ResponseWriter, r *http.Request) {
		var v struct{ ID int }
		if err := body(r, &v); err != nil {
			reply(w, nil, err)
			return
		}
		d := a.cur()
		if d == nil || d.Queue == "" {
			reply(w, nil, errors.New("Очередь не найдена"))
			return
		}
		_, err := run(10*time.Second, "cancel", d.Queue+"-"+strconv.Itoa(v.ID))
		reply(w, map[string]bool{"ok": true}, err)
	})
	m.HandleFunc("GET /api/caps", func(w http.ResponseWriter, r *http.Request) {
		d := a.cur()
		if d == nil {
			reply(w, nil, errors.New("Принтер не найден"))
			return
		}
		if pickUSB(d) != "" {
			reply(w, ScanCaps{Resolutions: []int{150, 300, 600}, Gray: true}, nil)
			return
		}
		_, c, err := a.scanBase(d)
		reply(w, c, err)
	})
	m.HandleFunc("POST /api/scan", func(w http.ResponseWriter, r *http.Request) {
		var o ScanOpts
		if err := body(r, &o); err != nil {
			reply(w, nil, err)
			return
		}
		if o.DPI < 50 || o.DPI > 1200 {
			o.DPI = 300
		}
		d := a.cur()
		if d == nil {
			reply(w, nil, errors.New("Принтер не найден"))
			return
		}
		if !a.scanMu.TryLock() {
			reply(w, nil, errors.New("Сканирование уже идёт"))
			return
		}
		defer a.scanMu.Unlock()
		base, usbName := "", pickUSB(d)
		if usbName == "" {
			b, _, err := a.scanBase(d)
			if err != nil {
				reply(w, nil, fmt.Errorf("Сканер не отвечает. Проверьте, что принтер включён и в той же сети Wi-Fi (%w)", err))
				return
			}
			base = b
		}
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Minute)
		defer cancel()
		a.mu.Lock()
		a.cancel = cancel
		a.mu.Unlock()
		var b []byte
		var err error
		if usbName != "" {
			b, o.DPI, err = scanUSB(ctx, usbName, o)
		} else {
			b, err = scanPage(ctx, base, o)
		}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				err = errors.New("Сканирование отменено")
			}
			reply(w, nil, err)
			return
		}
		p, err := newPage(b, o.DPI)
		if err != nil {
			reply(w, nil, err)
			return
		}
		a.mu.Lock()
		a.pages[p.ID] = p
		a.mu.Unlock()
		reply(w, map[string]any{"id": p.ID, "w": p.W, "h": p.H, "size": len(b)}, nil)
	})
	m.HandleFunc("POST /api/scan/cancel", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		if a.cancel != nil {
			a.cancel()
		}
		a.mu.Unlock()
		reply(w, map[string]bool{"ok": true}, nil)
	})
	m.HandleFunc("GET /api/page/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		p := a.pages[r.PathValue("id")]
		a.mu.Unlock()
		if p == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(p.JPEG)
	})
	m.HandleFunc("DELETE /api/page/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		delete(a.pages, r.PathValue("id"))
		a.mu.Unlock()
		reply(w, map[string]bool{"ok": true}, nil)
	})
	m.HandleFunc("POST /api/save", func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			Pages  []string
			Format string
		}
		if err := body(r, &v); err != nil {
			reply(w, nil, err)
			return
		}
		pg, err := a.pick(v.Pages)
		if err != nil {
			reply(w, nil, err)
			return
		}
		base := "Скан " + time.Now().Format("2006-01-02 15.04")
		var paths []string
		if v.Format == "jpg" {
			for _, p := range pg {
				var f string
				if f, err = saveUnique(scanDir, base, ".jpg", p.JPEG); err != nil {
					break
				}
				paths = append(paths, f)
			}
		} else {
			var f string
			f, err = saveUnique(scanDir, base, ".pdf", pagesPDF(pg))
			paths = append(paths, f)
		}
		if err != nil {
			reply(w, nil, fmt.Errorf("Не получилось сохранить: %w", err))
			return
		}
		a.mu.Lock()
		for _, p := range paths {
			a.saved[p] = true
		}
		a.mu.Unlock()
		reply(w, map[string]any{"paths": paths, "name": filepath.Base(paths[0]), "count": len(paths)}, nil)
	})
	m.HandleFunc("POST /api/open", func(w http.ResponseWriter, r *http.Request) {
		var v struct{ What, Path string }
		if err := body(r, &v); err != nil {
			reply(w, nil, err)
			return
		}
		var err error
		switch v.What {
		case "reveal":
			a.mu.Lock()
			ok := a.saved[v.Path]
			a.mu.Unlock()
			if ok {
				_, err = run(10*time.Second, "open", "-R", v.Path)
			}
		case "admin":
			d := a.cur()
			if d == nil {
				err = errors.New("Принтер не найден")
			} else if u, e := url.Parse(d.Admin); e == nil && (u.Scheme == "http" || u.Scheme == "https") {
				_, err = run(10*time.Second, "open", u.String())
			}
		case "settings":
			_, err = run(10*time.Second, "open", "x-apple.systempreferences:com.apple.Print-Scan-Settings.extension")
		case "imagecapture":
			_, err = run(10*time.Second, "open", "-b", "com.apple.Image_Capture")
		}
		reply(w, map[string]bool{"ok": true}, err)
	})

	m.HandleFunc("POST /api/diag", func(w http.ResponseWriter, r *http.Request) {
		d, err := a.diagnose()
		reply(w, d, err)
	})
	m.HandleFunc("POST /api/black", func(w http.ResponseWriter, r *http.Request) {
		d := a.cur()
		if d == nil {
			reply(w, nil, errors.New("Принтер не найден"))
			return
		}
		q, err := a.ensureQueue(d)
		if err != nil {
			reply(w, nil, err)
			return
		}
		out, err := a.blackTest(q)
		if err != nil && out.Report != "" {
			err = errors.New(err.Error() + "\n\n" + out.Report)
		}
		reply(w, out, err)
	})
	m.HandleFunc("GET /api/live", func(w http.ResponseWriter, r *http.Request) {
		l, _, err := liveStatus()
		reply(w, l, err)
	})
	m.HandleFunc("POST /api/maint", func(w http.ResponseWriter, r *http.Request) {
		var v struct{ Op, Kind, Group string }
		if err := body(r, &v); err != nil {
			reply(w, nil, err)
			return
		}
		var l Live
		var err error
		switch v.Op {
		case "clean":
			var p string
			if p, err = cleanParams(v.Kind, v.Group); err == nil {
				l, err = maintain("Cleaning", p)
			}
		case "nozzle":
			l, err = maintain("TestPrint", "<ivec:type>nozzle_check</ivec:type>")
		default:
			err = errors.New("Неизвестная операция")
		}
		if l.Trace != "" {
			a.saveReport("maint", v.Op+" "+v.Kind+" "+v.Group+"\n"+l.Trace)
		}
		reply(w, l, err)
	})
	// Сброс: убираем застрявшие задания и паузу очереди в macOS, затем смотрим, что осталось на самом принтере.
	m.HandleFunc("POST /api/reset", func(w http.ResponseWriter, r *http.Request) {
		d := a.cur()
		if d == nil {
			reply(w, nil, errors.New("Принтер не найден"))
			return
		}
		out := map[string]any{"cleared": 0, "resumed": false}
		if d.Queue != "" {
			n := 0
			for _, j := range cupsJobs(d.Queue) {
				if _, err := run(10*time.Second, "cancel", d.Queue+"-"+strconv.Itoa(j.ID)); err == nil {
					n++
				}
			}
			out["cleared"] = n
			if g, err := cupsPrinter(d.Queue); err == nil && g.num("printer-state", 3) == 5 {
				if _, err := run(10*time.Second, "cupsenable", d.Queue); err != nil {
					reply(w, nil, errors.New("Очередь печати в macOS на паузе. Нажмите «Возобновить» в окне очереди принтера"))
					return
				}
				out["resumed"] = true
			}
		}
		l, _, err := liveStatus()
		out["live"] = l
		reply(w, out, err)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Чужая страница в браузере не должна управлять принтером: сверяем Host и секрет.
		if r.Host != a.addr {
			http.Error(w, "forbidden", 403)
			return
		}
		if r.URL.Path == "/" {
			if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("k")), []byte(a.token)) != 1 {
				http.Error(w, "forbidden", 403)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self'")
			io.WriteString(w, strings.Replace(indexHTML, "__TOKEN__", a.token, 1))
			return
		}
		k := r.Header.Get("X-Key")
		if k == "" && r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/page/") {
			k = r.URL.Query().Get("k")
		}
		if subtle.ConstantTimeCompare([]byte(k), []byte(a.token)) != 1 {
			http.Error(w, "forbidden", 403)
			return
		}
		a.mu.Lock()
		a.lastSeen = time.Now()
		a.mu.Unlock()
		m.ServeHTTP(w, r)
	})
}

func init() { runtime.LockOSThread() } // AppKit живёт только в главном потоке

func main() {
	home, _ := os.UserHomeDir()
	confDir = filepath.Join(home, "Library", "Application Support", "TS3340")
	if d := os.Getenv("TS_CONF"); d != "" {
		confDir = d
	}
	scanDir = filepath.Join(home, "Pictures", "Сканы")
	if d := os.Getenv("TS_SCANS"); d != "" {
		scanDir = d
	}
	os.MkdirAll(confDir, 0o700)
	var err error
	if workDir, err = os.MkdirTemp("", "ts3340-"); err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(workDir)
	mime.AddExtensionType(".jpg", "image/jpeg")

	a := &app{token: randHex(24), uploads: map[string]upload{}, pages: map[string]*Page{}, saved: map[string]bool{}, lastSeen: time.Now()}
	if b, err := os.ReadFile(filepath.Join(confDir, "config.json")); err == nil {
		var c config
		json.Unmarshal(b, &c)
		a.sel, a.manual = c.Selected, c.Manual
	}
	port := os.Getenv("TS_PORT")
	if port == "" {
		port = "0"
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		log.Fatal(err)
	}
	a.addr = ln.Addr().String()
	srv := &http.Server{Handler: a.routes(), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	go a.refresh()
	u := "http://" + a.addr + "/?k=" + a.token

	// Если прошлый запуск окна не дожил до конца, открываемся в браузере.
	mark := filepath.Join(confDir, "window.starting")
	useBrowser := len(os.Args) > 1 && os.Args[1] == "--browser" || fileExists(mark)
	if !useBrowser {
		os.WriteFile(mark, nil, 0o600)
		ok := runWindow(u, "TS3340", func() { os.Remove(mark) }, func() { os.RemoveAll(workDir) })
		os.Remove(mark)
		if ok {
			return
		}
	}
	os.Remove(mark)
	if os.Getenv("TS_NOOPEN") != "" {
		fmt.Println(u)
	} else {
		run(10*time.Second, "open", u)
	}
	for {
		time.Sleep(5 * time.Second)
		a.mu.Lock()
		idle := time.Since(a.lastSeen)
		a.mu.Unlock()
		if idle > 5*time.Minute && os.Getenv("TS_NOOPEN") == "" {
			return
		}
	}
}
