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
| Windows | Windows Portable Devices (WPD) COM via pure-Go syscall vtables (no CGO) | Implemented; hardware-tested on ONYX BOOX (SDM636-MTP) and HONOR VER-N49 (Android), Windows 11 Pro |

See [ROADMAP.md](ROADMAP.md) for details.

## Platform requirements

`gomtp` is pure Go (requires Go 1.25+) and never shells out to libmtp, libusb,
adb, OpenMTP, Android File Transfer or other external tools. Runtime needs per
platform:

### macOS

- Nothing to install: the backend uses the system IOKit/CoreFoundation
  frameworks via `purego` (no CGO, no Homebrew packages).
- Unlock the device and choose USB mode **File Transfer**.
- Close other MTP clients (Finder/Image Capture, OpenMTP, Android File
  Transfer). If another process owns the USB interface, `Open` returns
  `ErrDeviceBusy`; no permission grants are needed.

### Linux

- No external libraries/CGO needed; only device permissions for non-root use.
- Install a udev rule (adjust `idVendor`/`idProduct` from `lsusb`):
  `contrib/99-gomtp.rules` → `/etc/udev/rules.d/99-gomtp.rules`, then
  `sudo udevadm control --reload-rules && sudo udevadm trigger`.
  On a local desktop seat `TAG+="uaccess"` is usually enough; for headless/SSH
  use append `MODE="0660", GROUP="<your group>"`, add your user to that group,
  and start a new login session.
- If another process (typically `gvfsd-mtp`/`gvfs-mtp`, libmtp, OpenMTP) has
  claimed the interface, `Open` returns `ErrDeviceBusy`; without permission on
  `/dev/bus/usb/...` it returns `ErrPermission` with a udev hint.

### Windows

- Windows 10/11 with the built-in MTP/WPD driver: the unlocked device in USB
  **File Transfer** mode appears as a Portable Device (WPD class, `WUDFWpdMtp`
  driver). No Android File Transfer, OpenMTP, libusb or admin rights are
  needed to use the library.
- Make sure the **Portable Device Enumerator Service (`WPDBusEnum`)** is
  running (it may be stopped/manual on some installs). In an elevated
  PowerShell:
  ```powershell
  Set-Service WPDBusEnum -StartupType Automatic
  Start-Service WPDBusEnum
  ```
  The backend also enumerates present WPD device interfaces via PnP
  (`CM_Get_Device_Interface_List`), so attached devices are found even if the
  service missed them, but `WPDBusEnum` is the normal Windows portable-device
  plumbing and should be enabled.
- WPD COM is called from Go via `syscall` vtables on one locked OS thread in
  MTA; no COM registration or extra runtime components are required.

## Installation

```bash
go get github.com/kiltum/gomtp@latest
# CLI:
go install github.com/kiltum/gomtp/cmd/gomtp@latest
```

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

| Sentinel | Meaning / typical cause |
|---|---|
| `ErrNotFound` | Missing storage, parent folder, or object handle (`InvalidObjectHandle`, `InvalidParentObject`, etc.). |
| `ErrAlreadyExists` | `Upload`/`UploadPath` found an existing name without `WithOverwrite`, or the name is an existing directory. |
| `ErrDirNotEmpty` | `Delete` called on a directory that still has children. |
| `ErrStorageFull` | Device storage is full (`StoreFull` / disk-full HRESULT). |
| `ErrPermission` | Protected/read-only object, or no permission to open the USB device (e.g. Linux udev rule missing). |
| `ErrDeviceBusy` | Another process owns the USB interface/session (`gvfs-mtp`, libmtp, OpenMTP, Finder/Image Capture), or device reported `DeviceBusy`/`SessionAlreadyOpen`. |
| `ErrTimeout` | USB/device operation timed out, context deadline elapsed, or device reported `TransactionCancelled`. |
| `ErrDisconnected` | Device closed/unplugged, or the session became inconsistent after a mid-stream error — call `Close` and `Open` again. |
| `ErrUnsupported` | Operation/feature not supported by the device/backend (e.g. >4 GiB upload over USB MTP, or an OS without a backend). |
| `ErrInvalidArgument` | Invalid name (`""`, `.`, `..`, `/`, NUL), invalid path, nil reader/writer, or negative size. |

