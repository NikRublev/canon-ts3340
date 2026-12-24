package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func userName() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return "user"
}

// Системные команды берём только из системных каталогов. TS_BIN — для тестов.
func tool(name string) string {
	if d := os.Getenv("TS_BIN"); d != "" {
		if p := filepath.Join(d, name); fileExists(p) {
			return p
		}
	}
	for _, d := range []string{"/usr/bin", "/usr/sbin", "/bin"} {
		if p := filepath.Join(d, name); fileExists(p) {
			return p
		}
	}
	return name
}
func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func run(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, tool(name), args...)
	c.Env = append(os.Environ(), "LC_ALL=en_US.UTF-8", "SOFTWARE=")
	var o, e bytes.Buffer
	c.Stdout, c.Stderr = &o, &e
	err := c.Run()
	if err != nil {
		if s := strings.TrimSpace(e.String()); s != "" {
			err = errors.New(s)
		}
	}
	return o.String(), err
}

var cupsClient = &http.Client{Transport: &http.Transport{
	Proxy: nil,
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: 3 * time.Second}
		for _, s := range []string{"/private/var/run/cupsd", "/run/cups/cups.sock"} {
			if c, err := d.DialContext(ctx, "unix", s); err == nil {
				return c, nil
			}
		}
		return d.DialContext(ctx, "tcp", "localhost:631")
	}}}

type Queue struct {
	Name, Info, Model, URI string
}

func cupsQueues() ([]Queue, error) {
	gs, err := ippCall(cupsClient, "http://localhost/", 0x4002, []ippReqAttr{
		{0x42, "requesting-user-name", []string{userName()}},
		{0x44, "requested-attributes", []string{"printer-name", "printer-info", "printer-make-and-model", "device-uri"}}})
	if err != nil {
		if strings.Contains(err.Error(), "0x0406") { // очередей нет
			return nil, nil
		}
		return nil, err
	}
	var out []Queue
	for _, g := range groupsOf(gs, 4) {
		out = append(out, Queue{g.str("printer-name"), g.str("printer-info"), g.str("printer-make-and-model"), g.str("device-uri")})
	}
	return out, nil
}

func cupsPrinter(q string) (ippGroup, error) {
	return getPrinter(cupsClient, "http://localhost/printers/"+q, "ipp://localhost/printers/"+q)
}

type Job struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}

func cupsJobs(q string) []Job {
	out := []Job{}
	gs, err := ippCall(cupsClient, "http://localhost/printers/"+q, 0x000A, []ippReqAttr{
		{0x45, "printer-uri", []string{"ipp://localhost/printers/" + q}},
		{0x42, "requesting-user-name", []string{userName()}},
		{0x44, "which-jobs", []string{"not-completed"}},
		{0x44, "requested-attributes", []string{"job-id", "job-name", "job-state"}}})
	if err != nil {
		return out
	}
	names := map[int]string{3: "в очереди", 4: "на паузе", 5: "печатается", 6: "остановлено"}
	for _, g := range groupsOf(gs, 2) {
		out = append(out, Job{g.num("job-id", 0), g.str("job-name"), names[g.num("job-state", 3)]})
	}
	return out
}

type PrintOpts struct {
	Copies  int    `json:"copies"`
	Gray    bool   `json:"gray"`
	Quality string `json:"quality"` // draft normal high
	Media   string `json:"media"`   // A4 Letter A5 10x15
	Pages   string `json:"pages"`
	Fit     bool   `json:"fit"`
}

var pagesRe = regexp.MustCompile(`^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$`)
var medias = map[string]string{"A4": "A4", "A5": "A5", "Letter": "Letter", "10x15": "4x6"}

// lpArgs переводит настройки в параметры lp. choices — что умеет драйвер очереди.
func lpArgs(q string, o PrintOpts, choices map[string][]string) ([]string, error) {
	if o.Copies < 1 {
		o.Copies = 1
	}
	if o.Copies > 99 {
		return nil, errors.New("Не больше 99 копий за раз")
	}
	a := []string{"-d", q, "-n", strconv.Itoa(o.Copies)}
	pick := func(key string, wanted ...string) bool {
		for _, w := range wanted {
			for _, c := range choices[key] {
				if strings.EqualFold(c, w) {
					a = append(a, "-o", key+"="+c)
					return true
				}
			}
		}
		return false
	}
	if o.Gray {
		a = append(a, "-o", "print-color-mode=monochrome")
		pick("ColorModel", "Gray", "Grayscale", "KGray")
	} else {
		a = append(a, "-o", "print-color-mode=color")
		pick("ColorModel", "RGB", "Color")
	}
	switch o.Quality {
	case "draft":
		a = append(a, "-o", "print-quality=3")
		pick("cupsPrintQuality", "Draft")
	case "high":
		a = append(a, "-o", "print-quality=5")
		pick("cupsPrintQuality", "High")
	default:
		a = append(a, "-o", "print-quality=4")
		pick("cupsPrintQuality", "Normal")
	}
	m, ok := medias[o.Media]
	if !ok {
		m = "A4"
	}
	a = append(a, "-o", "media="+m)
	if o.Media != "10x15" { // обычная бумага: чёрный текст идёт из чёрного картриджа, а не смешивается из цветных
		pick("MediaType", "stationery")
	}
	if o.Fit {
		a = append(a, "-o", "fit-to-page")
	}
	if p := strings.ReplaceAll(o.Pages, " ", ""); p != "" {
		if !pagesRe.MatchString(p) {
			return nil, errors.New("Страницы укажите так: 1-3,5")
		}
		a = append(a, "-P", p)
	}
	return a, nil
}

func queueChoices(q string) map[string][]string {
	out := map[string][]string{}
	s, err := run(8*time.Second, "lpoptions", "-p", q, "-l")
	if err != nil {
		return out
	}
	for _, l := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		k, _, _ = strings.Cut(k, "/")
		for _, c := range strings.Fields(v) {
			out[k] = append(out[k], strings.TrimPrefix(c, "*"))
		}
	}
	return out
}

var printable = map[string]bool{".pdf": true, ".jpg": true, ".jpeg": true, ".png": true, ".txt": true,
	".heic": true, ".heif": true, ".tif": true, ".tiff": true, ".webp": true, ".gif": true, ".bmp": true}

func printFile(q, path, title string, o PrintOpts) error {
	ext := strings.ToLower(filepath.Ext(path))
	if !printable[ext] {
		return errors.New("Такой файл напрямую не печатается. Сохраните его как PDF и добавьте снова")
	}
	switch ext {
	case ".heic", ".heif", ".tif", ".tiff", ".webp", ".gif", ".bmp":
		tmp := filepath.Join(workDir, "conv-"+randHex(6)+".jpg")
		if _, err := run(60*time.Second, "sips", "-s", "format", "jpeg", "-s", "formatOptions", "95", path, "--out", tmp); err != nil {
			return errors.New("Не получилось подготовить картинку к печати: " + err.Error())
		}
		defer os.Remove(tmp) // lp копирует файл в очередь до выхода
		path = tmp
	}
	if ext != ".pdf" && ext != ".txt" {
		o.Fit = true
		o.Pages = ""
	}
	args, err := lpArgs(q, o, queueChoices(q))
	if err != nil {
		return err
	}
	args = append(args, "-t", title, "--", path)
	_, err = run(60*time.Second, "lp", args...)
	return err
}
