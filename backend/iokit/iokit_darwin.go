//go:build darwin

// Package iokit implements MTP USB device discovery and bulk transport on
// macOS using purego bindings to the IOKit and CoreFoundation frameworks. No
// CGO and no external libraries are required.
//
// This is a low-level implementation package; applications should import
// github.com/kiltum/gomtp instead. Enumerate returns MTP-capable USB interfaces
// (standard class 6/1/1-2 or vendor-specific interfaces whose interface string
// contains "MTP") and Open returns a container transport implementing the
// internal MTP Transport interface. Errors are wrapped with the sentinels from
// the root gomtp package (ErrDeviceBusy for exclusive-access conflicts,
// ErrPermission, ErrDisconnected, ErrTimeout, ErrUnsupported).
package iokit

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/kiltum/gomtp/internal/mtp"
)

const (
	coreFoundationLib = "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation"
	iokitLib          = "/System/Library/Frameworks/IOKit.framework/IOKit"

	kCFStringEncodingUTF8 = 0x08000100
	kCFNumberSInt64Type   = 4

	usbInterfaceClassMTP = 6
	usbInterfaceSubClass = 1
	usbInterfaceProtoPTP = 1
	usbInterfaceProtoMTP = 2
	usbTransferBulk      = 2
	usbDirectionIn       = 1
	usbDirectionOut      = 0

	uuidUserClient = "2D9786C6-9EF3-11D4-AD51-000A27052861"
	uuidPlugIn     = "C244E858-109C-11D4-91D4-0050E4C6426F"
	uuidIface650   = "08151A89-8081-4087-8F9E-0AFEDFDB5D9F"
)

// IOKit return codes (see <IOKit/IOReturn.h> and <IOKit/usb/USB.h>).
const (
	kIOReturnSuccess         uint32 = 0
	kIOReturnNoDevice        uint32 = 0xe00002c0
	kIOReturnExclusiveAccess uint32 = 0xe00002c5
	kIOReturnUnsupported     uint32 = 0xe00002c7
	kIOReturnNotOpen         uint32 = 0xe00002cd
	kIOReturnBusy            uint32 = 0xe00002d5
	kIOReturnTimeout         uint32 = 0xe00002d6
	kIOReturnNotPermitted    uint32 = 0xe00002e2
	kIOReturnUnsupportedMode uint32 = 0xe00002e6
	kIOReturnAborted         uint32 = 0xe00002eb
	kIOReturnNotResponding   uint32 = 0xe00002ed
	kIOUSBPipeStalled        uint32 = 0xe000404f
)

// Vtable slot indices (IUNKNOWN_C_GUTS occupies slots 0..3).
const (
	slotRelease           = 3
	slotUSBInterfaceOpen  = 4 + 4
	slotUSBInterfaceClose = 4 + 5
	slotGetNumEndpoints   = 4 + 15
	slotGetPipeProperties = 4 + 22
	slotAbortPipe         = 4 + 24
	slotReadPipeTO        = 4 + 35
	slotWritePipeTO       = 4 + 36
	slotClearPipeStall    = 4 + 41
)

// Device describes an MTP-capable USB interface found via IOKit. It is
// converted to gomtp.DeviceInfo by the root package.
type Device struct {
	// ID is an opaque IOKit location identifier ("iokit:<locationID>") used
	// with Open.
	ID string
	// VendorID/ProductID are the USB vendor and product IDs.
	VendorID  uint16
	ProductID uint16
	// Manufacturer/Product/Serial are USB descriptor strings (may be empty).
	Manufacturer string
	Product      string
	Serial       string
}

var interfaceClasses = []string{"IOUSBHostInterface", "IOUSBInterface"}