### Optional behavior details

- **Handles and paths:** `Storage.ID` comes from `Storages`; object handles come
  from `List`, `Mkdir`, `Upload`. Parent handle `0` means the storage root
  (device-reported `0xFFFFFFFF` parents are normalized to `0`). Remote paths in
  the path helpers are slash-separated, matched exactly (case-sensitive),
  ignore empty/`.` components, and reject `..`. Handles are valid for the open
  device/session and should be closed when done.
- **Upload size and limits:** `Upload` requires the exact size up front because
  MTP `SendObjectInfo` needs it; `size < 0` is `ErrInvalidArgument`. Reading
  fewer bytes fails; extra bytes beyond `size` are ignored. USB MTP backends
  reject objects over 4 GiB (`ErrUnsupported`); Windows WPD streams size as
  64-bit. If reading fails mid-transfer, the partial object is cleaned up
  (USB MTP pads the declared data phase with zeros so the device returns to
  command mode). If the transport itself fails, the session may be disconnected.
- **Overwrite policy:** default `ErrAlreadyExists`; pass `gomtp.WithOverwrite()`
  to `Upload` or `UploadPath` to replace an existing *file*. The old file is
  deleted first, so a failed overwrite leaves the name missing. Existing
  directories are never replaced.
- **Download:** `Download(ctx, handle, w)` streams into any `io.Writer` and
  returns bytes written. `DownloadPath` creates missing parent directories,
  writes to a temp file in the target directory with mode `0644`, and renames
  atomically on success (leaving an existing target untouched on failure).
- **Delete:** `Delete` rejects non-empty directories with `ErrDirNotEmpty`
  before asking the device to delete; only empty directories can be removed.
- **Path helpers:** `ResolvePath` finds an existing object (or root for an empty
  path); `EnsureDir` creates/reuses directory components sequentially;
  `UploadPath` combines `EnsureDir` + `Upload` with upload options; helpers are
  not atomic against concurrent changes to the same folders.
- **Concurrency and cancellation:** a `Device` is safe for concurrent use; its
  operations are serialized, so a long upload/download blocks other calls on the
  same device until it completes or its context is canceled. Different devices
  run in parallel. `Close` waits for an in-flight operation; cancel its context
  to abort. After a transport error the session can be marked disconnected;
  close and reopen the device.
- **MTP session exclusivity:** only one MTP client per device. Close other MTP
  clients (Finder/Image Capture/OpenMTP on macOS, `gvfs-mtp`/libmtp on Linux)
  before opening; otherwise `Open` returns `ErrDeviceBusy`.
