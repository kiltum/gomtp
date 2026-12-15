//go:build linux

// Package usbfs implements MTP USB device discovery and bulk transport on
// Linux using sysfs enumeration and usbfs ioctls from the standard library.
// No CGO and no external libraries are required.
//
// This is a low-level implementation package; applications should import
// github.com/kiltum/gomtp instead. Enumerate scans /sys/bus/usb/devices for
// interfaces matching the standard still-image/MTP class (6/1/1-2) or an
// interface name containing "MTP" (vendor-specific 255/255/0 devices such as
// ONYX BOOX). Open claims /dev/bus/usb/BBB/DDD, drains stale replies and
// returns a transport using asynchronous bulk URBs with context cancellation
// via USBDEVFS_DISCARDURB. Permission errors map to ErrPermission (install a
// udev rule, see contrib/99-gomtp.rules); interfaces claimed by gvfs-mtp or
// another MTP client map to ErrDeviceBusy.
package usbfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/kiltum/gomtp/internal/mtp"
)

const (
	sysfsUSB = "/sys/bus/usb/devices"

	usbInterfaceClassStillImage = 6
	usbInterfaceSubClass        = 1
	usbInterfaceProtoPTP        = 1
	usbInterfaceProtoMTP        = 2

	usbURBTypeBulk = 3

	// 16 KiB chunks are the conservative limit reported for usbfs bulk
	// transfers; larger Session chunks are split by Transport.Read/Write.
	maxBulkChunk = 16 << 10

	defaultTransferTimeout = 60 * time.Second
	drainTimeout           = 20 * time.Millisecond
)

// Linux ioctl numbers from <linux/usbdevice_fs.h>. They are computed with the
// same _IOC encoding so they do not depend on a cgo header.
const (
	iocNone  = 0
	iocWrite = 1
	iocRead  = 2
	iocWRO   = 3
)

func ioc(dir, typ, nr, size uintptr) uintptr {
	return (dir << 30) | (size << 16) | (typ << 8) | nr
}

var (
	ioctlBulk             = ioc(iocWRO, 'U', 2, unsafe.Sizeof(usbdevfsBulkTransfer{}))
	ioctlSubmitURB        = ioc(iocRead, 'U', 10, unsafe.Sizeof(usbdevfsURB{}))
	ioctlDiscardURB       = ioc(iocNone, 'U', 11, 0)
	ioctlReapURB          = ioc(iocWrite, 'U', 12, unsafe.Sizeof(uintptr(0)))
	ioctlClaimInterface   = ioc(iocRead, 'U', 15, 4)
	ioctlReleaseInterface = ioc(iocRead, 'U', 16, 4)
	ioctlClearHalt        = ioc(iocRead, 'U', 21, 4)
)

// usbdevfsBulkTransfer matches struct usbdevfs_bulktransfer (unused in async
// path but kept for size/ioctl verification).
type usbdevfsBulkTransfer struct {
	ep      uint32
	length  uint32
	timeout uint32
	_       uint32
	data    unsafe.Pointer
}

// usbdevfsURB matches struct usbdevfs_urb on 64-bit Linux (56 bytes header).
type usbdevfsURB struct {
	Type            uint8
	Endpoint        uint8
	_               [2]byte
	Status          int32
	Flags           uint32
	_               uint32
	Buffer          unsafe.Pointer
	BufferLength    int32
	ActualLength    int32
	StartFrame      int32
	NumberOfPackets int32
	ErrorCount      int32
	Signr           uint32
	UserContext     unsafe.Pointer
}

var (
	_ [56 - unsafe.Sizeof(usbdevfsURB{})]byte
	_ [unsafe.Sizeof(usbdevfsURB{}) - 56]byte
)

// Device describes an MTP-capable USB interface found via sysfs. It is
// converted to gomtp.DeviceInfo by the root package.
type Device struct {
	// ID is an opaque sysfs device path identifier ("usbfs:<sysname>") used
	// with Open.
	ID string
	// VendorID/ProductID are the USB vendor and product IDs.
	VendorID  uint16
	ProductID uint16
	// Manufacturer/Product/Serial are read from sysfs (may be empty).
	Manufacturer string
	Product      string
	Serial       string
}

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readUint(path string, base int, bits int) (uint64, bool) {
	s := readTrim(path)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, base, bits)
	if err != nil {
		return 0, false
	}
	return v, true
}

