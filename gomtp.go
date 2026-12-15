package gomtp

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/kiltum/gomtp/internal/mtp"
)

// Errors returned by gomtp. Operations wrap these sentinels with context using
// fmt.Errorf("%w"), so use errors.Is to classify a failure.
var (
	// ErrNotFound reports a missing storage, parent folder, or object handle.
	// On MTP devices it can correspond to InvalidStorageID, InvalidObjectHandle,
	// or InvalidParentObject responses.
	ErrNotFound = mtp.ErrNotFound
	// ErrTimeout reports a USB/device operation that timed out or was aborted
	// (including context deadlines and device TransactionCancelled responses).
	ErrTimeout = mtp.ErrTimeout
	// ErrPermission reports access denied: a read-only/protected object, or no
	// permission to open the USB device (e.g. missing udev rule on Linux).
	ErrPermission = mtp.ErrPermission
	// ErrDeviceBusy reports that another process owns the USB interface or MTP
	// session (for example gvfs-mtp/libmtp on Linux or OpenMTP on macOS), or
	// the device reported DeviceBusy/SessionAlreadyOpen.
	ErrDeviceBusy = mtp.ErrDeviceBusy
	// ErrUnsupported reports an operation or feature the device/backend does
	// not support (for example >4 GiB uploads over USB MTP, or an OS without a
	// backend).
	ErrUnsupported = mtp.ErrUnsupported
	// ErrDisconnected reports a closed device, an unplugged/disconnected USB
	// device, or a session left in an inconsistent state after a transfer error.
	// Close and Open the device again to recover.
	ErrDisconnected = mtp.ErrDisconnected
	// ErrDirNotEmpty reports Delete on a directory that still has children.
	ErrDirNotEmpty = mtp.ErrDirNotEmpty
	// ErrInvalidArgument reports an invalid name, path, nil reader/writer, or
	// negative size passed by the caller.
	ErrInvalidArgument = mtp.ErrInvalidArgument
	// ErrStorageFull reports that the device storage has no free space
	// (MTP StoreFull / disk-full HRESULT).
	ErrStorageFull = mtp.ErrStorageFull
	// ErrAlreadyExists reports Upload of a name that already exists in the
	// destination folder without WithOverwrite, or overwriting a directory.
	ErrAlreadyExists = mtp.ErrAlreadyExists
)

type uploadOptions struct {
	overwrite bool
}

// UploadOption configures Upload and UploadPath. Use WithOverwrite; options are
// applied in order and nil options are ignored.
type UploadOption func(*uploadOptions)

// WithOverwrite makes Upload replace an existing file with the same name
// instead of failing with ErrAlreadyExists. The old file is deleted before the
// new one is sent, so a failed upload leaves the name missing. Existing
// directories are never replaced (ErrAlreadyExists is still returned).
func WithOverwrite() UploadOption {
	return func(o *uploadOptions) { o.overwrite = true }
}

// DeviceInfo identifies a connected MTP device as returned by Enumerate. Pass
// it unchanged to Open.
type DeviceInfo struct {
	// ID is an opaque, backend-specific device identifier (IOKit registry
	// location on macOS, sysfs bus path on Linux, WPD device interface path on
	// Windows). It is only meaningful to Open.
	ID string
	// VendorID and ProductID are the USB vendor/product IDs when available
	// (parsed from WPD device paths on Windows).
	VendorID  uint16
	ProductID uint16
	// Manufacturer, Product and Serial are human-readable USB descriptor
	// strings when available; any of them may be empty on some backends.
	Manufacturer string
	Product      string
	Serial       string
}

// Storage is a storage area exposed by the device (internal memory, SD card).
type Storage struct {
	// ID is the storage identifier to pass to List, Mkdir, Upload and the path
	// helpers. It is stable for the lifetime of a device session.
	ID uint32
	// Name is the storage description/label reported by the device.
	Name string
	// MaxBytes is the total capacity in bytes (0 if unknown).
	MaxBytes uint64
	// FreeBytes is the free space in bytes (0 if unknown).
	FreeBytes uint64
}

// Object is a file or directory on the device.
type Object struct {
	// Handle identifies the object on the open Device for Download, Delete,
	// and use as a parent handle in List/Mkdir/Upload. Handle 0 is never a real
	// object; it is the root sentinel used for parent handles.
	Handle uint32
	// Parent is the parent object's handle, or 0 for objects in the storage
	// root. Device-reported root sentinels (0xFFFFFFFF) are normalized to 0.
	Parent uint32
	// StorageID is the storage this object belongs to.
	StorageID uint32
	// Name is the object's file or directory name (exact device spelling,
	// including spaces and Unicode).
	Name string
	// IsDir is true for folders/associations.
	IsDir bool
	// Size is the object size in bytes (0 for directories or when the device
	// does not report a size).
	Size int64
	// Modified is the device-reported modification time when available; zero
	// if the device did not provide it. Time zones are device-dependent.
	Modified time.Time
}

