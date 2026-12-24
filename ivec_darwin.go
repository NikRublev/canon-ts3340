package main

import (
	"errors"
	"fmt"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Прямой доступ к USB-каналу принтера через IOKit. AirPrint занимает соседний интерфейс, поэтому они не мешают друг другу.

const (
	canonVID       = 1193
	ts3300PID      = 6306
	usbTimeout     = 0xe0004051
	usbStall       = 0xe000404f
	usbAborted     = 0xe00002eb // тем же кодом macOS сообщает об истёкшем ожидании
	usbBusy        = 0xe00002c5
	usbNoResources = 0xe00002be
)

var iokit struct {
	ready    bool
	matching func(string) uintptr
	services func(uint32, uintptr, *uint32) int32
	next     func(uint32) uint32
	release  func(uint32) int32
	prop     func(uint32, uintptr, uintptr, uint32) uintptr
	plugin   func(uint32, uintptr, uintptr, *uintptr, *int32) int32
	cfstr    func(uintptr, string, uint32) uintptr
	cfnum    func(uintptr, int, *int64) bool
	cfrel    func(uintptr)
}

func init() { openIVEC = openUSB }

func loadIOKit() error {
	if iokit.ready {
		return nil
	}
	io, err := purego.Dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", purego.RTLD_GLOBAL|purego.RTLD_LAZY)
	if err != nil {
		return err
	}
	cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_GLOBAL|purego.RTLD_LAZY)
	if err != nil {
		return err
	}
	purego.RegisterLibFunc(&iokit.matching, io, "IOServiceMatching")
	purego.RegisterLibFunc(&iokit.services, io, "IOServiceGetMatchingServices")
	purego.RegisterLibFunc(&iokit.next, io, "IOIteratorNext")
	purego.RegisterLibFunc(&iokit.release, io, "IOObjectRelease")
	purego.RegisterLibFunc(&iokit.prop, io, "IORegistryEntryCreateCFProperty")
	purego.RegisterLibFunc(&iokit.plugin, io, "IOCreatePlugInInterfaceForService")
	purego.RegisterLibFunc(&iokit.cfstr, cf, "CFStringCreateWithCString")
	purego.RegisterLibFunc(&iokit.cfnum, cf, "CFNumberGetValue")
	purego.RegisterLibFunc(&iokit.cfrel, cf, "CFRelease")
	iokit.ready = true
	cfLib = cf
	return nil
}

var cfLib uintptr

// cfUUID создаёт CFUUID из строки: так не нужно передавать 16 отдельных байтов.
func cfUUID(s string) uintptr {
	var f func(uintptr, uintptr) uintptr
	purego.RegisterLibFunc(&f, cfLib, "CFUUIDCreateFromString")
	str := iokit.cfstr(0, s, 0x08000100)
	defer iokit.cfrel(str)
	return f(0, str)
}

func regInt(svc uint32, key string) int64 {
	k := iokit.cfstr(0, key, 0x08000100)
	defer iokit.cfrel(k)
	v := iokit.prop(svc, k, 0, 0)
	if v == 0 {
		return -1
	}
	defer iokit.cfrel(v)
	var n int64
	if !iokit.cfnum(v, 4, &n) {
		return -1
	}
	return n
}

func peek(p uintptr) uintptr { return **(**uintptr)(unsafe.Pointer(&p)) }

// method привязывает функцию из таблицы COM-интерфейса.
func method(fn any, self uintptr, i uintptr) { purego.RegisterFunc(fn, peek(peek(self)+i*8)) }

type usbLink struct {
	self    uintptr
	in, out uint8
	read    func(uintptr, uint8, *byte, *uint32, uint32, uint32) int32
	write   func(uintptr, uint8, *byte, uint32, uint32, uint32) int32
	clear   func(uintptr, uint8) int32
	close   func(uintptr) int32
	free    func(uintptr) uint32
}

