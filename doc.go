// Package gomtp is a small, pure-Go MTP library for transferring files to and
// from USB MTP devices (Android phones, e-readers such as ONYX BOOX) on macOS,
// Linux and Windows. It needs no libmtp, libusb, adb, OpenMTP, Android File
// Transfer, CGO or other external runtime tools.
//
// # Typical workflow
//
//	ctx := context.Background()
//	devs, err := gomtp.Enumerate(ctx)
//	if err != nil || len(devs) == 0 {
//		// no device, or permission/busy error (inspect with errors.Is)
//	}
//	dev, err := gomtp.Open(ctx, devs[0])
//	if err != nil { /* ErrDeviceBusy, ErrPermission, ErrDisconnected, ... */ }
//	defer dev.Close()
//
//	storages, err := dev.Storages(ctx)
//	dir, err := dev.EnsureDir(ctx, storages[0].ID, "Books")
//
//	f, _ := os.Open("book.fb2")
//	defer f.Close()
//	st, _ := f.Stat()
//	obj, err := dev.Upload(ctx, storages[0].ID, dir.Handle, "book.fb2", f, st.Size())
//
//	// Or use path helpers:
//	obj, err = dev.UploadPath(ctx, storages[0].ID, "Books/book.fb2", "./book.fb2")
//
// # Platform requirements
//
// macOS needs no setup beyond closing other MTP clients (Finder/Image Capture,
// OpenMTP, Android File Transfer); the IOKit backend runs without elevated
// privileges. Linux needs non-root access to /dev/bus/usb/... via a udev rule
// (see contrib/99-gomtp.rules) or the logind "uaccess" ACL; if gvfs-mtp/libmtp
// has claimed the interface, Open returns ErrDeviceBusy. Windows uses the
// built-in WPD/MTP driver and needs no admin rights at runtime; the Portable
// Device Enumerator Service (WPDBusEnum) should be enabled, although the
// backend also enumerates present PnP WPD device interfaces directly. On every
// platform the device must be unlocked and in USB "File Transfer" (MTP) mode.
//
// # Handles and storages
//
// Storage IDs come from Device.Storages. Object handles come from List, Mkdir
// and Upload and identify objects on the open device. Parent handle 0 means the
// root of a storage. Handles are backend-provided; in USB MTP they are the
// device object handles, on Windows they preserve MTP object IDs (o<hex>/s<hex>)
// so CLI commands can pass them between processes. Do not assume handles remain
// valid after closing/reconnecting a device.
//
// # Errors
//
// All failures are wrapped with fmt.Errorf using %w, so classify them with
// errors.Is and the sentinel values ErrNotFound, ErrTimeout, ErrPermission,
// ErrDeviceBusy, ErrUnsupported, ErrDisconnected, ErrDirNotEmpty,
// ErrInvalidArgument, ErrStorageFull and ErrAlreadyExists. See each sentinel's
// documentation for typical causes and platform hints.
//
// # Concurrency and cancellation
//
// Methods on a Device are safe for concurrent use and are serialized per
// device: a long upload or download blocks other calls on the same device until
// it finishes or its context is canceled. Different devices can be used in
// parallel. Contexts are checked between protocol chunks and attempts to abort
// in-flight transfers. Path helpers (ResolvePath, EnsureDir, UploadPath,
// DownloadPath) are multiple operations and are not atomic against concurrent
// mutations of the same folders. Close waits for an in-flight operation.
//
// # Uploads, overwrites and failures
//
// Upload requires the exact size because MTP SendObjectInfo needs it up front;
// USB backends currently reject objects over 4 GiB (ErrUnsupported). If a file
// with the same name exists, Upload returns ErrAlreadyExists unless WithOverwrite
// is passed; WithOverwrite deletes the old file before sending the new one, so
// a failed overwrite leaves the name missing. Directories are never replaced.
// If reading the source fails mid-transfer, the library cleans up the partial
// device object (finishing the MTP data phase with padding when needed) and
// leaves the session usable where the transport allows it; otherwise the
// device session is marked disconnected and must be reopened.
//
// # Backends
//
// Platform code lives under backend/ (macOS IOKit, Linux usbfs, Windows WPD) and
// is selected automatically at build time. Those packages are low-level
// implementation details; library users should import gomtp directly.
package gomtp
