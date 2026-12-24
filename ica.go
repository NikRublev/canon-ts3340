package main

import (
	"context"
	"strings"
)

// Сканер, подключённый по USB. На Mac реализован через ImageCaptureCore (ica_darwin.go).
type usbScanner interface {
	Names() []string
	Scan(ctx context.Context, name string, o ScanOpts, dir string) (file string, dpi int, err error)
	Trace() string
}

var usb usbScanner

func pickUSB(d *Device) string {
	if usb == nil || d == nil {
		return ""
	}
	n := usb.Names()
	for _, x := range n {
		if containsFold(d.Name, x) || containsFold(x, d.Name) {
			return x
		}
	}
	for _, x := range n {
		if containsFold(x, "TS33") {
			return x
		}
	}
	return ""
}

func containsFold(a, b string) bool {
	return b != "" && strings.Contains(strings.ToLower(a), strings.ToLower(b))
}
