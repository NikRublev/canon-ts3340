package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type ScanCaps struct {
	Version     string `json:"-"`
	Resolutions []int  `json:"resolutions"`
	Gray        bool   `json:"gray"`
	MaxW        int    `json:"maxW"` // в 1/300 дюйма
	MaxH        int    `json:"maxH"`
}

func lanGet(u string, timeout time.Duration) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return 0, nil, err
	}
	r, err := lanClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(io.LimitReader(r.Body, 300<<20))
	return r.StatusCode, b, err
}

func scanCaps(base string) (ScanCaps, error) {
	st, b, err := lanGet(base+"/ScannerCapabilities", 8*time.Second)
	if err != nil {
		return ScanCaps{}, err
	}
	if st != 200 {
		return ScanCaps{}, fmt.Errorf("сканер ответил HTTP %d", st)
	}
	return parseCaps(b)
}

func parseCaps(b []byte) (ScanCaps, error) {
	var x struct {
		Version string `xml:"Version"`
		Platen  struct {
			In struct {
				MaxW  int `xml:"MaxWidth"`
				MaxH  int `xml:"MaxHeight"`
				Profs []struct {
					Modes []string `xml:"ColorModes>ColorMode"`
					Res   []struct {
						X int `xml:"XResolution"`
						Y int `xml:"YResolution"`
					} `xml:"SupportedResolutions>DiscreteResolutions>DiscreteResolution"`
				} `xml:"SettingProfiles>SettingProfile"`
			} `xml:"PlatenInputCaps"`
		} `xml:"Platen"`
	}
	if err := xml.Unmarshal(b, &x); err != nil {
		return ScanCaps{}, err
	}
	c := ScanCaps{Version: x.Version, MaxW: x.Platen.In.MaxW, MaxH: x.Platen.In.MaxH, Resolutions: []int{}}
	seen := map[int]bool{}
	for _, p := range x.Platen.In.Profs {
		for _, m := range p.Modes {
			if m == "Grayscale8" {
				c.Gray = true
			}
		}
		for _, r := range p.Res {
			if r.X == r.Y && !seen[r.X] {
				seen[r.X] = true
				c.Resolutions = append(c.Resolutions, r.X)
			}
		}
	}
	return c, nil
}

func scannerState(base string) (state, job string) {
	st, b, err := lanGet(base+"/ScannerStatus", 5*time.Second)
	if err != nil || st != 200 {
		return "", ""
	}
	var x struct {
		State string `xml:"State"`
	}
	xml.Unmarshal(b, &x)
	return x.State, ""
}

type ScanOpts struct {
	DPI  int    `json:"dpi"`
	Gray bool   `json:"gray"`
	Area string `json:"area"`
}

var areas = map[string][2]int{"A4": {2480, 3508}, "A5": {1748, 2480}, "10x15": {1200, 1800}}

func scanPage(ctx context.Context, base string, o ScanOpts) ([]byte, error) {
	caps, err := scanCaps(base)
	if err != nil {
		return nil, fmt.Errorf("Сканер не отвечает. Проверьте, что принтер включён (%w)", err)
	}
	a, ok := areas[o.Area]
	if !ok {
		a = [2]int{caps.MaxW, caps.MaxH}
	}
	if caps.MaxW > 0 && (a[0] > caps.MaxW || a[0] == 0) {
		a[0] = caps.MaxW
	}
	if caps.MaxH > 0 && (a[1] > caps.MaxH || a[1] == 0) {
		a[1] = caps.MaxH
	}
	if a[0] == 0 || a[1] == 0 {
		a = areas["A4"]
	}
	ver := caps.Version
	if ver == "" {
		ver = "2.0"
	}
	mode := "RGB24"
	if o.Gray && caps.Gray {
		mode = "Grayscale8"
	}
	ext := ""
	if ver >= "2.1" {
		ext = "<scan:DocumentFormatExt>image/jpeg</scan:DocumentFormatExt>"
	}
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<scan:ScanSettings xmlns:pwg="http://www.pwg.org/schemas/2010/12/sm" xmlns:scan="http://schemas.hp.com/imaging/escl/2011/05/03"><pwg:Version>%s</pwg:Version><pwg:ScanRegions><pwg:ScanRegion><pwg:ContentRegionUnits>escl:ThreeHundredthsOfInches</pwg:ContentRegionUnits><pwg:XOffset>0</pwg:XOffset><pwg:YOffset>0</pwg:YOffset><pwg:Width>%d</pwg:Width><pwg:Height>%d</pwg:Height></pwg:ScanRegion></pwg:ScanRegions><pwg:InputSource>Platen</pwg:InputSource><scan:ColorMode>%s</scan:ColorMode><pwg:DocumentFormat>image/jpeg</pwg:DocumentFormat>%s<scan:XResolution>%d</scan:XResolution><scan:YResolution>%d</scan:YResolution></scan:ScanSettings>`,
		xmlEsc(ver), a[0], a[1], mode, ext, o.DPI, o.DPI)
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/ScanJobs", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/xml")
	r, err := lanClient.Do(req)
	if err != nil {
		return nil, err
	}
	io.Copy(io.Discard, r.Body)
	r.Body.Close()
	switch {
	case r.StatusCode == 503:
		return nil, errors.New("Сканер занят. Если на экране принтера горит ошибка чернил, сначала снимите её и повторите")
	case r.StatusCode == 409:
		return nil, errors.New("Принтер не принял эти настройки сканирования. Попробуйте 300 dpi и область «Всё стекло»")
	case r.StatusCode != 201:
		return nil, fmt.Errorf("Принтер отказался сканировать (HTTP %d)", r.StatusCode)
	}
	// Имя хоста в Location у принтеров бывает неверным, берём только путь.
	bu, _ := url.Parse(base)
	lu, err := url.Parse(r.Header.Get("Location"))
	if err != nil || lu.Path == "" {
		return nil, errors.New("Принтер не сообщил, где забрать скан")
	}
	job := bu.Scheme + "://" + bu.Host + strings.TrimSuffix(lu.Path, "/")
	defer func() { // задание закрываем в любом случае, иначе сканер останется занят
		dctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		if dr, err := http.NewRequestWithContext(dctx, "DELETE", job, nil); err == nil {
			if x, err := lanClient.Do(dr); err == nil {
				x.Body.Close()
			}
		}
	}()
	for {
		nr, err := http.NewRequestWithContext(ctx, "GET", job+"/NextDocument", nil)
		if err != nil {
			return nil, err
		}
		resp, err := lanClient.Do(nr)
		if err != nil {
			return nil, fmt.Errorf("Связь со сканером прервалась: %w", err)
		}
		b, rerr := io.ReadAll(io.LimitReader(resp.Body, 300<<20))
		resp.Body.Close()
		switch resp.StatusCode {
		case 200:
			if rerr != nil {
				return nil, errors.New("Скан пришёл не полностью. Повторите")
			}
			return b, nil
		case 503:
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(700 * time.Millisecond):
			}
		default:
			return nil, fmt.Errorf("Сканер прервал задание (HTTP %d)", resp.StatusCode)
		}
	}
}

func xmlEsc(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}
