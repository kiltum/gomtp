# gomtp

[![Go Reference](https://pkg.go.dev/badge/github.com/kiltum/gomtp.svg)](https://pkg.go.dev/github.com/kiltum/gomtp)

A small, pure-Go MTP library and CLI for transferring files to MTP devices
(Android phones, ONYX BOOX e-readers, etc.) without libmtp, libusb, adb,
OpenMTP or Android File Transfer.

The public API is OS-independent. The MTP/PTP state machine lives in
`internal/mtp` and talks to a small bulk-transport interface; platform
backends provide device discovery and USB bulk I/O. No CGO is used.

## Status

| Platform | Backend | State |
|---|---|---|
| macOS | IOKit + CoreFoundation via `purego` (no CGO) | Implemented; hardware-tested on ONYX BOOX (SDM636-MTP) and HONOR VER-N49 (Android), macOS arm64 |
| Linux | sysfs + usbfs ioctls, async URBs (pure Go, no CGO) | Implemented; hardware-tested on ONYX BOOX (SDM636-MTP), Arch Linux x86_64 |
| Windows | Windows Portable Devices (WPD) COM via pure-Go syscall vtables (no CGO) | Implemented; hardware-tested on ONYX BOOX (SDM636-MTP), Windows 11 Pro |

See [ROADMAP.md](ROADMAP.md) for details.

## Example: send a file to a Boox

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/kiltum/gomtp"
)

func main() {
	ctx := context.Background()

	devs, err := gomtp.Enumerate(ctx)
	if err != nil || len(devs) == 0 {
		log.Fatalf("no MTP device: %v", err)
	}

	dev, err := gomtp.Open(ctx, devs[0])
	if err != nil {
		log.Fatal(err)
	}
	defer dev.Close()

	storages, err := dev.Storages(ctx)
	if err != nil {
		log.Fatal(err)
	}
	if len(storages) == 0 {
		log.Fatal("device has no storages")
	}

	// Creates "Books" if it does not exist yet.
	dir, err := dev.EnsureDir(ctx, storages[0].ID, "Books")
	if err != nil {
		log.Fatal(err)
	}

	f, err := os.Open("book.fb2")
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		log.Fatal(err)
	}

	obj, err := dev.Upload(ctx, storages[0].ID, dir.Handle, "book.fb2", f, st.Size())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("uploaded %q as handle %d\n", obj.Name, obj.Handle)
}
```

`UploadPath` combines directory creation and upload:

```go
obj, err := dev.UploadPath(ctx, storages[0].ID, "Books/book.fb2", "./book.fb2")
```

## API overview

```go
type DeviceInfo struct { ID string; VendorID, ProductID uint16; Manufacturer, Product, Serial string }
type Storage    struct { ID uint32; Name string; MaxBytes, FreeBytes uint64 }
type Object     struct { Handle, Parent, StorageID uint32; Name string; IsDir bool; Size int64; Modified time.Time }

func Enumerate(ctx context.Context) ([]DeviceInfo, error)
func Open(ctx context.Context, info DeviceInfo) (*Device, error)

func (d *Device) Close() error
func (d *Device) Storages(ctx context.Context) ([]Storage, error)
func (d *Device) List(ctx context.Context, storageID, parentHandle uint32) ([]Object, error)
func (d *Device) Mkdir(ctx context.Context, storageID, parentHandle uint32, name string) (Object, error)
func (d *Device) Upload(ctx context.Context, storageID, parentHandle uint32, name string, r io.Reader, size int64, opts ...UploadOption) (Object, error)
func (d *Device) Download(ctx context.Context, objectHandle uint32, w io.Writer) (int64, error)
func (d *Device) Delete(ctx context.Context, objectHandle uint32) error

