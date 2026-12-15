# gomtp — Project Brief / Instructions for a New Session

Copy this file into the new repository as `CLAUDE.md` (or pass it as the
starting brief). Build the library in a **new repo**, separate from Bookworm.

## Goal

Build a small, reliable, **Go MTP library** (`gomtp`) with one high-level API
that works on **macOS, Linux, and Windows**.

The library exists to solve e-reader transfer (ONYX BOOX / Android MTP devices)
without making the user install Android File Transfer, OpenMTP, libmtp, libusb,
adb, or other external tools. A program importing `gomtp` should be able to:

1. find/connect to an MTP device;
2. list storages and files/directories;
3. create directories;
4. upload a file from the computer to the device (`Load`/`Upload`);
5. download a file from the device to the computer (`Save`/`Download`);
6. delete an object on the device.

Intended first consumer (later, not part of this repo): Bookworm's desktop app
"Send to Boox" feature, used to copy selected `.fb2` files into a folder on the
e-reader. The library must stay general-purpose and have no Bookworm dependency.

## Scope

Required operations (exact scope — do not implement the full MTP/PTP spec):

- Enumerate connected MTP devices, open/close a device.
- Enumerate storages (internal memory / SD card).
- List objects in a storage/parent folder (files and directories, with name,
  size, format, parent/storage, handle).
- Create directory (`mkdir`), including a convenient `EnsureDir`/path resolver.
- Upload a file with a caller-provided name, parent folder, size and
  `io.Reader` (for FB2 files size is known; support unknown size only if cheap).
- Download a file to an `io.Writer` (or local path helper).
- Delete an object (file or empty directory; fail clearly on non-empty dirs).

Non-goals for v0.1:

- FUSE mount / filesystem driver.
- Photo/thumbnail/media property editing, events/streaming playback, sync.
- Full MTP object property editing or arbitrary format conversions.
- Wireless transfer.
- GUI. This is a Go library + small CLI test tool; Bookworm will integrate it.

Nice-to-have if easy, but not required for v0.1: recursive delete, overwrite
policy, progress callback, object modification time, storage free space.

## Platform requirement (important)

**Do not shell out to external MTP tools and do not require the user to install
libmtp/libusb/OpenMTP/Android File Transfer.** The library must provide the
functionality itself.

Backends differ by OS:

### Windows — use the Windows MTP API (WPD)

- Do **not** attempt raw USB bulk access on Windows: the MTP/WPD driver owns the
  device. Use **Windows Portable Devices (WPD) COM** (`PortableDeviceManager`,
  `IPortableDevice`, `IPortableDeviceContent`, resources/streams, etc.).
- Go implementation options to investigate: `github.com/go-ole/go-ole` (COM
  vtables with syscall) or hand-written COM calls via `syscall`/`unsafe`.
  Avoid CGO if practical.
- WPD gives device enumeration, storages, listing, folder creation and file
  send/read/delete directly; map WPD properties to the common `gomtp` API.
- Must compile on Windows; test on real hardware if available, otherwise state
  clearly what is untested.

### macOS — USB MTP transport via IOKit (no FUSE)

- macOS has no MTP file API suitable for this; implement the USB MTP transport.
- Preferred: pure-Go runtime bindings to IOKit/CoreFoundation via `purego`
  (`github.com/ebitengine/purego`) using USB device/interface user clients
  (find interface class 6/subclass 1/protocol 1 or 2, open interface, bulk
  IN/OUT pipes, event pipe if available).
- If purego IOKit proves impractical, a CGO/IOKit implementation may be used
  **only if isolated behind the transport interface**, but first research
  and document why. Do not silently depend on Homebrew libusb.
- Handle opening/closing interfaces, timeouts, stalls (`clear halt`), device
  unplug/reconnect errors.

### Linux — pure-Go usbfs transport

- Use `/dev/bus/usb/...` with usbfs ioctls via `golang.org/x/sys/unix`
  (`USBDEVFS_CLAIMINTERFACE`, bulk URBs, `USBDEVFS_DISCONNECT`, etc.), and
  enumerate devices via `/sys/bus/usb/devices` or the same usbfs scan.
- Users need permission on the USB device (udev rule / package step). Document
  the udev rule; do not require root. Note `gvfs-mtp` may claim the device and
  conflict; provide a clear error/hint.