type symbols struct {
	iosServiceMatching            uintptr
	iosServiceGetMatchingServices uintptr
	ioIteratorNext                uintptr
	ioObjectRelease               uintptr
	ioRegEntryCreateCFProperty    uintptr
	ioRegEntryGetParentEntry      uintptr
	ioCreatePlugInInterface       uintptr
	cfStringCreateWithCString     uintptr
	cfStringGetCString            uintptr
	cfUUIDCreateFromString        uintptr
	cfNumberGetValue              uintptr
	cfGetTypeID                   uintptr
	cfStringGetTypeID             uintptr
	cfNumberGetTypeID             uintptr
	cfRelease                     uintptr
}

var (
	symsOnce sync.Once
	syms     *symbols
	symsErr  error
)

func loadSymbols() (*symbols, error) {
	symsOnce.Do(func() {
		cf, err := purego.Dlopen(coreFoundationLib, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			symsErr = fmt.Errorf("iokit: dlopen CoreFoundation: %w", err)
			return
		}
		io, err := purego.Dlopen(iokitLib, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			symsErr = fmt.Errorf("iokit: dlopen IOKit: %w", err)
			return
		}
		s := &symbols{}
		type entry struct {
			dst  *uintptr
			lib  uintptr
			name string
		}
		entries := []entry{
			{&s.iosServiceMatching, io, "IOServiceMatching"},
			{&s.iosServiceGetMatchingServices, io, "IOServiceGetMatchingServices"},
			{&s.ioIteratorNext, io, "IOIteratorNext"},
			{&s.ioObjectRelease, io, "IOObjectRelease"},
			{&s.ioRegEntryCreateCFProperty, io, "IORegistryEntryCreateCFProperty"},
			{&s.ioRegEntryGetParentEntry, io, "IORegistryEntryGetParentEntry"},
			{&s.ioCreatePlugInInterface, io, "IOCreatePlugInInterfaceForService"},
			{&s.cfStringCreateWithCString, cf, "CFStringCreateWithCString"},
			{&s.cfStringGetCString, cf, "CFStringGetCString"},
			{&s.cfUUIDCreateFromString, cf, "CFUUIDCreateFromString"},
			{&s.cfNumberGetValue, cf, "CFNumberGetValue"},
			{&s.cfGetTypeID, cf, "CFGetTypeID"},
			{&s.cfStringGetTypeID, cf, "CFStringGetTypeID"},
			{&s.cfNumberGetTypeID, cf, "CFNumberGetTypeID"},
			{&s.cfRelease, cf, "CFRelease"},
		}
		for _, e := range entries {
			fn, err := purego.Dlsym(e.lib, e.name)
			if err != nil {
				symsErr = fmt.Errorf("iokit: resolve %s: %w", e.name, err)
				return
			}
			*e.dst = fn
		}
		syms = s
	})
	return syms, symsErr
}

func call(fn uintptr, args ...uintptr) uintptr {
	r, _, _ := purego.SyscallN(fn, args...)
	return r
}

func cfString(s string) uintptr {
	b := append([]byte(s), 0)
	ref := call(syms.cfStringCreateWithCString, 0, uintptr(unsafe.Pointer(&b[0])), kCFStringEncodingUTF8)
	runtime.KeepAlive(b)
	return ref
}

func cfRelease(ref uintptr) {
	if ref != 0 {
		call(syms.cfRelease, ref)
	}
}

func cfUUIDFromString(s string) uintptr {
	cs := cfString(s)
	if cs == 0 {
		return 0
	}
	defer cfRelease(cs)
	return call(syms.cfUUIDCreateFromString, 0, cs)
}

func getIntProperty(entry uint32, key string) (int64, bool) {
	k := cfString(key)
	if k == 0 {
		return 0, false
	}
	defer cfRelease(k)
	ref := call(syms.ioRegEntryCreateCFProperty, uintptr(entry), k, 0, 0)
	if ref == 0 {
		return 0, false
	}
	defer cfRelease(ref)
	if call(syms.cfGetTypeID, ref) != call(syms.cfNumberGetTypeID) {
		return 0, false
	}
	var v int64
	ok := call(syms.cfNumberGetValue, ref, kCFNumberSInt64Type, uintptr(unsafe.Pointer(&v)))
	runtime.KeepAlive(&v)
	if byte(ok) == 0 {
		return 0, false
	}
	return v, true
}

