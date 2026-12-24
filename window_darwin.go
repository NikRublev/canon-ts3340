package main

import (
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

type nsPoint struct{ X, Y float64 }
type nsSize struct{ W, H float64 }
type nsRect struct {
	O nsPoint
	S nsSize
}

func sel(s string) objc.SEL    { return objc.RegisterName(s) }
func class(s string) objc.ID   { return objc.ID(objc.GetClass(s)) }
func nsstr(s string) objc.ID   { return class("NSString").Send(sel("stringWithUTF8String:"), s) }
func alloc(cls string) objc.ID { return class(cls).Send(sel("alloc")) }

// runWindow открывает обычное окно macOS с WebView и ждёт выхода из программы.
func runWindow(u, title string, shown, quit func()) bool {
	for _, f := range []string{"Cocoa", "WebKit"} {
		if _, err := purego.Dlopen("/System/Library/Frameworks/"+f+".framework/"+f, purego.RTLD_GLOBAL|purego.RTLD_LAZY); err != nil {
			return false
		}
	}
	if objc.GetClass("WKWebView") == 0 {
		return false
	}
	class("NSAutoreleasePool").Send(sel("new"))
	nsapp := class("NSApplication").Send(sel("sharedApplication"))
	nsapp.Send(sel("setActivationPolicy:"), 0)

	dc, err := objc.RegisterClass("TSDelegate", objc.GetClass("NSObject"), nil, nil, []objc.MethodDef{
		{Cmd: sel("applicationShouldTerminateAfterLastWindowClosed:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) bool { return true }},
		{Cmd: sel("applicationWillTerminate:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { shown(); quit() }},
	})
	if err != nil {
		return false
	}
	nsapp.Send(sel("setDelegate:"), objc.ID(dc).Send(sel("new")))

	// Меню: без него не работают ⌘Q, ⌘W, ⌘C и ⌘V.
	bar := alloc("NSMenu").Send(sel("init"))
	sub := func(name string, items [][3]string) {
		top := alloc("NSMenuItem").Send(sel("init"))
		m := alloc("NSMenu").Send(sel("initWithTitle:"), nsstr(name))
		for _, it := range items {
			m.Send(sel("addItemWithTitle:action:keyEquivalent:"), nsstr(it[0]), sel(it[1]), nsstr(it[2]))
		}
		top.Send(sel("setSubmenu:"), m)
		bar.Send(sel("addItem:"), top)
	}
	sub(title, [][3]string{{"Скрыть " + title, "hide:", "h"}, {"Завершить " + title, "terminate:", "q"}})
	sub("Правка", [][3]string{{"Отменить", "undo:", "z"}, {"Вырезать", "cut:", "x"}, {"Скопировать", "copy:", "c"}, {"Вставить", "paste:", "v"}, {"Выбрать всё", "selectAll:", "a"}})
	sub("Окно", [][3]string{{"Свернуть", "performMiniaturize:", "m"}, {"Закрыть", "performClose:", "w"}})
	nsapp.Send(sel("setMainMenu:"), bar)

	r := nsRect{S: nsSize{1000, 700}}
	const titled, closable, mini, resizable = 1, 2, 4, 8
	w := alloc("NSWindow").Send(sel("initWithContentRect:styleMask:backing:defer:"), r, uint(titled|closable|mini|resizable), uint(2), false)
	w.Send(sel("setReleasedWhenClosed:"), false)
	w.Send(sel("setTitle:"), nsstr(title))
	w.Send(sel("setContentMinSize:"), nsSize{760, 560})

	cfg := alloc("WKWebViewConfiguration").Send(sel("init"))
	web := alloc("WKWebView").Send(sel("initWithFrame:configuration:"), r, cfg)
	w.Send(sel("setContentView:"), web)
	req := class("NSURLRequest").Send(sel("requestWithURL:"), class("NSURL").Send(sel("URLWithString:"), nsstr(u)))
	web.Send(sel("loadRequest:"), req)

	if c := newICA(); c != nil {
		usb = c
	}
	w.Send(sel("center"))
	w.Send(sel("setFrameAutosaveName:"), nsstr("main"))
	w.Send(sel("makeKeyAndOrderFront:"), objc.ID(0))
	nsapp.Send(sel("activateIgnoringOtherApps:"), true)
	time.AfterFunc(3*time.Second, shown)
	nsapp.Send(sel("run"))
	return true
}