func openUSB() (ivecLink, error) {
	if err := loadIOKit(); err != nil {
		return nil, err
	}
	var it uint32
	if r := iokit.services(0, iokit.matching("IOUSBHostInterface"), &it); r != 0 {
		return nil, fmt.Errorf("USB: 0x%08x", uint32(r))
	}
	defer iokit.release(it)
	var svc uint32
	for s := iokit.next(it); s != 0; s = iokit.next(it) {
		if svc == 0 && regInt(s, "idVendor") == canonVID && regInt(s, "idProduct") == ts3300PID &&
			regInt(s, "bInterfaceClass") == 7 && regInt(s, "bInterfaceSubClass") == 1 && regInt(s, "bInterfaceProtocol") == 2 {
			svc = s
			continue
		}
		iokit.release(s)
	}
	if svc == 0 {
		return nil, errors.New("Принтер не найден по USB. Проверьте кабель и питание")
	}
	defer iokit.release(svc)

	ut, pt := cfUUID("2D9786C6-9EF3-11D4-AD51-000A27052861"), cfUUID("C244E858-109C-11D4-91D4-0050E4C6426F")
	defer iokit.cfrel(ut)
	defer iokit.cfrel(pt)
	var plug uintptr
	var score int32
	var r int32
	for range 8 { // macOS изредка отвечает «нет ресурсов» без причины, повтор помогает
		if r = iokit.plugin(svc, ut, pt, &plug, &score); uint32(r) != usbNoResources {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if r != 0 || plug == 0 {
		return nil, fmt.Errorf("macOS не дала доступ к USB-каналу принтера (0x%08x)", uint32(r))
	}
	var query func(uintptr, uint64, uint64, *uintptr) int32
	var freePlug func(uintptr) uint32
	method(&query, plug, 1)
	method(&freePlug, plug, 3)
	// 17F9E59C-B0A1-401D-9AC0-8DE27AC6047E, интерфейс версии 700; 16 байт идут двумя регистрами
	id := [16]byte{0x17, 0xF9, 0xE5, 0x9C, 0xB0, 0xA1, 0x40, 0x1D, 0x9A, 0xC0, 0x8D, 0xE2, 0x7A, 0xC6, 0x04, 0x7E}
	var lo, hi uint64
	for i := range 8 {
		lo |= uint64(id[i]) << (8 * i)
		hi |= uint64(id[8+i]) << (8 * i)
	}
	var self uintptr
	r = query(plug, lo, hi, &self)
	freePlug(plug)
	if r != 0 || self == 0 {
		return nil, fmt.Errorf("USB-канал принтера не открылся (0x%08x)", uint32(r))
	}
	l := &usbLink{self: self}
	var open func(uintptr) int32
	var count func(uintptr, *uint8) int32
	var props func(uintptr, uint8, *uint8, *uint8, *uint8, *uint16, *uint8) int32
	method(&l.free, self, 3)
	method(&open, self, 8)
	method(&l.close, self, 9)
	method(&count, self, 19)
	method(&props, self, 26)
	method(&l.clear, self, 45)
	method(&l.read, self, 39)
	method(&l.write, self, 40)
	if r := open(self); r != 0 {
		l.free(self)
		if uint32(r) == usbBusy {
			return nil, errors.New("Канал принтера занят другой программой. Дождитесь конца печати и повторите")
		}
		return nil, fmt.Errorf("USB-канал принтера не открылся (0x%08x)", uint32(r))
	}
	var n uint8
	count(self, &n)
	for p := uint8(1); p <= n; p++ {
		var dir, num, typ, ival uint8
		var size uint16
		if props(self, p, &dir, &num, &typ, &size, &ival) == 0 && typ == 2 { // bulk
			if dir == 1 {
				l.in = p
			} else if dir == 0 {
				l.out = p
			}
		}
	}
	if l.in == 0 || l.out == 0 {
		l.Close()
		return nil, errors.New("У принтера нет двустороннего USB-канала")
	}
	return l, nil
}

func (l *usbLink) Write(b []byte) error {
	r := l.write(l.self, l.out, &b[0], uint32(len(b)), 8000, 10000)
	if r != 0 {
		l.clear(l.self, l.out)
		return fmt.Errorf("Принтер не принимает команды (0x%08x)", uint32(r))
	}
	return nil
}

func (l *usbLink) Read(wait time.Duration) ([]byte, error) {
	b := make([]byte, 65536)
	n := uint32(len(b))
	ms := uint32(wait.Milliseconds())
	switch r := uint32(l.read(l.self, l.in, &b[0], &n, ms, ms+500)); r {
	case 0:
		return b[:n], nil
	case usbTimeout, usbAborted, usbStall:
		l.clear(l.self, l.in)
		if n < uint32(len(b)) { // часть ответа могла успеть прийти
			return b[:n], nil
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("Связь с принтером прервалась (0x%08x)", r)
	}
}

func (l *usbLink) Close() { l.close(l.self); l.free(l.self) }