func getStringProperty(entry uint32, key string) string {
	k := cfString(key)
	if k == 0 {
		return ""
	}
	defer cfRelease(k)
	ref := call(syms.ioRegEntryCreateCFProperty, uintptr(entry), k, 0, 0)
	if ref == 0 {
		return ""
	}
	defer cfRelease(ref)
	if call(syms.cfGetTypeID, ref) != call(syms.cfStringGetTypeID) {
		return ""
	}
	buf := make([]byte, 512)
	ok := call(syms.cfStringGetCString, ref, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), kCFStringEncodingUTF8)
	runtime.KeepAlive(buf)
	if byte(ok) == 0 {
		return ""
	}
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i])
		}
	}
	return string(buf)
}

func firstInt(primary, fallback uint32, key string) (int64, bool) {
	if v, ok := getIntProperty(primary, key); ok {
		return v, true
	}
	if fallback != primary {
		return getIntProperty(fallback, key)
	}
	return 0, false
}

func firstString(primary, fallback uint32, key string) string {
	if v := getStringProperty(primary, key); v != "" {
		return v
	}
	if fallback != primary {
		return getStringProperty(fallback, key)
	}
	return ""
}

func mapError(k uint32) error {
	switch k {
	case kIOReturnSuccess:
		return nil
	case kIOReturnExclusiveAccess, kIOReturnBusy:
		return fmt.Errorf("%w: USB interface is claimed by another process (close Finder/OpenMTP/Android File Transfer or any other MTP app)", mtp.ErrDeviceBusy)
	case kIOReturnNotPermitted:
		return fmt.Errorf("%w: USB access denied by macOS", mtp.ErrPermission)
	case kIOReturnNoDevice, kIOReturnNotResponding, kIOReturnNotOpen:
		return fmt.Errorf("%w: USB device is not available (0x%08x)", mtp.ErrDisconnected, k)
	case kIOReturnTimeout, kIOReturnAborted:
		return fmt.Errorf("%w: USB transfer failed (0x%08x)", mtp.ErrTimeout, k)
	case kIOReturnUnsupported, kIOReturnUnsupportedMode:
		return fmt.Errorf("%w: IOKit error 0x%08x", mtp.ErrUnsupported, k)
	default:
		return fmt.Errorf("iokit: USB error 0x%08x", k)
	}
}

func matchingIterator(className string) (uint32, error) {
	name := append([]byte(className), 0)
	dict := call(syms.iosServiceMatching, uintptr(unsafe.Pointer(&name[0])))
	runtime.KeepAlive(name)
	if dict == 0 {
		return 0, fmt.Errorf("iokit: IOServiceMatching(%s) failed", className)
	}
	var iter uint32
	kr := uint32(call(syms.iosServiceGetMatchingServices, 0, dict, uintptr(unsafe.Pointer(&iter))))
	runtime.KeepAlive(&iter)
	if kr != kIOReturnSuccess {
		return 0, mapError(kr)
	}
	return iter, nil
}

// isMTPInterface accepts the standard USB Still Image / MTP class 6/1/1 or
// 6/1/2, and also vendor-specific interfaces (255/255/0) whose interface
// string contains "MTP". ONYX BOOX e-readers use the latter, as do some
// Android builds.
func isMTPInterface(svc uint32) bool {
	class, ok := getIntProperty(svc, "bInterfaceClass")
	if ok && class == usbInterfaceClassMTP {
		sub, ok := getIntProperty(svc, "bInterfaceSubClass")
		if ok && sub == usbInterfaceSubClass {
			proto, ok := getIntProperty(svc, "bInterfaceProtocol")
			if ok && (proto == usbInterfaceProtoPTP || proto == usbInterfaceProtoMTP) {
				return true
			}
		}
	}
	name := getStringProperty(svc, "kUSBString")
	return strings.Contains(strings.ToUpper(name), "MTP")
}