Strong preference: **no CGO** and no platform libraries beyond OS frameworks.
If a CGO dependency is unavoidable, isolate it in a build-tagged backend,
document it, and keep the main `gomtp` API pure Go.

## Proposed repository layout

```
gomtp/
  go.mod                      # module e.g. github.com/<user>/gomtp (check availability)
  gomtp.go                    # public API + types + errors
  path.go                     # path helpers (ResolvePath, EnsureDir)
  internal/mtp/               # pure-Go PTP/MTP protocol core (no OS code)
    container.go              # command/data/response containers, transaction IDs
    session.go                # OpenSession/CloseSession, operations
    object.go                 # ObjectInfo, storage, format constants
    transport.go              # Transport interface
  transport/usb/              # shared USB-device MTP transport helpers? (optional)
  backend/iokit/              # macOS (build tags)
  backend/usbfs/              # Linux (build tags)
  backend/wpd/                # Windows (build tags)
  cmd/gomtp/                  # CLI for manual hardware testing
  README.md
  LICENSE
```

Keep the protocol core independent of OS backends and unit-testable with a fake
transport. Backends should be small: enumerate/open device, claim interface,
bulk read/write, event/timeout primitives, close; the MTP state machine stays
in `internal/mtp` (except WPD, whose OS API is object-level — adapt WPD to the
common high-level interface rather than forcing it through bulk transport if
that is cleaner).

## Public API sketch

```go
package gomtp

type DeviceInfo struct {
    ID           string
    VendorID     uint16
    ProductID    uint16
    Manufacturer string
    Product      string
    Serial       string
}

type Storage struct {
    ID       uint32
    Name     string
    MaxBytes uint64
    FreeBytes uint64
}

type Object struct {
    Handle     uint32
    Parent     uint32
    StorageID  uint32
    Name       string
    IsDir      bool
    Size       int64
    Modified   time.Time
}

func Enumerate(ctx context.Context) ([]DeviceInfo, error)
func Open(ctx context.Context, info DeviceInfo) (*Device, error)

func (d *Device) Close() error
func (d *Device) Storages(ctx context.Context) ([]Storage, error)
func (d *Device) List(ctx context.Context, storageID, parentHandle uint32) ([]Object, error)
func (d *Device) Mkdir(ctx context.Context, storageID, parentHandle uint32, name string) (Object, error)
func (d *Device) Upload(ctx context.Context, storageID, parentHandle uint32, name string, r io.Reader, size int64) (Object, error)
func (d *Device) Download(ctx context.Context, objectHandle uint32, w io.Writer) (int64, error)
func (d *Device) Delete(ctx context.Context, objectHandle uint32) error

// Convenience path helpers (handle separated paths, resolve parent handle,
// create missing directories):
func (d *Device) ResolvePath(ctx context.Context, storageID uint32, path string) (Object, error)
func (d *Device) EnsureDir(ctx context.Context, storageID uint32, path string) (Object, error)
func (d *Device) UploadPath(ctx context.Context, storageID uint32, remotePath string, localPath string) (Object, error)
func (d *Device) DownloadPath(ctx context.Context, objectHandle uint32, localPath string) error
```

Notes:
- `Load` = host → device (`Upload`); `Save` = device → host (`Download`).
- Use `uint32` for MTP handles/IDs; convert PTP 64-bit sizes where needed.
- Context cancellation/timeouts must abort operations; callers must be able to
  close a device cleanly even after an error.
- Prefer typed/recoverable errors (not-found, timeout, permission, device-busy,
  unsupported, disconnected) with clear messages.

## MTP/PTP implementation checklist

Protocol core in pure Go:

- USB MTP is PTP over bulk endpoints: command container `0x0001`, data
  container `0x0002`, response container `0x0003`; incrementing TransactionID;
  little-endian encoding; UTF-16LE strings with null terminator.
- Required operations for the API above:
  - `GetDeviceInfo`, `OpenSession` (session ID), `CloseSession`
  - `GetStorageIDs`, `GetStorageInfo`
  - `GetObjectHandles` (by storage/parent), `GetObjectInfo`
  - `GetObject` / partial read helpers as needed (`GetPartialObject64` if
    device requires it for large files)
  - `SendObjectInfo` + `SendObject` for upload
  - `DeleteObject`