func (d *Device) ResolvePath(ctx context.Context, storageID uint32, path string) (Object, error)
func (d *Device) EnsureDir(ctx context.Context, storageID uint32, path string) (Object, error)
func (d *Device) UploadPath(ctx context.Context, storageID uint32, remotePath, localPath string, opts ...UploadOption) (Object, error)
func (d *Device) DownloadPath(ctx context.Context, objectHandle uint32, localPath string) error
```

Errors are sentinel values usable with `errors.Is`:
`ErrNotFound`, `ErrTimeout`, `ErrPermission`, `ErrDeviceBusy`, `ErrUnsupported`,
`ErrDisconnected`, `ErrDirNotEmpty`, `ErrInvalidArgument`, `ErrStorageFull`,
`ErrAlreadyExists`.

Notes:
- `Upload` requires the size up front (MTP `SendObjectInfo` needs it). Unknown
  sizes and files over 4 GiB are not supported yet (`ErrUnsupported`).
- Uploading a name that already exists returns `ErrAlreadyExists`. Pass
  `gomtp.WithOverwrite()` (also accepted by `UploadPath`) to replace an
  existing file; the old file is deleted before the new one is sent, so a
  failed upload leaves the name missing. Existing directories are never
  replaced.
- `Delete` refuses to delete a non-empty directory (`ErrDirNotEmpty`).
- `DownloadPath` creates missing parent directories, writes through a temporary
  file and renames on success.
- A `Device` is safe for concurrent use: its operations are serialized, so a
  long upload/download blocks other calls on the same device until it finishes
  or its context is canceled. Different devices can be used in parallel.
  `Close` waits for an in-flight operation. Path helpers (`EnsureDir`,
  `UploadPath`, etc.) are multiple operations and can race with concurrent
  modifications of the same folders.
- If an upload fails mid-transfer, the partial object is cleaned up and the
  session is recovered (reopened if the USB data phase was interrupted).
- Only one MTP session per device is allowed by the protocol. Close other MTP
  clients (Finder/OpenMTP/`gvfs-mtp`) before opening the device.
- Requires Go 1.25+ (via `purego v0.11.3`).

## CLI

```bash
go install github.com/kiltum/gomtp/cmd/gomtp@latest

gomtp devices
gomtp storages [--device 0]
gomtp ls --parent 0                       # uses the first storage
gomtp mkdir --parent 0 --name Books
gomtp put --parent <BooksHandle> ./book.fb2
gomtp put --parent <BooksHandle> --overwrite ./book.fb2
gomtp get --handle <objectHandle> ./out.fb2
gomtp rm --handle <objectHandle>
# --storage <ID> (from 'gomtp storages') selects a specific storage.
```

The CLI prints hints for busy devices, permission errors, timeouts and
disconnects. On the Boox, set USB mode to **File Transfer** and unlock the
screen.

## Testing

```bash
# Unit tests with a fake transport (no hardware needed)
go test ./...

# Cross-compile checks
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...