func serviceToDevice(svc uint32) (Device, bool) {
	if !isMTPInterface(svc) {
		return Device{}, false
	}
	deviceEntry := svc
	var parent uint32
	plane := append([]byte("IOService"), 0)
	kr := uint32(call(syms.ioRegEntryGetParentEntry, uintptr(svc), uintptr(unsafe.Pointer(&plane[0])), uintptr(unsafe.Pointer(&parent))))
	runtime.KeepAlive(plane)
	if kr == kIOReturnSuccess && parent != 0 {
		defer call(syms.ioObjectRelease, uintptr(parent))
		deviceEntry = parent
	}
	vendor, _ := firstInt(deviceEntry, svc, "idVendor")
	product, _ := firstInt(deviceEntry, svc, "idProduct")
	loc, _ := firstInt(deviceEntry, svc, "locationID")
	serial := firstString(deviceEntry, svc, "USB Serial Number")
	id := fmt.Sprintf("iokit:%08x", uint32(loc))
	if loc == 0 {
		id = fmt.Sprintf("iokit:%04x:%04x:%s", vendor, product, serial)
	}
	return Device{
		ID:           id,
		VendorID:     uint16(vendor),
		ProductID:    uint16(product),
		Manufacturer: firstString(deviceEntry, svc, "USB Vendor Name"),
		Product:      firstString(deviceEntry, svc, "USB Product Name"),
		Serial:       serial,
	}, true
}