func isMTPInterface(dir string) bool {
	class, okClass := readUint(filepath.Join(dir, "bInterfaceClass"), 16, 8)
	sub, okSub := readUint(filepath.Join(dir, "bInterfaceSubClass"), 16, 8)
	proto, okProto := readUint(filepath.Join(dir, "bInterfaceProtocol"), 16, 8)
	if okClass && okSub && okProto && class == usbInterfaceClassStillImage && sub == usbInterfaceSubClass &&
		(proto == usbInterfaceProtoPTP || proto == usbInterfaceProtoMTP) {
		return true
	}
	// ONYX BOOX and some Android builds expose MTP as a vendor-specific
	// interface (class 255) whose interface string is "MTP".
	name := readTrim(filepath.Join(dir, "interface"))
	return strings.Contains(strings.ToUpper(name), "MTP")
}

func findMTPInterface(deviceDir string) (string, bool) {
	entries, err := os.ReadDir(deviceDir)
	if err != nil {
		return "", false
	}
	for _, e := range entries {
		dir := filepath.Join(deviceDir, e.Name())
		if _, err := os.Stat(filepath.Join(dir, "bInterfaceClass")); err != nil {
			continue
		}
		if isMTPInterface(dir) {
			return dir, true
		}
	}
	return "", false
}

