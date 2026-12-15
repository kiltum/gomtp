// Package gomtp is a small, pure-Go MTP library for talking to MTP devices
// (Android phones, e-readers such as ONYX BOOX) over USB on macOS, Linux and
// Windows, without libmtp, libusb, adb or other external tools.
package gomtp

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/kiltum/gomtp/internal/mtp"
)

// Sentinel errors. Use errors.Is to classify failures.
var (
	ErrNotFound        = mtp.ErrNotFound
	ErrTimeout         = mtp.ErrTimeout
	ErrPermission      = mtp.ErrPermission
	ErrDeviceBusy      = mtp.ErrDeviceBusy
	ErrUnsupported     = mtp.ErrUnsupported
	ErrDisconnected    = mtp.ErrDisconnected
	ErrDirNotEmpty     = mtp.ErrDirNotEmpty
	ErrInvalidArgument = mtp.ErrInvalidArgument
)

// DeviceInfo identifies a connected MTP device.
type DeviceInfo struct {
	ID           string
	VendorID     uint16
	ProductID    uint16
	Manufacturer string
	Product      string
	Serial       string
}

// Storage is a storage area exposed by the device (internal memory, SD card).
type Storage struct {
	ID        uint32
	Name      string
	MaxBytes  uint64
	FreeBytes uint64
}

// Object is a file or directory on the device.
type Object struct {
	Handle    uint32
	Parent    uint32
	StorageID uint32
	Name      string
	IsDir     bool
	Size      int64
	Modified  time.Time
}

// driver is the OS-specific backend behind Device. USB backends implement it
// via the shared pure-Go MTP session; a WPD backend may implement it directly.
type driver interface {
	Close() error
	Storages(ctx context.Context) ([]Storage, error)
	List(ctx context.Context, storageID, parentHandle uint32) ([]Object, error)
	Mkdir(ctx context.Context, storageID, parentHandle uint32, name string) (Object, error)
	Upload(ctx context.Context, storageID, parentHandle uint32, name string, r io.Reader, size int64) (Object, error)
	Download(ctx context.Context, objectHandle uint32, w io.Writer) (int64, error)
	Delete(ctx context.Context, objectHandle uint32) error
}

// Device is an open MTP device.
type Device struct {
	info DeviceInfo

	mu  sync.RWMutex
	drv driver
}

func (d *Device) getDriver() (driver, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.drv == nil {
		return nil, fmt.Errorf("%w: device is closed", ErrDisconnected)
	}
	return d.drv, nil
}

// Enumerate returns connected MTP devices.
func Enumerate(ctx context.Context) ([]DeviceInfo, error) {
	devs, err := platformEnumerate(ctx)
	if err != nil {
		return nil, fmt.Errorf("gomtp: enumerate: %w", err)
	}
	return devs, nil
}

// Open opens the given MTP device and starts an MTP session.
func Open(ctx context.Context, info DeviceInfo) (*Device, error) {
	drv, err := platformOpen(ctx, info)
	if err != nil {
		return nil, fmt.Errorf("gomtp: open %q: %w", info.ID, err)
	}
	return &Device{info: info, drv: drv}, nil
}

// Info returns the DeviceInfo this device was opened with.
func (d *Device) Info() DeviceInfo { return d.info }

// Close closes the MTP session and releases the USB interface. It is safe to
// call more than once.
func (d *Device) Close() error {
	d.mu.Lock()
	drv := d.drv
	d.drv = nil
	d.mu.Unlock()
	if drv == nil {
		return nil
	}
	return drv.Close()
}

// Storages lists the storages exposed by the device.
func (d *Device) Storages(ctx context.Context) ([]Storage, error) {
	drv, err := d.getDriver()
	if err != nil {
		return nil, err
	}
	out, err := drv.Storages(ctx)
	if err != nil {
		return nil, fmt.Errorf("gomtp: storages: %w", err)
	}
	return out, nil
}

// List lists the direct children of parentHandle in the given storage. A
// parentHandle of 0 lists the storage root.
func (d *Device) List(ctx context.Context, storageID, parentHandle uint32) ([]Object, error) {
	drv, err := d.getDriver()
	if err != nil {
		return nil, err
	}
	out, err := drv.List(ctx, storageID, parentHandle)
	if err != nil {
		return nil, fmt.Errorf("gomtp: list: %w", err)
	}
	return out, nil
}

// Mkdir creates a directory directly under parentHandle.
func (d *Device) Mkdir(ctx context.Context, storageID, parentHandle uint32, name string) (Object, error) {
	if err := validateName(name); err != nil {
		return Object{}, err
	}
	drv, err := d.getDriver()
	if err != nil {
		return Object{}, err
	}
	out, err := drv.Mkdir(ctx, storageID, parentHandle, name)
	if err != nil {
		return Object{}, fmt.Errorf("gomtp: mkdir %q: %w", name, err)
	}
	return out, nil
}

// Upload sends r (exactly size bytes) as a new file named name under
// parentHandle. The size must be known up front; MTP requires it.
func (d *Device) Upload(ctx context.Context, storageID, parentHandle uint32, name string, r io.Reader, size int64) (Object, error) {
	if err := validateName(name); err != nil {
		return Object{}, err
	}
	if r == nil {
		return Object{}, fmt.Errorf("%w: nil reader", ErrInvalidArgument)
	}
	if size < 0 {
		return Object{}, fmt.Errorf("%w: negative size %d", ErrInvalidArgument, size)
	}
	drv, err := d.getDriver()
	if err != nil {
		return Object{}, err
	}
	out, err := drv.Upload(ctx, storageID, parentHandle, name, r, size)
	if err != nil {
		return Object{}, fmt.Errorf("gomtp: upload %q: %w", name, err)
	}
	return out, nil
}

// Download writes the contents of objectHandle to w.
func (d *Device) Download(ctx context.Context, objectHandle uint32, w io.Writer) (int64, error) {
	drv, err := d.getDriver()
	if err != nil {
		return 0, err
	}
	n, err := drv.Download(ctx, objectHandle, w)
	if err != nil {
		return n, fmt.Errorf("gomtp: download %d: %w", objectHandle, err)
	}
	return n, nil
}

// Delete removes a file or an empty directory.
func (d *Device) Delete(ctx context.Context, objectHandle uint32) error {
	drv, err := d.getDriver()
	if err != nil {
		return err
	}
	if err := drv.Delete(ctx, objectHandle); err != nil {
		return fmt.Errorf("gomtp: delete %d: %w", objectHandle, err)
	}
	return nil
}