// Enumerate scans IOKit for USB interfaces matching the MTP/PTP class
// (class 6, subclass 1, protocol 1 or 2) or having an interface string that
// contains "MTP" (the vendor-specific 255/255/0 layout used by ONYX BOOX and
// some Android phones). It returns an empty slice with nil error if none are
// attached and honors context cancellation between services.
func Enumerate(ctx context.Context) ([]Device, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := loadSymbols(); err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var out []Device
	for _, className := range interfaceClasses {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		iter, err := matchingIterator(className)
		if err != nil {
			return nil, err
		}
		for {
			svc := uint32(call(syms.ioIteratorNext, uintptr(iter)))
			if svc == 0 {
				break
			}
			dev, ok := serviceToDevice(svc)
			call(syms.ioObjectRelease, uintptr(svc))
			if ok && !seen[dev.ID] {
				seen[dev.ID] = true
				out = append(out, dev)
			}
		}
		call(syms.ioObjectRelease, uintptr(iter))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Open opens the MTP interface of the device with the given ID (from
// Enumerate), claims it, discovers bulk IN/OUT endpoints, drains stale replies
// from a crashed host, and returns a transport whose Read/Write perform
// synchronous IOKit bulk transfers with context cancellation via AbortPipe.
// Exclusive-access conflicts return ErrDeviceBusy; missing devices return
// ErrDisconnected. The returned transport must be closed by the caller.
func Open(ctx context.Context, id string) (mtp.Transport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := loadSymbols(); err != nil {
		return nil, err
	}
	var svc uint32
outer:
	for _, className := range interfaceClasses {
		iter, err := matchingIterator(className)
		if err != nil {
			return nil, err
		}
		for {
			if err := ctx.Err(); err != nil {
				call(syms.ioObjectRelease, uintptr(iter))
				if svc != 0 {
					call(syms.ioObjectRelease, uintptr(svc))
				}
				return nil, err
			}
			s := uint32(call(syms.ioIteratorNext, uintptr(iter)))
			if s == 0 {
				break
			}
			dev, ok := serviceToDevice(s)
			if ok && dev.ID == id {
				svc = s
				break
			}
			call(syms.ioObjectRelease, uintptr(s))
		}
		call(syms.ioObjectRelease, uintptr(iter))
		if svc != 0 {
			break outer
		}
	}
	if svc == 0 {
		return nil, fmt.Errorf("%w: device %q not found (unplugged?)", mtp.ErrDisconnected, id)
	}
	defer call(syms.ioObjectRelease, uintptr(svc))
	return openInterface(ctx, svc)
}

type cfUUIDBytes struct {
	lo, hi uint64
}

var interface650UUIDBytes = func() cfUUIDBytes {
	b := []byte{
		0x08, 0x15, 0x1a, 0x89, 0x80, 0x81, 0x40, 0x87,
		0x8f, 0x9e, 0x0a, 0xfe, 0xdf, 0xdb, 0x5d, 0x9f,
	}
	return cfUUIDBytes{
		lo: binary.LittleEndian.Uint64(b[:8]),
		hi: binary.LittleEndian.Uint64(b[8:]),
	}
}()

type queryInterfaceFunc func(self unsafe.Pointer, uuid cfUUIDBytes, ppv *uintptr) uint32
type releaseFunc func(self uintptr) uint32

func methodPtr(obj unsafe.Pointer, slot int) uintptr {
	vtable := *(*unsafe.Pointer)(obj)
	return *(*uintptr)(unsafe.Add(vtable, uintptr(slot)*unsafe.Sizeof(uintptr(0))))
}

func openInterface(ctx context.Context, svc uint32) (mtp.Transport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	userClientUUID := cfUUIDFromString(uuidUserClient)
	plugInUUID := cfUUIDFromString(uuidPlugIn)
	if userClientUUID == 0 || plugInUUID == 0 {
		cfRelease(userClientUUID)
		cfRelease(plugInUUID)
		return nil, errors.New("iokit: failed to create CFUUID constants")
	}
	defer cfRelease(userClientUUID)
	defer cfRelease(plugInUUID)

	var plugIn unsafe.Pointer
	var score int32
	kr := uint32(call(syms.ioCreatePlugInInterface, uintptr(svc), userClientUUID, plugInUUID,
		uintptr(unsafe.Pointer(&plugIn)), uintptr(unsafe.Pointer(&score))))
	runtime.KeepAlive(&plugIn)
	runtime.KeepAlive(&score)
	if kr != kIOReturnSuccess {
		return nil, mapError(kr)
	}
	if plugIn == nil {
		return nil, fmt.Errorf("%w: IOKit returned no interface plug-in", mtp.ErrUnsupported)
	}

	var query queryInterfaceFunc
	purego.RegisterFunc(&query, methodPtr(plugIn, 1))
	var relPlug releaseFunc
	purego.RegisterFunc(&relPlug, methodPtr(plugIn, slotRelease))

	var iface unsafe.Pointer
	hr := query(plugIn, interface650UUIDBytes, (*uintptr)(unsafe.Pointer(&iface)))
	runtime.KeepAlive(&iface)
	relPlug(uintptr(plugIn))
	if hr != 0 {
		return nil, mapError(hr)
	}
	if iface == nil {
		return nil, fmt.Errorf("%w: QueryInterface returned a nil USB interface", mtp.ErrUnsupported)
	}

	t := &transport{iface: iface}
	bindInterfaceMethods(t)

	if kr := t.usbInterfaceOpen(uintptr(t.iface)); kr != kIOReturnSuccess {
		t.release(uintptr(t.iface))
		t.iface = nil
		return nil, mapError(kr)
	}
	if err := t.discoverPipes(); err != nil {
		t.usbInterfaceClose(uintptr(t.iface))
		t.release(uintptr(t.iface))
		t.iface = nil
		return nil, err
	}
	// A crashed previous host can leave response containers queued in the
	// device's IN endpoint. Drain them before starting a new session, then
	// reset both endpoints like libmtp does on open.
	t.drainInput()
	t.clearStall(t.inPipe)
	t.clearStall(t.outPipe)
	return t, nil
}

// transport implements mtp.Transport over an opened IOUSBInterfaceInterface.
type transport struct {
	mu      sync.Mutex
	iface   unsafe.Pointer
	inPipe  uint8
	outPipe uint8
	closed  bool

	usbInterfaceOpen  func(self uintptr) uint32
	usbInterfaceClose func(self uintptr) uint32
	getNumEndpoints   func(self uintptr, n *uint8) uint32
	getPipeProperties func(self uintptr, pipe uint8, dir, number, transferType *uint8, maxPacketSize *uint16, interval *uint8) uint32
	abortPipe         func(self uintptr, pipe uint8) uint32
	readPipeTO        func(self uintptr, pipe uint8, buf unsafe.Pointer, size *uint32, noDataTimeout, completionTimeout uint32) uint32
	writePipeTO       func(self uintptr, pipe uint8, buf unsafe.Pointer, size, noDataTimeout, completionTimeout uint32) uint32
	clearPipeStall    func(self uintptr, pipe uint8) uint32
	release           func(self uintptr) uint32
}

func bindInterfaceMethods(t *transport) {
	purego.RegisterFunc(&t.usbInterfaceOpen, methodPtr(t.iface, slotUSBInterfaceOpen))
	purego.RegisterFunc(&t.usbInterfaceClose, methodPtr(t.iface, slotUSBInterfaceClose))
	purego.RegisterFunc(&t.getNumEndpoints, methodPtr(t.iface, slotGetNumEndpoints))
	purego.RegisterFunc(&t.getPipeProperties, methodPtr(t.iface, slotGetPipeProperties))
	purego.RegisterFunc(&t.abortPipe, methodPtr(t.iface, slotAbortPipe))
	purego.RegisterFunc(&t.readPipeTO, methodPtr(t.iface, slotReadPipeTO))
	purego.RegisterFunc(&t.writePipeTO, methodPtr(t.iface, slotWritePipeTO))
	purego.RegisterFunc(&t.clearPipeStall, methodPtr(t.iface, slotClearPipeStall))
	purego.RegisterFunc(&t.release, methodPtr(t.iface, slotRelease))
}

func (t *transport) discoverPipes() error {
	var n uint8
	if kr := t.getNumEndpoints(uintptr(t.iface), &n); kr != kIOReturnSuccess {
		return mapError(kr)
	}
	for pipe := uint8(1); pipe <= n; pipe++ {
		var dir, number, xfer, interval uint8
		var maxPacket uint16
		kr := t.getPipeProperties(uintptr(t.iface), pipe, &dir, &number, &xfer, &maxPacket, &interval)
		runtime.KeepAlive(&dir)
		runtime.KeepAlive(&number)
		runtime.KeepAlive(&xfer)
		runtime.KeepAlive(&maxPacket)
		runtime.KeepAlive(&interval)
		if kr != kIOReturnSuccess {
			return mapError(kr)
		}
		if xfer != usbTransferBulk {
			continue
		}
		switch dir {
		case usbDirectionIn:
			if t.inPipe == 0 {
				t.inPipe = pipe
			}
		case usbDirectionOut:
			if t.outPipe == 0 {
				t.outPipe = pipe
			}
		}
	}
	if t.inPipe == 0 || t.outPipe == 0 {
		return fmt.Errorf("%w: MTP interface has no bulk IN/OUT pipes", mtp.ErrUnsupported)
	}
	return nil
}

func (t *transport) clearStall(pipe uint8) {
	_ = t.clearPipeStall(uintptr(t.iface), pipe)
}

const (
	defaultNoDataTimeout = 5000  // ms
	defaultCompletionTo  = 60000 // ms
)

func transferTimeouts(ctx context.Context) (noData, completion uint32, err error) {
	noData, completion = defaultNoDataTimeout, defaultCompletionTo
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl)
		if rem <= 0 {
			return 0, 0, fmt.Errorf("%w: %w", mtp.ErrTimeout, context.DeadlineExceeded)
		}
		ms := rem / time.Millisecond
		if ms < 1 {
			ms = 1
		}
		if ms > 0xffffffff {
			ms = 0xffffffff
		}
		if uint32(ms) < completion {
			completion = uint32(ms)
		}
		if uint32(ms) < noData {
			noData = uint32(ms)
		}
	}
	return noData, completion, nil
}

// ioWithAbort calls a synchronous IOKit pipe operation, aborting the pipe if
// ctx is cancelled while the transfer is in flight. The OS thread is pinned
// for the call and the WaitGroup wait: without pinning, macOS's synchronous
// IOKit USB pipe calls sporadically returned kIOReturnAborted when a
// per-transfer watcher goroutine waited on the same goroutine's scheduling.
func (t *transport) ioWithAbort(ctx context.Context, pipe uint8, fn func() uint32) uint32 {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if ctx.Done() == nil {
		return fn()
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			_ = t.abortPipe(uintptr(t.iface), pipe)
		case <-done:
		}
	}()
	kr := fn()
	close(done)
	wg.Wait()
	return kr
}

