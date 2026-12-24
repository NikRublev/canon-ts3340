package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

type icaEvent struct {
	kind string
	text string // путь к файлу или текст ошибки
}

type ica struct {
	mu    sync.Mutex
	self  objc.ID
	brow  objc.ID
	devs  map[objc.ID]string
	ev    chan icaEvent
	tasks chan func()
	trMu  sync.Mutex
	trace []string // ход последнего сканирования, показывается при ошибке
	t0    time.Time
}

func (c *ica) log(s string) {
	c.trMu.Lock()
	defer c.trMu.Unlock()
	if len(c.trace) < 60 {
		c.trace = append(c.trace, fmt.Sprintf("%.1f с %s", time.Since(c.t0).Seconds(), s))
	}
}

func (c *ica) Trace() string {
	c.trMu.Lock()
	defer c.trMu.Unlock()
	return strings.Join(c.trace, "\n")
}

func goStr(o objc.ID) string {
	if o == 0 {
		return ""
	}
	return objc.Send[string](o, sel("UTF8String"))
}

func errText(e objc.ID) string {
	if e == 0 {
		return ""
	}
	if s := goStr(e.Send(sel("localizedDescription"))); s != "" {
		return s
	}
	return "неизвестная ошибка"
}

// newICA вызывается из главного потока до запуска цикла событий.
func newICA() *ica {
	const p = "/System/Library/Frameworks/ImageCaptureCore.framework/ImageCaptureCore"
	if _, err := purego.Dlopen(p, purego.RTLD_GLOBAL|purego.RTLD_LAZY); err != nil || objc.GetClass("ICDeviceBrowser") == 0 {
		return nil
	}
	c := &ica{devs: map[objc.ID]string{}, ev: make(chan icaEvent, 64), tasks: make(chan func(), 16)}
	push := func(kind, text string) {
		c.log(kind + " " + text)
		select {
		case c.ev <- icaEvent{kind, text}:
		default:
		}
	}
	cls, err := objc.RegisterClass("TSScanDelegate", objc.GetClass("NSObject"), nil, nil, []objc.MethodDef{
		{Cmd: sel("tsRun:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			select {
			case f := <-c.tasks:
				f()
			default:
			}
		}},
		{Cmd: sel("deviceBrowser:didAddDevice:moreComing:"), Fn: func(_ objc.ID, _ objc.SEL, _, d objc.ID, _ bool) {
			d.Send(sel("retain"))
			n := goStr(d.Send(sel("name")))
			c.mu.Lock()
			c.devs[d] = n
			c.mu.Unlock()
		}},
		{Cmd: sel("deviceBrowser:didRemoveDevice:moreGoing:"), Fn: func(_ objc.ID, _ objc.SEL, _, d objc.ID, _ bool) {
			c.mu.Lock()
			delete(c.devs, d) // объект не освобождаем: им ещё может пользоваться сканирование
			c.mu.Unlock()
			push("gone", "Принтер отключился")
		}},
		{Cmd: sel("didRemoveDevice:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { push("gone", "Принтер отключился") }},
		{Cmd: sel("device:didOpenSessionWithError:"), Fn: func(_ objc.ID, _ objc.SEL, _, e objc.ID) { push("open", errText(e)) }},
		{Cmd: sel("device:didCloseSessionWithError:"), Fn: func(_ objc.ID, _ objc.SEL, _, _ objc.ID) { push("closed", "") }},
		{Cmd: sel("deviceDidBecomeReady:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { push("ready", "") }},
		{Cmd: sel("device:didEncounterError:"), Fn: func(_ objc.ID, _ objc.SEL, _, e objc.ID) { push("error", errText(e)) }},
		{Cmd: sel("scannerDevice:didSelectFunctionalUnit:error:"), Fn: func(_ objc.ID, _ objc.SEL, _, _, e objc.ID) { push("unit", errText(e)) }},
		{Cmd: sel("scannerDevice:didScanToURL:"), Fn: func(_ objc.ID, _ objc.SEL, _, u objc.ID) {
			push("file", goStr(u.Send(sel("path"))))
		}},
		{Cmd: sel("scannerDevice:didCompleteScanWithError:"), Fn: func(_ objc.ID, _ objc.SEL, _, e objc.ID) { push("done", errText(e)) }},
	})
	if err != nil {
		return nil
	}
	c.self = objc.ID(cls).Send(sel("new"))
	c.brow = alloc("ICDeviceBrowser").Send(sel("init"))
	c.brow.Send(sel("setDelegate:"), c.self)
	const scanner, local = 0x2, 0x100 // сетевые сканеры находим сами по eSCL
	c.brow.Send(sel("setBrowsedDeviceTypeMask:"), uint(scanner|local))
	c.brow.Send(sel("start"))
	return c
}

func (c *ica) Names() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, n := range c.devs {
		out = append(out, n)
	}
	return out
}

// onMain выполняет f в главном потоке: ImageCaptureCore работает только там.
func (c *ica) onMain(f func()) {
	done := make(chan struct{})
	c.tasks <- func() { defer close(done); f() }
	c.self.Send(sel("performSelectorOnMainThread:withObject:waitUntilDone:"), sel("tsRun:"), objc.ID(0), false)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
	}
}

func (c *ica) wait(ctx context.Context, d time.Duration, kinds ...string) (icaEvent, error) {
	t := time.After(d)
	for {
		select {
		case <-ctx.Done():
			return icaEvent{}, ctx.Err()
		case <-t:
			return icaEvent{}, context.DeadlineExceeded
		case e := <-c.ev:
			if e.kind == "gone" || e.kind == "error" {
				return e, errors.New(e.text)
			}
			for _, k := range kinds {
				if e.kind == k {
					if k != "file" && e.text != "" {
						return e, errors.New(e.text)
					}
					return e, nil
				}
			}
		}
	}
}

func (c *ica) Scan(ctx context.Context, name string, o ScanOpts, dir string) (string, int, error) {
	c.mu.Lock()
	var dev objc.ID
	for d, n := range c.devs {
		if n == name {
			dev = d
		}
	}
	c.mu.Unlock()
	if dev == 0 {
		return "", 0, errors.New("Принтер отключился. Проверьте кабель USB")
	}
	c.trMu.Lock()
	c.trace, c.t0 = nil, time.Now()
	c.trMu.Unlock()
	for len(c.ev) > 0 {
		<-c.ev
	}
	c.onMain(func() {
		dev.Send(sel("setDelegate:"), c.self)
		dev.Send(sel("requestOpenSession"))
	})
	defer c.onMain(func() { dev.Send(sel("requestCloseSession")) })
	if _, err := c.wait(ctx, 40*time.Second, "open"); err != nil {
		return "", 0, scanErr("Сканер не открылся", err)
	}
	// Готовность некоторые драйверы не присылают, поэтому таймаут здесь не ошибка.
	if _, err := c.wait(ctx, 25*time.Second, "ready"); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return "", 0, scanErr("Сканер не готов", err)
	}
	have := false
	c.onMain(func() {
		c.log("устройство: " + desc(dev))
		c.log("блоки: " + desc(dev.Send(sel("availableFunctionalUnitTypes"))))
		u := dev.Send(sel("selectedFunctionalUnit"))
		c.log("выбран: " + desc(u))
		have = u != 0 && objc.Send[uint](u, sel("type")) == 0 // 0 — стекло
		if !have {
			dev.Send(sel("requestSelectFunctionalUnit:"), uint(0))
		}
	})
	if !have {
		if _, err := c.wait(ctx, 15*time.Second, "unit"); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return "", 0, scanErr("Не удалось выбрать стекло сканера", err)
		}
	}
	dpi, ok := o.DPI, false
	c.onMain(func() {
		u := dev.Send(sel("selectedFunctionalUnit"))
		if u == 0 {
			return
		}
		ok = true
		u.Send(sel("setMeasurementUnit:"), uint(0)) // дюймы
		if set := u.Send(sel("supportedResolutions")); set != 0 {
			dpi = nearest(set, o.DPI)
		}
		u.Send(sel("setResolution:"), uint(dpi))
		px := uint(2) // цвет
		if o.Gray {
			px = 1
		}
		u.Send(sel("setPixelDataType:"), px)
		u.Send(sel("setBitDepth:"), uint(8))
		full := objc.Send[nsSize](u, sel("physicalSize"))
		s := full
		if a, known := areas[o.Area]; known {
			s = nsSize{float64(a[0]) / 300, float64(a[1]) / 300}
			if full.W > 0 && s.W > full.W {
				s.W = full.W
			}
			if full.H > 0 && s.H > full.H {
				s.H = full.H
			}
		}
		if s.W > 0 && s.H > 0 {
			u.Send(sel("setScanArea:"), nsRect{S: s})
		}
		dev.Send(sel("setTransferMode:"), uint(0)) // сразу в файл
		dev.Send(sel("setDownloadsDirectory:"), class("NSURL").Send(sel("fileURLWithPath:isDirectory:"), nsstr(dir), true))
		dev.Send(sel("setDocumentName:"), nsstr("scan-"+randHex(5)))
		dev.Send(sel("setDocumentUTI:"), nsstr("public.jpeg"))
		dev.Send(sel("requestScan"))
	})
	if !ok {
		return "", 0, errors.New("Сканер не сообщил о себе. Выключите и включите принтер")
	}
	file := ""
	for {
		e, err := c.wait(ctx, 4*time.Minute, "file", "done")
		if err != nil {
			c.onMain(func() { dev.Send(sel("cancelScan")) })
			c.wait(context.Background(), 8*time.Second, "done")
			return "", 0, scanErr("Сканирование не удалось", err)
		}
		if e.kind == "file" {
			file = e.text
			continue
		}
		if file == "" {
			return "", 0, errors.New("Сканер закончил, но не передал картинку. Повторите")
		}
		return file, dpi, nil
	}
}

func desc(o objc.ID) string {
	if o == 0 {
		return "нет"
	}
	return goStr(o.Send(sel("description")))
}

func scanErr(what string, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New(what + ": принтер не ответил вовремя. Если на его экране горит код ошибки, сначала снимите её")
	}
	return errors.New(what + ": " + err.Error())
}

// nearest выбирает ближайшее не меньшее разрешение из NSIndexSet.
func nearest(set objc.ID, want int) int {
	const none = int(^uint(0) >> 1) // NSNotFound
	if v := objc.Send[int](set, sel("indexGreaterThanOrEqualToIndex:"), uint(want)); v != none && v > 0 {
		return v
	}
	if v := objc.Send[int](set, sel("lastIndex")); v != none && v > 0 {
		return v
	}
	return want
}