- **Folder creation**: MTP has no simple `mkdir` command; investigate and
  verify on a real ONYX BOOX (e.g. `SendObjectInfo` with Association format
  `0x3001`, parent handle and name, or the device-specific sequence used by
  libmtp/OpenMTP). Test on hardware; do not assume.
- Handle root parent handles carefully (`0` vs `0xFFFFFFFF`), multiple storages,
  multiple bulk packets, short reads, stalls/clear-halt, timeouts, reconnects.
- Do not use unbounded reads; enforce sensible max container/data sizes.
- Investigate existing open-source implementations for protocol details and
  quirks — especially `hanwen/go-mtpfs/mtp` and `ganeshrvel/go-mtpx`/OpenMTP —
  **but check their licenses before copying code**, and write our own clean
  API/abstraction around what we learn.
- Real-device quirks matter more than spec purity: test upload, overwrite/
  collision behavior, folder creation, non-ASCII (Cyrillic) filenames, large
  files, and multiple storages on an ONYX BOOX.

## CLI test tool

`cmd/gomtp` is required for hardware debugging and for the README:

```bash
gomtp devices
gomtp storages [--device 0]
gomtp ls --storage 0 --parent 0
gomtp mkdir --storage 0 --parent 0 --name Books
gomtp put --storage 0 --parent <BooksHandle> ./book.fb2
gomtp get --handle <objectHandle> ./out.fb2
gomtp rm --handle <objectHandle>
```

Print clear errors and hints (e.g. "device is busy / MTP session in use",
"USB mode must be File Transfer", Linux udev permission).

## Testing requirements

- Unit tests for the protocol layer with a **fake transport** (no hardware):
  container encoding/decoding, transaction IDs, sessions, object info parsing,
  upload sequence, error responses, UTF-16 names.
- Backend tests should compile for `GOOS=darwin`, `GOOS=linux`, `GOOS=windows`
  (cross-compilation must work; avoid CGO if possible).
- Hardware tests live behind build tags/env (e.g. `//go:build gomtp_hw` or
  env `GOMTP_HW_TEST=1`) and document how to run against a real ONYX BOOX.
- Manual acceptance test on the real Boox:
  1. `gomtp devices` sees the device.
  2. `ls` shows storages and existing folders/files.
  3. `mkdir` creates a folder (visible on the Boox and in another MTP client).
  4. `put` uploads an `.fb2`; the Boox library/file manager sees it.
  5. `get` downloads it back and SHA-256 matches.
  6. `rm` deletes it.
- If Windows hardware is not available, implement WPD carefully, compile-check
  it, and explicitly note "not hardware-tested" in the README.

## Milestones / deliverables

1. **M0**: repo scaffold, public API/types/errors, transport interface,
   protocol core with fake transport + unit tests, CLI skeleton.
2. **M1**: macOS IOKit USB backend (or documented CGO fallback) + working
   `devices/ls/mkdir/put/get/rm` against a real Boox.
3. **M2**: Linux usbfs backend with pure Go; udev documentation; same CLI tests.
4. **M3**: Windows WPD COM backend; same `gomtp` API compiles and works.
5. **M4**: path helpers, Cyrillic filenames, timeouts/cancellation, README,
   examples, release tags.

Each milestone should leave `go test ./...` passing without hardware attached
and include a short README note on what was actually tested.

## Definition of done for v0.1

- Importable Go module with the API above, documented in README with an example
  that uploads an FB2 file to a folder on an MTP device.
- Works on macOS and Linux via native USB MTP implementation, and on Windows
  via WPD API, with no external runtime tools required.
- No user-facing dependency on libusb/libmtp/adb/OpenMTP/Android File Transfer.
- CLI demonstrates all six operations; all unit tests pass without hardware.
- Clear license (choose MIT/BSD unless matching an upstream source).

## Things to verify before coding

- Module/repo name availability (`gomtp` may already exist on GitHub).
- Licenses of `hanwen/go-mtpfs`, `ganeshrvel/go-mtpx`, OpenMTP and libmtp if
  reading their source for protocol quirks.
- Feasibility of pure-Go IOKit access via `purego` on macOS (or decide CGO
  fallback explicitly).
- WPD COM vtable calls from Go on Windows (go-ole or hand-written) and whether
  folder creation / file upload with `IStream` works on the target Windows
  version.
- Real ONYX BOOX MTP behavior: USB mode setting, root parent handle, folder
  creation, filename encoding, session exclusivity (close Explorer/Finder/
  OpenMTP while testing).