// driver is the OS-specific backend behind Device. USB backends implement it
// via the shared pure-Go MTP session; a WPD backend may implement it directly.
type driver interface {
	Close() error
	Storages(ctx context.Context) ([]Storage, error)
	List(ctx context.Context, storageID, parentHandle uint32) ([]Object, error)
	Mkdir(ctx context.Context, storageID, parentHandle uint32, name string) (Object, error)
	Upload(ctx context.Context, storageID, parentHandle uint32, name string, r io.Reader, size int64, overwrite bool) (Object, error)
	Download(ctx context.Context, objectHandle uint32, w io.Writer) (int64, error)
	Delete(ctx context.Context, objectHandle uint32) error
}

// Device is an open MTP device.
//
// Operations on one Device are serialized: concurrent callers queue, so a long
// upload or download blocks other calls on the same device until it finishes or
// its context is canceled. Different devices can be used in parallel. Close
// waits for an in-flight operation to finish.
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

// Enumerate returns connected MTP devices. It returns an empty slice (and nil
// error) when no MTP devices are attached. Permission, busy, and backend setup
// errors are wrapped with the appropriate sentinel. Call Open with one of the
// returned DeviceInfo values.
func Enumerate(ctx context.Context) ([]DeviceInfo, error) {
	devs, err := platformEnumerate(ctx)
	if err != nil {
		return nil, fmt.Errorf("gomtp: enumerate: %w", err)
	}
	return devs, nil
}

// Open opens the given MTP device and starts an MTP session. The info value
// should come from Enumerate; ID is used to locate the device again.
//
// Open returns ErrDeviceBusy if another application has claimed the USB
// interface or a stale/other MTP session is active, ErrPermission if the device
// node is not accessible, and ErrDisconnected if the device disappeared.
// Always call Close when done.
func Open(ctx context.Context, info DeviceInfo) (*Device, error) {
	drv, err := platformOpen(ctx, info)
	if err != nil {
		return nil, fmt.Errorf("gomtp: open %q: %w", info.ID, err)
	}
	return &Device{info: info, drv: drv}, nil
}

// Info returns the DeviceInfo this device was opened with.
func (d *Device) Info() DeviceInfo { return d.info }

// Close closes the MTP session and releases the USB interface (or WPD COM
// objects). It is safe to call more than once; calls after Close return
// ErrDisconnected. Close waits for an in-flight operation on the Device to
// finish; cancel that operation's context to abort it.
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

// Storages lists the storages exposed by the device (internal memory, SD card,
// etc.). Use a returned Storage.ID with List, Mkdir, Upload, UploadPath, etc.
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

// List returns the direct children of parentHandle in the given storage. A
// parentHandle of 0 lists the storage root. Each child is returned with its
// Handle, normalized Parent (0 for root children), StorageID, Name, IsDir, Size
// and best-effort Modified time.
//
// List performs one metadata lookup per child on MTP devices, so large folders
// take one round trip per entry. Invalid storage/parent handles return
// ErrNotFound (or a device response error wrapped similarly).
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

// Mkdir creates a directory directly under parentHandle (0 = storage root) with
// the given name and returns the created Object with IsDir set.
//
// Names must be non-empty, must not be "." or "..", and must not contain '/' or
// NUL (ErrInvalidArgument otherwise). Mkdir does not check whether an object
// with the same name already exists; use EnsureDir for idempotent creation.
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
// parentHandle (0 = storage root) and returns the created Object.
//
// The size must be known up front because MTP requires it; it must be
// non-negative. If the reader ends before size bytes, Upload returns an error;
// if it has more than size bytes, the extra bytes are ignored. On USB MTP
// backends objects larger than 4 GiB are rejected with ErrUnsupported.
//
// If a file with the same name already exists, Upload returns ErrAlreadyExists
// unless WithOverwrite is passed. An existing directory is never replaced.
// WithOverwrite deletes the old file before sending the new one, so a failed
// overwrite leaves the name missing.
//
// If reading or writing fails mid-transfer, the partial object is cleaned up
// best-effort and, on USB MTP, the data phase is completed with padding so the
// device returns to command mode. If the transport itself fails, the session
// may become disconnected; close and reopen the device.
func (d *Device) Upload(ctx context.Context, storageID, parentHandle uint32, name string, r io.Reader, size int64, opts ...UploadOption) (Object, error) {
	if err := validateName(name); err != nil {
		return Object{}, err
	}
	if r == nil {
		return Object{}, fmt.Errorf("%w: nil reader", ErrInvalidArgument)
	}
	if size < 0 {
		return Object{}, fmt.Errorf("%w: negative size %d", ErrInvalidArgument, size)
	}
	var cfg uploadOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	drv, err := d.getDriver()
	if err != nil {
		return Object{}, err
	}
	out, err := drv.Upload(ctx, storageID, parentHandle, name, r, size, cfg.overwrite)
	if err != nil {
		return Object{}, fmt.Errorf("gomtp: upload %q: %w", name, err)
	}
	return out, nil
}

// Download writes the contents of objectHandle to w and returns the number of
// bytes written. It returns ErrNotFound for an invalid handle and
// ErrInvalidArgument for a nil writer. If the context is canceled or the writer
// returns an error, Download stops and returns the error along with the bytes
// written so far; the device session may need to be reopened after a mid-stream
// failure.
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

// Delete removes a file or an empty directory. Non-empty directories fail with
// ErrDirNotEmpty (checked before deletion). Missing objects return ErrNotFound.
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