// drainInput discards any bytes already queued on the bulk IN pipe. It spends
// at most drainTimeout waiting for data that may not exist.
func (t *transport) drainInput() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	buf := make([]byte, 4096)
	for {
		if _, err := t.Read(ctx, buf); err != nil {
			return
		}
	}
}

func (t *transport) Read(ctx context.Context, p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return 0, fmt.Errorf("%w: device is closed", mtp.ErrDisconnected)
	}
	for attempt := 0; ; attempt++ {
		noData, completion, err := transferTimeouts(ctx)
		if err != nil {
			return 0, err
		}
		size := uint32(len(p))
		kr := t.ioWithAbort(ctx, t.inPipe, func() uint32 {
			return t.readPipeTO(uintptr(t.iface), t.inPipe, unsafe.Pointer(&p[0]), &size, noData, completion)
		})
		runtime.KeepAlive(p)
		if kr == kIOReturnSuccess {
			if size == 0 {
				return 0, fmt.Errorf("%w: zero-length bulk read", mtp.ErrDisconnected)
			}
			return int(size), nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil && kr == kIOReturnAborted {
			return 0, ctxErr
		}
		if kr == kIOUSBPipeStalled && attempt == 0 {
			t.clearStall(t.inPipe)
			continue
		}
		return 0, mapError(kr)
	}
}

