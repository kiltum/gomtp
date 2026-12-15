# Roadmap

## M0 — Scaffold, protocol core, CLI skeleton (done)

- [x] Public API, types, sentinel errors
- [x] Pure-Go MTP/PTP protocol core (`internal/mtp`): container framing,
  transaction IDs, sessions, device/storage/object datasets, UTF-16LE strings,
  GetObject streaming, SendObject streaming, SendObjectInfo, DeleteObject
- [x] Transport interface + fake-transport unit tests
- [x] CLI skeleton (`cmd/gomtp`: devices, storages, ls, mkdir, put, get, rm)
- [x] Path helpers (`ResolvePath`, `EnsureDir`, `UploadPath`, `DownloadPath`)
- [x] LICENSE (MIT), README, `.gitignore`
- [x] Cross-compilation for darwin/linux/windows amd64+arm64

## M1 — macOS IOKit backend (done, hardware-tested)

- [x] Device enumeration via IOKit (`IOUSBHostInterface` / `IOUSBInterface`,
  class 6 / subclass 1 / protocol 1 or 2, or vendor-specific interface with an
  `"MTP"` interface string)
- [x] Interface opening via `IOCreatePlugInInterfaceForService` and
  `QueryInterface` to `IOUSBInterfaceInterface650`
- [x] Bulk IN/OUT endpoint discovery, synchronous `ReadPipeTO`/`WritePipeTO`
  with timeouts, stall clearing, context cancellation via `AbortPipe`
- [x] Error mapping (busy/exclusive access, disconnected, timeout, permission)
- [x] No CGO: `purego` dynamic framework calls; verified interface open path
  against a real USB interface on macOS
- [x] Real ONYX BOOX acceptance run (SDM636-MTP, macOS arm64, 2026-12-15):
  - [x] `gomtp devices` sees the device (vendor 18d1, product 4ee1)
  - [x] `gomtp storages` / `gomtp ls` show existing data (Cyrillic storage name)
  - [x] `gomtp mkdir` creates a folder at root and inside another folder
  - [x] `gomtp put` uploads `.fb2` files (including 4 MiB binary)
  - [x] `gomtp get` downloads them back; SHA-256 matches byte-for-byte
  - [x] `gomtp rm` deletes files and empty folders; non-empty folder returns
        `ErrDirNotEmpty`
  - [x] Cyrillic filename round-trip (folder and file names)
  - [ ] Multiple storages (internal + SD card): device had only internal storage
  - [x] Large file: 4 MiB (macOS/Linux) and 32 MiB (Windows WPD) multi-chunk
        streaming round-trips
  - [x] `GOMTP_HW_TEST=1 go test -tags gomtp_hw -run TestHardware -v .`
        (smoke + full lifecycle, repeated runs)
  - [x] Android phone (HONOR VER-N49, vendor 339b, product 107d, Android MTP):
        devices/storages/ls/mkdir/put/get/rm, Cyrillic folder/file round-trip,
        4 MiB SHA-256 match, `ErrDirNotEmpty`, CLI cycles; same vendor-specific
        255/255/0 `"MTP"` interface quirk as the Boox (plus a Mass Storage
        interface which is ignored)
- [x] Device quirks found and handled:
  - [x] MTP interface advertised as vendor-specific 255/255/0 with string "MTP"
  - [x] Root parent on wire is `0xFFFFFFFF`; `GetObjectHandles(parent=0)`
        returns all objects on Boox
  - [x] Folder creation via `SendObjectInfo` only; `SendObjectInfo` response
        returns `(storage, parent, handle)`
  - [x] Stale device session (`SessionAlreadyOpen`) and stale IN-pipe replies
        from a crashed host are auto-recovered on open
  - [x] macOS sync IOKit pipe calls need OS-thread pinning with the
        cancellation watcher to avoid spurious `kIOReturnAborted`

## M2 — Linux usbfs backend (done, hardware-tested)

- [x] Live USB device scan via `/sys/bus/usb/devices` (standard class 6/1/1-2
  and vendor-specific `"MTP"` interface string quirk)
- [x] Claim interface via `/dev/bus/usb/...` `USBDEVFS_CLAIMINTERFACE`;
  asynchronous bulk URBs with `USBDEVFS_SUBMITURB`/`REAPURB`, context
  cancellation/timeouts via `USBDEVFS_DISCARDURB`, stall `CLEAR_HALT`, stale
  IN-pipe drain on open
- [x] Pure Go standard library ioctls (no CGO, no `x/sys` dependency)
- [x] Clear errors/hints: `EACCES/EPERM → ErrPermission` (udev rule),
  `EBUSY → ErrDeviceBusy` (gvfs-mtp/libmtp/OpenMTP conflict) — verified on host
