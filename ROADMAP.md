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

## M1 — macOS IOKit backend (implemented, hardware acceptance pending)

- [x] Device enumeration via IOKit (`IOUSBHostInterface` / `IOUSBInterface`,
  class 6 / subclass 1 / protocol 1 or 2)
- [x] Interface opening via `IOCreatePlugInInterfaceForService` and
  `QueryInterface` to `IOUSBInterfaceInterface650`
- [x] Bulk IN/OUT endpoint discovery, synchronous `ReadPipeTO`/`WritePipeTO`
  with timeouts, stall clearing, context cancellation via `AbortPipe`
- [x] Error mapping (busy/exclusive access, disconnected, timeout, permission)
- [x] No CGO: `purego` dynamic framework calls; verified interface open path
  against a real USB interface on macOS
- [ ] Real ONYX BOOX acceptance run (attach device, close other MTP clients):
  - [ ] `gomtp devices` sees the device
  - [ ] `gomtp storages` / `gomtp ls` show existing data
  - [ ] `gomtp mkdir` creates a folder visible on the device
  - [ ] `gomtp put` uploads an `.fb2` visible in the Boox library
  - [ ] `gomtp get` downloads it and SHA-256 matches
  - [ ] `gomtp rm` deletes it
  - [ ] Cyrillic filename round-trip (upload/list/download)
  - [ ] Multiple storages (internal + SD card)
  - [ ] Large file (tens of MB) transfer
  - [ ] `GOMTP_HW_TEST=1 go test -tags gomtp_hw -run TestHardwareSmoke -v .`

## M2 — Linux usbfs backend (planned)

- [ ] Live USB device scan (`/sys/bus/usb/devices` or usbfs scan)
- [ ] Claim interface via `/dev/bus/usb/...` `USBDEVFS_CLAIMINTERFACE`,
  bulk URBs with `golang.org/x/sys/unix`, detach `usb-storage` if needed
- [ ] Clear errors/hints for permission denied and `gvfs-mtp` claiming the device
- [ ] Document udev rule (non-root access)
- [ ] Same CLI acceptance on hardware

## M3 — Windows WPD backend (planned)

- [ ] `PortableDeviceManager` enumeration via COM (`go-ole` or hand-written
  vtable calls via `syscall`/`unsafe`)
- [ ] `IPortableDevice` / `IPortableDeviceContent` / resources / `IStream` for
  listing, mkdir, upload, download, delete
- [ ] Implement `driver` directly at the WPD object level (not bulk transport)
- [ ] Compile-checked; document "not hardware-tested" unless a Windows host is
  available

## M4 — Hardening and polish (planned)

- [x] Path helpers, Unicode/Cyrillic filenames, context deadlines/cancellation,
  atomic download path
- [ ] GetPartialObject64 / 64-bit object sizes (>4 GiB)
- [ ] Event pipe handling / unplug detection while idle
- [ ] Overwrite policy and collision behavior (verify on Boox)
- [ ] Modification time parsing/timezone edge cases
- [ ] Progress callback (optional)
- [ ] Example program, release tags (`v0.1.0`)