const bulkChunkSize = 64 << 10

func (t *transport) Write(ctx context.Context, p []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return fmt.Errorf("%w: device is closed", mtp.ErrDisconnected)
	}
	for len(p) > 0 {
		chunk := p
		if len(chunk) > bulkChunkSize {
			chunk = chunk[:bulkChunkSize]
		}
		if err := t.writeChunk(ctx, chunk); err != nil {
			return err
		}
		p = p[len(chunk):]
	}
	return nil
}

func (t *transport) writeChunk(ctx context.Context, p []byte) error {
	for attempt := 0; ; attempt++ {
		noData, completion, err := transferTimeouts(ctx)
		if err != nil {
			return err
		}
		kr := t.ioWithAbort(ctx, t.outPipe, func() uint32 {
			return t.writePipeTO(uintptr(t.iface), t.outPipe, unsafe.Pointer(&p[0]), uint32(len(p)), noData, completion)
		})
		runtime.KeepAlive(p)
		if kr == kIOReturnSuccess {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil && kr == kIOReturnAborted {
			return ctxErr
		}
		if kr == kIOUSBPipeStalled && attempt == 0 {
			t.clearStall(t.outPipe)
			continue
		}
		return mapError(kr)
	}
}

func (t *transport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	if t.iface == nil {
		return nil
	}
	kr := t.usbInterfaceClose(uintptr(t.iface))
	t.release(uintptr(t.iface))
	t.iface = nil
	return mapError(kr)
}