// Enumerate scans /sys/bus/usb/devices for USB interfaces matching the MTP/PTP
// class (6/1/1-2) or an interface string containing "MTP". It returns an empty
// slice with nil error if none are attached and checks context cancellation
// between devices.
func Enumerate(ctx context.Context) ([]Device, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(sysfsUSB)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("usbfs: scan sysfs: %w", err)
	}
	seen := make(map[string]bool)
	var out []Device
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		devDir := filepath.Join(sysfsUSB, e.Name())
		vendor, okV := readUint(filepath.Join(devDir, "idVendor"), 16, 16)
		if !okV {
			continue
		}
		if _, ok := findMTPInterface(devDir); !ok {
			continue
		}
		id := "usbfs:" + e.Name()
		if seen[id] {
			continue
		}
		seen[id] = true
		product, _ := readUint(filepath.Join(devDir, "idProduct"), 16, 16)
		out = append(out, Device{
			ID:           id,
			VendorID:     uint16(vendor),
			ProductID:    uint16(product),
			Manufacturer: readTrim(filepath.Join(devDir, "manufacturer")),
			Product:      readTrim(filepath.Join(devDir, "product")),
			Serial:       readTrim(filepath.Join(devDir, "serial")),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func ioctl(fd int, req uintptr, arg uintptr) syscall.Errno {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, arg)
	return errno
}

func mapErrno(err syscall.Errno) error {
	switch err {
	case 0:
		return nil
	case syscall.EACCES, syscall.EPERM:
		return fmt.Errorf("%w: cannot access USB device (install a udev rule or check /dev/bus/usb permissions)", mtp.ErrPermission)
	case syscall.EBUSY:
		return fmt.Errorf("%w: USB interface is claimed by another process (close gvfs-mtp/libmtp/OpenMTP or other MTP clients)", mtp.ErrDeviceBusy)
	case syscall.ENODEV, syscall.ENOENT, syscall.ESHUTDOWN, syscall.ENXIO, syscall.EBADF:
		return fmt.Errorf("%w: USB device is not available (unplugged?)", mtp.ErrDisconnected)
	case syscall.ETIMEDOUT:
		return fmt.Errorf("%w: USB transfer timed out", mtp.ErrTimeout)
	default:
		return fmt.Errorf("usbfs: %v", err)
	}
}

var errStalled = errors.New("usbfs: endpoint stalled")

func mapStatus(status int32) error {
	if status == 0 {
		return nil
	}
	eno := syscall.Errno(-status)
	if eno == syscall.EPIPE {
		return errStalled
	}
	if eno == syscall.ETIMEDOUT {
		return fmt.Errorf("%w: USB transfer timed out", mtp.ErrTimeout)
	}
	return mapErrno(eno)
}

type transport struct {
	mu     sync.Mutex
	fd     int
	iface  uint32
	inEp   uint8
	outEp  uint8
	closed bool
}

func readEndpoints(ifaceDir string) (inEp, outEp uint8, err error) {
	entries, err := os.ReadDir(ifaceDir)
	if err != nil {
		return 0, 0, fmt.Errorf("usbfs: read endpoints: %w", err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "ep_") {
			continue
		}
		epDir := filepath.Join(ifaceDir, e.Name())
		if !strings.EqualFold(readTrim(filepath.Join(epDir, "type")), "Bulk") {
			continue
		}
		dir := strings.ToLower(readTrim(filepath.Join(epDir, "direction")))
		addr, ok := readUint(filepath.Join(epDir, "bEndpointAddress"), 16, 8)
		if !ok || addr == 0 {
			continue
		}
		switch dir {
		case "in":
			if inEp == 0 {
				inEp = uint8(addr)
			}
		case "out":
			if outEp == 0 {
				outEp = uint8(addr)
			}
		}
	}
	if inEp == 0 || outEp == 0 {
		return 0, 0, fmt.Errorf("%w: MTP interface has no bulk IN/OUT endpoints", mtp.ErrUnsupported)
	}
	return inEp, outEp, nil
}

// Open claims the MTP interface of the device with the given ID (from
// Enumerate), discovers its bulk IN/OUT endpoints, drains stale IN replies from
// a crashed host, resets endpoint halts, and returns a transport with
// context-aware asynchronous bulk URBs. Errors wrap the gomtp sentinels:
// EACCES/EPERM -> ErrPermission (udev rule hint), EBUSY -> ErrDeviceBusy
// (gvfs-mtp/libmtp conflict hint), missing/unplugged devices ->
// ErrDisconnected, timeouts -> ErrTimeout. The returned transport must be
// closed by the caller.
func Open(ctx context.Context, id string) (mtp.Transport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sysname := strings.TrimPrefix(id, "usbfs:")
	if sysname == "" || sysname == id || strings.ContainsAny(sysname, "/\\") || sysname == "." || sysname == ".." {
		return nil, fmt.Errorf("%w: invalid USB device ID %q", mtp.ErrInvalidArgument, id)
	}
	devDir := filepath.Join(sysfsUSB, sysname)
	if _, err := os.Stat(filepath.Join(devDir, "idVendor")); err != nil {
		return nil, fmt.Errorf("%w: device %q not found (unplugged?)", mtp.ErrDisconnected, id)
	}
	ifaceDir, ok := findMTPInterface(devDir)
	if !ok {
		return nil, fmt.Errorf("%w: device %q no longer exposes an MTP interface", mtp.ErrDisconnected, id)
	}
	bus, okB := readUint(filepath.Join(devDir, "busnum"), 10, 16)
	dev, okD := readUint(filepath.Join(devDir, "devnum"), 10, 16)
	if !okB || !okD {
		return nil, fmt.Errorf("%w: cannot read USB bus/device numbers", mtp.ErrDisconnected)
	}
	ifaceNum, okI := readUint(filepath.Join(ifaceDir, "bInterfaceNumber"), 16, 8)
	if !okI {
		ifaceNum, okI = readUint(filepath.Join(ifaceDir, "bInterfaceNumber"), 10, 8)
	}
	if !okI {
		return nil, fmt.Errorf("usbfs: cannot read interface number for %q", id)
	}
	inEp, outEp, err := readEndpoints(ifaceDir)
	if err != nil {
		return nil, err
	}
	devPath := fmt.Sprintf("/dev/bus/usb/%03d/%03d", bus, dev)
	fd, err := syscall.Open(devPath, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		var eno syscall.Errno
		if errors.As(err, &eno) {
			return nil, mapErrno(eno)
		}
		return nil, fmt.Errorf("usbfs: open %s: %w", devPath, err)
	}
	ifnum := uint32(ifaceNum)
	if eno := ioctl(fd, ioctlClaimInterface, uintptr(unsafe.Pointer(&ifnum))); eno != 0 {
		runtime.KeepAlive(&ifnum)
		_ = syscall.Close(fd)
		return nil, mapErrno(eno)
	}
	t := &transport{fd: fd, iface: ifnum, inEp: inEp, outEp: outEp}
	// Start from clean endpoints, drain stale replies from a crashed host and
	// clear the halt/data-toggle state again after the drain timeout.
	t.clearHalt(inEp)
	t.clearHalt(outEp)
	t.drainInput()
	t.clearHalt(inEp)
	t.clearHalt(outEp)
	return t, nil
}

func (t *transport) clearHalt(ep uint8) {
	v := uint32(ep)
	_ = ioctl(t.fd, ioctlClearHalt, uintptr(unsafe.Pointer(&v)))
	runtime.KeepAlive(&v)
}

func (t *transport) drainInput() {
	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	buf := make([]byte, 4096)
	for {
		if _, err := t.Read(ctx, buf); err != nil {
			return
		}
	}
}

func transferTimeout(ctx context.Context) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	timeout := defaultTransferTimeout
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl)
		if rem <= 0 {
			return 0, fmt.Errorf("%w: %w", mtp.ErrTimeout, context.DeadlineExceeded)
		}
		if rem < timeout {
			timeout = rem
		}
	}
	return timeout, nil
}