- **Platform setup:** see [Platform requirements](#platform-requirements) for
  macOS, Linux udev, and Windows `WPDBusEnum`.
- **Go version:** requires Go 1.25+ (via `purego v0.11.3` for the macOS backend).

### Godoc examples

The package documentation on [pkg.go.dev](https://pkg.go.dev/github.com/kiltum/gomtp)
includes compile-checked examples (`Example`, `ExampleWithOverwrite`) and full
comments on every exported type, field, function, error sentinel and method.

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

Commands and flags:
- `devices` — list connected MTP devices with index, ID, vendor:product, manufacturer/product/serial.
- `storages [--device N]` — list storage IDs, names, free/max bytes.
- `ls [--device N] [--storage ID] [--parent HANDLE]` — list direct children; `--storage` defaults to the first storage; `--parent 0` is the storage root.
- `mkdir [--device N] [--storage ID] [--parent HANDLE] --name NAME` — create a directory (use `0`/root or a handle from `ls`).
- `put [--device N] [--storage ID] [--parent HANDLE] [--name REMOTE] [--overwrite] FILE` — upload a local file; default remote name is the local base name.
- `get [--device N] --handle HANDLE OUTFILE` — download an object atomically to a local path.
- `rm [--device N] --handle HANDLE` — delete a file or empty directory.

Flags must appear before positional arguments (standard Go `flag` behavior).
The CLI prints hints for busy devices, permission errors, missing udev rules,
timeouts, full storage, existing names and disconnects. On the device, set USB
mode to **File Transfer** and unlock the screen. On Windows, handles printed by
one command (`mkdir`/`ls`/`put`) remain usable by later CLI commands because
MTP object IDs are preserved.

### Troubleshooting

| Symptom | Fix |
|---|---|
| `no MTP devices found` | Unlock the device and choose **File Transfer**; check cable/USB mode; on Linux check `lsusb`. |
| `device busy` on macOS/Linux | Close Finder/Image Capture, OpenMTP, Android File Transfer, `gvfs-mtp`/libmtp or any other MTP client. |
| `permission denied` on Linux | Install `contrib/99-gomtp.rules` (adjust vendor/product), reload udev, ensure your user has access to `/dev/bus/usb/...`. |
| Windows `GetDevices` finds nothing | Start/enable `WPDBusEnum` (see Platform requirements); PnP present-interface fallback still finds attached WPD devices. |
| `already exists` on upload | Pick a different name or pass `--overwrite` / `gomtp.WithOverwrite()`. |
| `timeout` / `disconnected` | Wake/unlock device, check cable; close and reopen after a transport error. Data already written may need re-download/re-upload. |

## Testing

```bash
# Unit tests with a fake transport (no hardware needed)
go test ./...

# Cross-compile checks
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...

# Full hardware acceptance (attached device; creates and cleans temp dirs)
GOMTP_HW_TEST=1 go test -tags gomtp_hw -run TestHardware -v .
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
  than 32 MiB, and device-UI visibility of uploaded files.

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
- Enumeration uses `IPortableDeviceManager::GetDevices` and PnP Configuration
  Manager (`CM_Get_Device_Interface_List` with the PRESENT flag) for present
  WPD device interfaces. The PnP fallback ignores stale registry entries for
  disconnected devices and finds devices attached before `WPDBusEnum` started.
  Keep `WPDBusEnum` enabled (see Platform requirements).
- Folder creation uses `CreateObjectWithPropertiesOnly` (folder content type /
  association format); uploads use `CreateObjectWithPropertiesAndData` +
  `IStream::Write/Commit` and resolve the created object ID by listing the
  parent; downloads use `IPortableDeviceResources::GetStream` + `IStream::Read`.
- Hardware acceptance on Windows 11 Pro x64 with ONYX BOOX and HONOR VER-N49
  (Android) is recorded in ROADMAP.md (2026-12-15): devices, storages, ls,
  mkdir, put/get/rm, Cyrillic names, overwrite, failed-upload cleanup, 4 MiB
  and 32 MiB SHA-256 round-trips, and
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
  `sudo udevadm control --reload-rules && sudo udevadm trigger`. For
  headless/SSH use append `MODE="0660", GROUP="<your group>"`, add your user to
  that group, and reconnect your session.
- If another process (typically `gvfsd-mtp`/`gvfs-mtp`, libmtp, OpenMTP) has
  claimed the interface, opening fails with `ErrDeviceBusy`; without device
  permission it fails with `ErrPermission` and a udev hint.
- Hardware acceptance on Arch Linux with ONYX BOOX is recorded in ROADMAP.md
  (2026-12-15): enumeration, stores/list, Cyrillic names, mkdir/put/get/rm,
  overwrite, failed-upload cleanup, 4 MiB SHA-256 round-trip, and
  `GOMTP_HW_TEST=1 go test -tags gomtp_hw -run TestHardware -v .`.

## License

MIT. See [LICENSE](LICENSE).