- [x] `contrib/99-gomtp.rules` udev rule and README Linux notes
- [x] Hardware acceptance on Arch Linux x86_64 + ONYX BOOX SDM636-MTP
  (2026-12-15): devices, storages, ls, mkdir, put/get/rm, Cyrillic names,
  overwrite, failed-upload cleanup, 4 MiB SHA-256 match, busy/permission hints
- [x] `GOMTP_HW_TEST=1 go test -tags gomtp_hw -run TestHardware -v .` passes on hardware

## M3 — Windows WPD backend (done, hardware-tested)

- [x] `PortableDeviceManager` enumeration via hand-written COM vtable calls
  (`syscall`/`unsafe`, no CGO, no go-ole); PnP present-interface fallback
  (`CM_Get_Device_Interface_List`) when `WPDBusEnum` missed existing devices
- [x] `IPortableDevice` / `IPortableDeviceContent` / `IPortableDeviceProperties`
  / `IPortableDeviceResources` / `IStream` for listing, mkdir, upload,
  download, delete; COM calls on one locked OS thread (MTA)
- [x] Implement `driver` directly at the WPD object level (not bulk transport);
  stable `uint32` handles mapped from WPD `o<hex>`/`s<hex>` IDs for CLI use
  across processes, synthetic handles for opaque IDs
- [x] Folder creation via `CreateObjectWithPropertiesOnly`; uploads via
  `CreateObjectWithPropertiesAndData` + `IStream::Write/Commit` with lookup of
  the created object ID; failed-upload cleanup with `Revert`/delete
- [x] HRESULT → typed sentinel mapping and unit tests (`backend/wpd`)
- [x] PnP present-interface enumeration (`CM_Get_Device_Interface_List`) to
  ignore stale registry entries and find devices attached before WPDBusEnum
- [x] Hardware acceptance on Windows 11 Pro x64 + ONYX BOOX SDM636-MTP and
  HONOR VER-N49 Android (2026-12-15): devices, storages, ls, mkdir, put/get/rm,
  Cyrillic names (uses `WPD_OBJECT_ORIGINAL_FILE_NAME` for filenames),
  overwrite, failed-upload cleanup, 4 MiB and 32 MiB SHA-256 round-trips, CLI
  cycles
- [x] `GOMTP_HW_TEST=1 go test -tags gomtp_hw -run TestHardware -v .` passes on
  Windows hardware (Boox + Android phone)

## M4 — Hardening and polish (in progress)

- [x] Path helpers, Unicode/Cyrillic filenames, context deadlines/cancellation,
  atomic download path (creates missing parent dirs)
- [x] Concurrency: Session and driver serialize operations; queued callers
  respect context cancellation; broken sessions skip CloseSession mid-data-phase
- [x] Error mapping: `ErrStorageFull`, `ErrAlreadyExists`, SessionNotOpen,
  InvalidParameter, TransactionCancelled, InvalidObjectFormatCode;
  NoThumbnailPresent no longer maps to `ErrNotFound`
- [x] Mid-upload failure cleanup: partial object deleted; transport reopened and
  cleanup retried when the data phase was interrupted; hardware-tested with a
  failing reader
- [x] Overwrite policy: default `ErrAlreadyExists`; `WithOverwrite()` replaces
  an existing file (directories are not replaced); hardware-tested
- [x] Root parent `0xFFFFFFFF` normalized to public `0` in List results
- [x] CLI defaults to first storage when `--storage` is omitted; `put --overwrite`
- [x] Release tag `v0.1.0`
- [x] Modification time parsing: optional fractional seconds and Z/±hhmm/±hh:mm
  timezone suffixes, normalized to UTC, with unit tests
- [x] Example program / compile-checked godoc examples (`example_test.go`) and
  comprehensive package docs (`doc.go`, README)
- [ ] GetPartialObject64 / 64-bit object sizes (>4 GiB) for USB backends
  (Windows WPD verified with a 4,500,000,000-byte upload/download, SHA-256 match)
- [ ] Event pipe handling / unplug detection while idle
- [ ] Progress callback (optional)
- [ ] Fallback handle discovery when `SendObjectInfo` returns fewer than 3 params
- [ ] Faster directory listing via `GetObjectPropList` / bulk properties (currently one `GetObjectInfo` per child on USB MTP)
- [ ] Extension-based object format mapping on upload (currently `ObjectFormatUndefined` on USB MTP)
- [ ] Hardware verification of multi-storage, files >32 MiB, device-UI visibility
- [x] Release tag `v0.2.0` (Linux backend)
- [x] Release tag `v0.3.0` (Windows WPD backend)
- [x] Release tag `v0.3.1` (Android WPD fixes, PnP enumeration, docs)
