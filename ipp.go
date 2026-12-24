package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// Минимальный клиент IPP: только чтение атрибутов.

type ippGroup struct {
	Tag   byte
	Attrs map[string][]any
}

func (g ippGroup) str(n string) string {
	if v := g.Attrs[n]; len(v) > 0 {
		if s, ok := v[0].(string); ok {
			return s
		}
	}
	return ""
}
func (g ippGroup) num(n string, def int) int {
	if v := g.Attrs[n]; len(v) > 0 {
		if i, ok := v[0].(int); ok {
			return i
		}
	}
	return def
}
func (g ippGroup) strs(n string) (out []string) {
	for _, v := range g.Attrs[n] {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return
}
func (g ippGroup) nums(n string) (out []int) {
	for _, v := range g.Attrs[n] {
		if s, ok := v.(int); ok {
			out = append(out, s)
		}
	}
	return
}

type ippReqAttr struct {
	Tag  byte
	Name string
	Vals []string
}

func ippEncode(op uint16, attrs []ippReqAttr) []byte {
	var b bytes.Buffer
	b.Write([]byte{2, 0})
	binary.Write(&b, binary.BigEndian, op)
	binary.Write(&b, binary.BigEndian, uint32(1))
	b.WriteByte(1)
	put := func(tag byte, name, val string) {
		b.WriteByte(tag)
		binary.Write(&b, binary.BigEndian, uint16(len(name)))
		b.WriteString(name)
		binary.Write(&b, binary.BigEndian, uint16(len(val)))
		b.WriteString(val)
	}
	put(0x47, "attributes-charset", "utf-8")
	put(0x48, "attributes-natural-language", "en")
	for _, a := range attrs {
		for i, v := range a.Vals {
			n := a.Name
			if i > 0 {
				n = ""
			}
			put(a.Tag, n, v)
		}
	}
	b.WriteByte(3)
	return b.Bytes()
}

func ippDecode(p []byte) (status int, groups []ippGroup, err error) {
	if len(p) < 9 {
		return 0, nil, errors.New("короткий ответ IPP")
	}
	status = int(binary.BigEndian.Uint16(p[2:]))
	i := 8
	var cur *ippGroup
	last := ""
	depth := 0
	for i < len(p) {
		tag := p[i]
		i++
		if tag == 3 {
			break
		}
		if tag < 0x10 {
			groups = append(groups, ippGroup{Tag: tag, Attrs: map[string][]any{}})
			cur = &groups[len(groups)-1]
			last = ""
			continue
		}
		rd := func() ([]byte, bool) {
			if i+2 > len(p) {
				return nil, false
			}
			n := int(binary.BigEndian.Uint16(p[i:]))
			i += 2
			if i+n > len(p) {
				return nil, false
			}
			v := p[i : i+n]
			i += n
			return v, true
		}
		name, ok1 := rd()
		val, ok2 := rd()
		if !ok1 || !ok2 {
			return status, groups, errors.New("обрезанный ответ IPP")
		}
		// Вложенные коллекции не нужны, пропускаем целиком.
		if tag == 0x34 {
			depth++
			continue
		}
		if tag == 0x37 {
			depth--
			continue
		}
		if depth > 0 || cur == nil {
			continue
		}
		if len(name) > 0 {
			last = string(name)
		}
		var v any
		switch {
		case tag == 0x21 || tag == 0x23:
			if len(val) != 4 {
				continue
			}
			v = int(int32(binary.BigEndian.Uint32(val)))
		case tag == 0x22:
			v = len(val) == 1 && val[0] == 1
		case tag == 0x35 || tag == 0x36: // строка с языком
			if len(val) >= 2 {
				l := int(binary.BigEndian.Uint16(val))
				if 4+l <= len(val) {
					v = string(val[4+l:])
				}
			}
		case tag >= 0x40 && tag < 0x5f || tag == 0x30:
			v = string(val)
		}
		if v != nil {
			cur.Attrs[last] = append(cur.Attrs[last], v)
		}
	}
	return status, groups, nil
}

func ippCall(c *http.Client, url string, op uint16, attrs []ippReqAttr) ([]ippGroup, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(ippEncode(op, attrs)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/ipp")
	r, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return nil, fmt.Errorf("IPP: HTTP %d", r.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	st, g, err := ippDecode(b)
	if err != nil {
		return nil, err
	}
	if st >= 0x0400 {
		return g, fmt.Errorf("IPP: статус 0x%04x", st)
	}
	return g, nil
}

var lanClient = newLANClient()

func groupsOf(gs []ippGroup, tag byte) (out []ippGroup) {
	for _, g := range gs {
		if g.Tag == tag {
			out = append(out, g)
		}
	}
	return
}

var printerAttrs = []string{"printer-name", "printer-info", "printer-make-and-model", "printer-state", "printer-state-reasons",
	"printer-state-message", "printer-is-accepting-jobs", "marker-names", "marker-levels", "marker-colors", "marker-types",
	"marker-low-levels", "marker-message", "marker-change-time", "device-uri", "printer-uri-supported", "printer-firmware-string-version", "printer-more-info"}

func getPrinter(c *http.Client, httpURL, ippURI string) (ippGroup, error) {
	gs, err := ippCall(c, httpURL, 0x000B, []ippReqAttr{
		{0x45, "printer-uri", []string{ippURI}},
		{0x42, "requesting-user-name", []string{userName()}},
		{0x44, "requested-attributes", printerAttrs}})
	if err != nil {
		return ippGroup{}, err
	}
	if p := groupsOf(gs, 4); len(p) > 0 {
		return p[0], nil
	}
	return ippGroup{}, errors.New("принтер не вернул сведений о себе")
}

// Сначала IPv4: у домашних принтеров link-local IPv6 часто отвечает с задержкой.
func newLANClient() *http.Client {
	d := &net.Dialer{Timeout: 4 * time.Second}
	t := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			c, err := d.DialContext(ctx, "tcp4", addr)
			if err != nil {
				return d.DialContext(ctx, "tcp", addr)
			}
			return c, nil
		},
		TLSClientConfig:     printerTLS(),
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     20 * time.Second,
	}
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