# Read-only smoke test against attached hardware
GOMTP_HW_TEST=1 go test -tags gomtp_hw -run TestHardwareSmoke -v .
```

### macOS notes

- The macOS backend uses IOKit's `IOUSBInterfaceInterface` user client via
  `purego.RegisterFunc`/`purego.SyscallN`. No Xcode/CGO is needed at build or
  run time (only the system frameworks).
- If another application (Finder, Image Capture, OpenMTP, etc.) has claimed the
  MTP interface, opening fails with `ErrDeviceBusy` explaining the conflict.
- Both the ONYX BOOX and HONOR Android phone advertise their MTP interface as
  vendor-specific class `255/255/0` with the interface string `"MTP"` instead
  of standard class `6/1/1`; the backend accepts both.
- MTP root is sent as parent handle `0xFFFFFFFF` on the wire (the public API
  keeps `0` for root). On the Boox, `GetObjectHandles(parent=0)` returns *all*
  objects in the storage, while `0xFFFFFFFF` returns root children, and
  `SendObjectInfo` rejects parent `0`.
- Hardware acceptance is recorded in ROADMAP.md (ONYX BOOX SDM636-MTP and
  HONOR VER-N49 Android, single internal storage each, 2026-12-15).
- Not yet verified on hardware: multi-storage devices (SD card), files larger
  than 4 MiB, and device-UI visibility of uploaded files.

### Windows notes

- The Windows backend implements the public driver directly on top of Windows
  Portable Devices (WPD) COM interfaces, using pure-Go `syscall` vtable calls
  (`PortableDeviceManager`, `IPortableDevice`, `IPortableDeviceContent`,
  `IPortableDeviceProperties`, `IPortableDeviceResources`, `IStream`). No CGO,
  no go-ole, and no external tools are required. All COM calls run on one
  locked OS thread in MTA.
- WPD exposes MTP object IDs rather than numeric handles; on tested Android
  MTP devices these are `o<hex>` / `s<hex>`. The backend maps those to the
  public `uint32` handles/storage IDs (with synthetic handles for opaque IDs),
  so handles from `ls`/`mkdir`/`put` remain usable across CLI invocations.
- Enumeration uses `IPortableDeviceManager::GetDevices` and falls back to the
  `HKLM\SOFTWARE\Microsoft\Windows Portable Devices\Devices` registry key if
  the Portable Device Enumerator service (`WPDBusEnum`) did not enumerate a
  device that was attached before the service started. Keep `WPDBusEnum`
  enabled (`Set-Service WPDBusEnum -StartupType Automatic; Start-Service
  WPDBusEnum`).
- Folder creation uses `CreateObjectWithPropertiesOnly` (folder content type /
  association format); uploads use `CreateObjectWithPropertiesAndData` +
  `IStream::Write/Commit` and resolve the created object ID by listing the
  parent; downloads use `IPortableDeviceResources::GetStream` + `IStream::Read`.
- Hardware acceptance on Windows 11 Pro x64 with ONYX BOOX is recorded in
  ROADMAP.md (2026-12-15): devices, storages, ls, mkdir, put/get/rm, Cyrillic
  names, overwrite, failed-upload cleanup, 4 MiB SHA-256 match, and
  `GOMTP_HW_TEST=1 go test -tags gomtp_hw -run TestHardware -v .`.

### Linux notes

- No CGO, libusb or libmtp is required: the backend scans
  `/sys/bus/usb/devices`, claims the interface via `/dev/bus/usb/...` usbfs
  ioctls, and runs asynchronous bulk URBs with context cancellation via
  `USBDEVFS_DISCARDURB`. It matches standard `6/1/1-2` interfaces and
  vendor-specific interfaces whose interface string contains `"MTP"` (as used
  by the Boox and some Android phones).
- Non-root access needs a udev rule (or the logind `uaccess` ACL on an active
  desktop seat). See [`contrib/99-gomtp.rules`](contrib/99-gomtp.rules); adjust
  `idVendor`/`idProduct` from `lsusb`, install it in
  `/etc/udev/rules.d/99-gomtp.rules`, then reload with
  `sudo udevadm control --reload-rules && sudo udevadm trigger`. Add your user
  to the rule's group (e.g. `plugdev`) for headless/SSH use and reconnect.
- If another process (typically `gvfsd-mtp`/`gvfs-mtp`, libmtp, OpenMTP) has
  claimed the interface, opening fails with `ErrDeviceBusy`; without device
  permission it fails with `ErrPermission` and a udev hint.
- Hardware acceptance on Arch Linux with ONYX BOOX is recorded in ROADMAP.md
  (2026-12-15): enumeration, stores/list, Cyrillic names, mkdir/put/get/rm,
  overwrite, failed-upload cleanup, 4 MiB SHA-256 round-trip, and
  `GOMTP_HW_TEST=1 go test -tags gomtp_hw -run TestHardware -v .`.

## License

MIT. See [LICENSE](LICENSE).