// transfer submits one bulk URB and waits for completion. It supports context
// cancellation and timeouts by discarding the URB from a watcher goroutine.
func (t *transport) transfer(ctx context.Context, ep uint8, buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	timeout, err := transferTimeout(ctx)
	if err != nil {
		return 0, err
	}
	urb := &usbdevfsURB{
		Type:         usbURBTypeBulk,
		Endpoint:     ep,
		Buffer:       unsafe.Pointer(&buf[0]),
		BufferLength: int32(len(buf)),
	}
	if eno := ioctl(t.fd, ioctlSubmitURB, uintptr(unsafe.Pointer(urb))); eno != 0 {
		return 0, mapErrno(eno)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	done := make(chan struct{})
	watchDone := make(chan struct{})
	var completed atomic.Bool
	var timedOut atomic.Bool
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
		case <-timer.C:
			timedOut.Store(true)
		case <-done:
			return
		}
		if completed.Load() {
			return
		}
		_ = ioctl(t.fd, ioctlDiscardURB, uintptr(unsafe.Pointer(urb)))
	}()

	var reaped unsafe.Pointer
	var eno syscall.Errno
	for {
		reaped = nil
		eno = ioctl(t.fd, ioctlReapURB, uintptr(unsafe.Pointer(&reaped)))
		if eno == syscall.EINTR {
			continue
		}
		break
	}
	completed.Store(true)
	close(done)
	<-watchDone
	runtime.KeepAlive(buf)
	runtime.KeepAlive(urb)

	if eno != 0 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		if timedOut.Load() {
			return 0, fmt.Errorf("%w: USB transfer timed out", mtp.ErrTimeout)
		}
		return 0, mapErrno(eno)
	}
	if reaped != unsafe.Pointer(urb) {
		return 0, fmt.Errorf("usbfs: reaped an unexpected URB")
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	if timedOut.Load() {
		return 0, fmt.Errorf("%w: USB transfer timed out", mtp.ErrTimeout)
	}
	if urb.Status != 0 {
		return 0, mapStatus(urb.Status)
	}
	n := int(urb.ActualLength)
	if n < 0 || n > len(buf) {
		return 0, fmt.Errorf("usbfs: invalid transfer length %d", n)
	}
	return n, nil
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
	if len(p) > maxBulkChunk {
		p = p[:maxBulkChunk]
	}
	for attempt := 0; ; attempt++ {
		n, err := t.transfer(ctx, t.inEp, p)
		if errors.Is(err, errStalled) && attempt == 0 {
			t.clearHalt(t.inEp)
			continue
		}
		if err != nil {
			if errors.Is(err, errStalled) {
				return 0, fmt.Errorf("%w: USB endpoint stalled", mtp.ErrDisconnected)
			}
			return 0, err
		}
		return n, nil
	}
}

func (t *transport) Write(ctx context.Context, p []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return fmt.Errorf("%w: device is closed", mtp.ErrDisconnected)
	}
	for len(p) > 0 {
		chunk := p
		if len(chunk) > maxBulkChunk {
			chunk = chunk[:maxBulkChunk]
		}
		for attempt := 0; ; attempt++ {
			n, err := t.transfer(ctx, t.outEp, chunk)
			if errors.Is(err, errStalled) && attempt == 0 {
				t.clearHalt(t.outEp)
				continue
			}
			if err != nil {
				if errors.Is(err, errStalled) {
					return fmt.Errorf("%w: USB endpoint stalled", mtp.ErrDisconnected)
				}
				return err
			}
			if n != len(chunk) {
				return fmt.Errorf("usbfs: short bulk write %d/%d", n, len(chunk))
			}
			break
		}
		p = p[len(chunk):]
	}
	return nil
}

func (t *transport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	ifnum := t.iface
	eno := ioctl(t.fd, ioctlReleaseInterface, uintptr(unsafe.Pointer(&ifnum)))
	runtime.KeepAlive(&ifnum)
	closeErr := syscall.Close(t.fd)
	if eno != 0 && eno != syscall.EINVAL && eno != syscall.ENODEV && eno != syscall.EBADF {
		return mapErrno(eno)
	}
	if closeErr != nil {
		return closeErr
	}
	return nil
}
