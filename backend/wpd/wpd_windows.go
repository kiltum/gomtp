//go:build windows

// Package wpd implements Windows Portable Devices (WPD) access using pure-Go
// COM vtable calls via syscall. No CGO, go-ole, or external libraries are
// required.
//
// This is a low-level implementation package; applications should import
// github.com/kiltum/gomtp instead. Enumerate lists connected WPD devices using
// IPortableDeviceManager and PnP Configuration Manager present-interface
// enumeration, ignoring stale registry entries for disconnected devices. Open
// creates an IPortableDevice on a dedicated locked COM worker thread (MTA) and
// exposes object-level operations using WPD object ID strings ("o<hex>" /
// "s<hex>" on MTP devices). The root gomtp package adds numeric handle mapping,
// overwrite policy, and error wrapping. All methods are safe for concurrent use
// through the shared COM worker; contexts are checked between chunks and map
// HRESULT failures to the shared sentinel errors where possible.
package wpd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/kiltum/gomtp/internal/mtp"
)

// DeviceInfo describes a WPD (MTP) device.
type DeviceInfo struct {
	// ID is the WPD device interface path passed to Open.
	ID string
	// VendorID/ProductID and Serial are parsed from the device/PnP path when
	// available; Manufacturer/Product come from WPD manager or registry data.
	VendorID     uint16
	ProductID    uint16
	Manufacturer string
	Product      string
	Serial       string
}

// Storage is a WPD storage functional object.
type Storage struct {
	// ObjectID is the WPD object ID of the storage (e.g. "s10001").
	ObjectID string
	// Name and Description are the WPD object name and storage description.
	Name        string
	Description string
	// MaxBytes/FreeBytes are capacity and free space in bytes (0 if unknown).
	MaxBytes  uint64
	FreeBytes uint64
}

// Object is a WPD object (file or folder).
type Object struct {
	// ObjectID is the WPD object ID string used by all Device methods.
	ObjectID string
	// Name is WPD_OBJECT_ORIGINAL_FILE_NAME when present (preserves file
	// extensions on Android), falling back to WPD_OBJECT_NAME.
	Name string
	// IsDir is true when WPD_OBJECT_CONTENT_TYPE is the folder content type.
	IsDir bool
	// Size is WPD_OBJECT_SIZE in bytes; Modified is WPD_OBJECT_DATE_MODIFIED
	// when reported by the device (zero otherwise).
	Size     int64
	Modified time.Time
}

// Device is an opened WPD device. All COM calls run on the shared COM worker
// thread; methods are internally serialized and safe for concurrent use.
// Close releases the COM interfaces and calls IPortableDevice::Close.
type Device struct {
	id      string
	dev     uintptr
	content uintptr
	props   uintptr
	caps    uintptr
	closed  bool
}

func newOLEDate(bits uint64) time.Time {
	days := math.Float64frombits(bits)
	secs := days * 86400.0
	base := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
	return base.Add(time.Duration(secs * float64(time.Second))).Round(time.Second).UTC()
}

func newFiletime(ft uint64) time.Time {
	// 100ns intervals since 1601-01-01; unix epoch offset in 100ns units.
	const epochDiff = 116444736000000000
	if ft < epochDiff {
		return time.Time{}
	}
	return time.Unix(0, int64(ft-epochDiff)*100).UTC()
}

func valuesGetDate(vals uintptr, key *propertyKey) (time.Time, bool) {
	var pv propVariant
	hr := comCall(vals, valuesGetValue, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&pv)))
	runtime.KeepAlive(key)
	runtime.KeepAlive(&pv)
	if failed(hr) {
		return time.Time{}, false
	}
	defer propVariantClear(&pv)
	switch pv.vt {
	case vtDate:
		// OLE automation date: days since 1899-12-30 stored as float64 in val1.
		bits := *(*uint64)(unsafe.Pointer(&pv.val1))
		return newOLEDate(bits), true
	case vtFiletime:
		return newFiletime(uint64(pv.val1)), true
	default:
		return time.Time{}, false
	}
}

func getObjectValues(props uintptr, objectID string) (uintptr, error) {
	idp, err := utf16Ptr(objectID)
	if err != nil {
		return 0, err
	}
	var vals uintptr
	hr := comCall(props, propsGetValues, uintptr(unsafe.Pointer(idp)), 0, uintptr(unsafe.Pointer(&vals)))
	runtime.KeepAlive(idp)
	runtime.KeepAlive(&vals)
	if err := hresultErr("Properties::GetValues", hr); err != nil {
		return 0, err
	}
	if vals == 0 {
		return 0, fmt.Errorf("wpd: Properties::GetValues returned nil")
	}
	return vals, nil
}

func objectFromValues(vals uintptr, objectID string) Object {
	obj := Object{ObjectID: objectID}
	// WPD_OBJECT_NAME is the display name; on Android it can omit the file
	// extension, so prefer WPD_OBJECT_ORIGINAL_FILE_NAME when present.
	if orig, err := valuesGetString(vals, &keyObjectOriginalName); err == nil && orig != "" {
		obj.Name = orig
	} else if name, err := valuesGetString(vals, &keyObjectName); err == nil {
		obj.Name = name
	}
	if ct, err := valuesGetGUID(vals, &keyObjectContentType); err == nil && ct.equal(wpdContentTypeFolder) {
		obj.IsDir = true
	}
	if size, err := valuesGetUint64(vals, &keyObjectSize); err == nil {
		obj.Size = int64(size)
	}
	if modified, ok := valuesGetDate(vals, &keyObjectDateModified); ok {
		obj.Modified = modified
	}
	return obj
}

func queryObject(props uintptr, objectID string) (Object, error) {
	vals, err := getObjectValues(props, objectID)
	if err != nil {
		return Object{}, err
	}
	defer release(vals)
	return objectFromValues(vals, objectID), nil
}

// Open creates an IPortableDevice (CLSID_PortableDeviceFTM) with a client-info
// IPortableDeviceValues, calls IPortableDevice::Open with the device interface
// path, and caches the content/properties/capabilities interfaces. It returns
// typed sentinel errors for common HRESULTs and ErrDisconnected/ErrUnsupported
// style errors as appropriate.
func Open(ctx context.Context, id string) (*Device, error) {
	res, err := runCOM(ctx, func() (any, error) {
		client, err := createInstance(&clsidPortableDeviceValues, &iidPortableDeviceValues)
		if err != nil {
			return nil, err
		}
		defer release(client)
		if err := valuesSetString(client, &keyClientName, "gomtp"); err != nil {
			return nil, err
		}
		if err := valuesSetUint32(client, &keyClientMajorVersion, 1); err != nil {
			return nil, err
		}
		if err := valuesSetUint32(client, &keyClientMinorVersion, 0); err != nil {
			return nil, err
		}
		if err := valuesSetUint32(client, &keyClientRevision, 0); err != nil {
			return nil, err
		}
		dev, err := createInstance(&clsidPortableDeviceFTM, &iidPortableDevice)
		if err != nil {
			return nil, err
		}
		idp, err := utf16Ptr(id)
		if err != nil {
			release(dev)
			return nil, err
		}
		hr := comCall(dev, deviceOpen, uintptr(unsafe.Pointer(idp)), client)
		runtime.KeepAlive(idp)
		if err := hresultErr("IPortableDevice::Open", hr); err != nil {
			release(dev)
			return nil, err
		}
		var content uintptr
		hr = comCall(dev, deviceContent, uintptr(unsafe.Pointer(&content)))
		runtime.KeepAlive(&content)
		if err := hresultErr("IPortableDevice::Content", hr); err != nil {
			comCall(dev, deviceClose)
			release(dev)
			return nil, err
		}
		var props uintptr
		hr = comCall(content, contentProperties, uintptr(unsafe.Pointer(&props)))
		runtime.KeepAlive(&props)
		if err := hresultErr("IPortableDeviceContent::Properties", hr); err != nil {
			release(content)
			comCall(dev, deviceClose)
			release(dev)
			return nil, err
		}
		var caps uintptr
		hr = comCall(dev, deviceCapabilities, uintptr(unsafe.Pointer(&caps)))
		runtime.KeepAlive(&caps)
		if err := hresultErr("IPortableDevice::Capabilities", hr); err != nil {
			release(props)
			release(content)
			comCall(dev, deviceClose)
			release(dev)
			return nil, err
		}
		return &Device{id: id, dev: dev, content: content, props: props, caps: caps}, nil
	})
	if err != nil {
		return nil, err
	}
	return res.(*Device), nil
}

// Close releases the WPD content/properties/capabilities interfaces, calls
// IPortableDevice::Close, and releases the device. It is idempotent.
func (d *Device) Close() error {
	_, err := runCOM(context.Background(), func() (any, error) {
		if d.closed {
			return nil, nil
		}
		d.closed = true
		if d.caps != 0 {
			release(d.caps)
			d.caps = 0
		}
		if d.props != 0 {
			release(d.props)
			d.props = 0
		}
		if d.content != 0 {
			release(d.content)
			d.content = 0
		}
		var closeErr error
		if d.dev != 0 {
			hr := comCall(d.dev, deviceClose)
			runtime.KeepAlive(d.dev)
			if e := hresultErr("IPortableDevice::Close", hr); e != nil {
				closeErr = e
			}
			release(d.dev)
			d.dev = 0
		}
		return nil, closeErr
	})
	return err
}

// Storages enumerates the device's storage functional objects
// (WPD_FUNCTIONAL_CATEGORY_STORAGE) and reads their name, description, capacity
// and free space properties.
func (d *Device) Storages(ctx context.Context) ([]Storage, error) {
	res, err := runCOM(ctx, func() (any, error) {
		if d.closed {
			return nil, fmt.Errorf("%w: device is closed", mtp.ErrDisconnected)
		}
		var coll uintptr
		hr := comCall(d.caps, capsGetFunctionalObjects,
			uintptr(unsafe.Pointer(&wpdFunctionalCategoryStorage)),
			uintptr(unsafe.Pointer(&coll)))
		runtime.KeepAlive(&coll)
		if err := hresultErr("Capabilities::GetFunctionalObjects", hr); err != nil {
			return nil, err
		}
		defer release(coll)
		ids, err := collectionStrings(coll)
		if err != nil {
			return nil, err
		}
		out := make([]Storage, 0, len(ids))
		for _, id := range ids {
			vals, err := getObjectValues(d.props, id)
			if err != nil {
				return nil, err
			}
			st := Storage{ObjectID: id}
			st.Name, _ = valuesGetString(vals, &keyObjectName)
			st.Description, _ = valuesGetString(vals, &keyStorageDescription)
			if st.Description == "" {
				st.Description = st.Name
			}
			st.MaxBytes, _ = valuesGetUint64(vals, &keyStorageCapacity)
			st.FreeBytes, _ = valuesGetUint64(vals, &keyStorageFreeSpace)
			release(vals)
			out = append(out, st)
		}
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	return res.([]Storage), nil
}

// listObjectsLocked enumerates children of parentObjectID using
// IPortableDeviceContent::EnumObjects and reads each child's properties. The
// caller must hold the COM worker thread.
func (d *Device) listObjectsLocked(ctx context.Context, parentObjectID string) ([]Object, error) {
	parentPtr, err := utf16Ptr(parentObjectID)
	if err != nil {
		return nil, err
	}
	var enum uintptr
	hr := comCall(d.content, contentEnumObjects, 0,
		uintptr(unsafe.Pointer(parentPtr)), 0, uintptr(unsafe.Pointer(&enum)))
	runtime.KeepAlive(parentPtr)
	runtime.KeepAlive(&enum)
	if err := hresultErr("IPortableDeviceContent::EnumObjects", hr); err != nil {
		return nil, err
	}
	if enum == 0 {
		return []Object{}, nil
	}
	defer release(enum)
	var out []Object
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var oidPtr uintptr
		var fetched uint32
		hr := comCall(enum, enumNext, 1, uintptr(unsafe.Pointer(&oidPtr)), uintptr(unsafe.Pointer(&fetched)))
		runtime.KeepAlive(&oidPtr)
		runtime.KeepAlive(&fetched)
		if failed(hr) {
			return nil, hresultErr("IEnumPortableDeviceObjectIDs::Next", hr)
		}
		if fetched == 0 || oidPtr == 0 {
			break
		}
		objID := utf16PtrToString(oidPtr)
		coTaskMemFree(oidPtr)
		obj, err := queryObject(d.props, objID)
		if err != nil {
			if errors.Is(err, mtp.ErrNotFound) {
				continue
			}
			return nil, err
		}
		out = append(out, obj)
	}
	if out == nil {
		out = []Object{}
	}
	return out, nil
}

// List returns the direct children of parentObjectID (a storage object ID or
// an object ID returned by List/Mkdir/Upload). Context cancellation is checked
// between children. Properties come from IPortableDeviceProperties::GetValues.
func (d *Device) List(ctx context.Context, parentObjectID string) ([]Object, error) {
	res, err := runCOM(ctx, func() (any, error) {
		if d.closed {
			return nil, fmt.Errorf("%w: device is closed", mtp.ErrDisconnected)
		}
		return d.listObjectsLocked(ctx, parentObjectID)
	})
	if err != nil {
		return nil, err
	}
	return res.([]Object), nil
}

// ObjectInfo reads the properties for one WPD object ID.
func (d *Device) ObjectInfo(ctx context.Context, objectID string) (Object, error) {
	res, err := runCOM(ctx, func() (any, error) {
		if d.closed {
			return nil, fmt.Errorf("%w: device is closed", mtp.ErrDisconnected)
		}
		return queryObject(d.props, objectID)
	})
	if err != nil {
		return Object{}, err
	}
	return res.(Object), nil
}

// Mkdir creates a folder object under parentObjectID via
// CreateObjectWithPropertiesOnly (folder content type and association format)
// and returns its assigned WPD object ID.
func (d *Device) Mkdir(ctx context.Context, parentObjectID, name string) (Object, error) {
	res, err := runCOM(ctx, func() (any, error) {
		if d.closed {
			return nil, fmt.Errorf("%w: device is closed", mtp.ErrDisconnected)
		}
		vals, err := createInstance(&clsidPortableDeviceValues, &iidPortableDeviceValues)
		if err != nil {
			return nil, err
		}
		defer release(vals)
		if err := valuesSetString(vals, &keyObjectParentID, parentObjectID); err != nil {
			return nil, err
		}
		if err := valuesSetString(vals, &keyObjectName, name); err != nil {
			return nil, err
		}
		if err := valuesSetString(vals, &keyObjectOriginalName, name); err != nil {
			return nil, err
		}
		if err := valuesSetGUID(vals, &keyObjectContentType, &wpdContentTypeFolder); err != nil {
			return nil, err
		}
		if err := valuesSetGUID(vals, &keyObjectFormat, &wpdFormatPropertiesOnly); err != nil {
			return nil, err
		}
		var outIDPtr uintptr
		hr := comCall(d.content, contentCreateProperties,
			uintptr(unsafe.Pointer(vals)), uintptr(unsafe.Pointer(&outIDPtr)))
		runtime.KeepAlive(&outIDPtr)
		if err := hresultErr("CreateObjectWithPropertiesOnly", hr); err != nil {
			return nil, err
		}
		if outIDPtr == 0 {
			return nil, fmt.Errorf("wpd: CreateObjectWithPropertiesOnly returned nil object ID")
		}
		objID := utf16PtrToString(outIDPtr)
		coTaskMemFree(outIDPtr)
		return Object{ObjectID: objID, Name: name, IsDir: true, Modified: time.Now()}, nil
	})
	if err != nil {
		return Object{}, err
	}
	return res.(Object), nil
}

// deleteObjectLocked deletes one WPD object using the content interface.
func (d *Device) deleteObjectLocked(objectID string) error {
	coll, err := newStringCollection()
	if err != nil {
		return err
	}
	defer release(coll)
	if err := collectionAddString(coll, objectID); err != nil {
		return err
	}
	var results uintptr
	hr := comCall(d.content, contentDelete, 0,
		uintptr(unsafe.Pointer(coll)), uintptr(unsafe.Pointer(&results)))
	runtime.KeepAlive(&results)
	if results != 0 {
		release(results)
	}
	return hresultErr("IPortableDeviceContent::Delete", hr)
}

// Delete removes one WPD object using IPortableDeviceContent::Delete with a
// single-element PropVariantCollection.
func (d *Device) Delete(ctx context.Context, objectID string) error {
	_, err := runCOM(ctx, func() (any, error) {
		if d.closed {
			return nil, fmt.Errorf("%w: device is closed", mtp.ErrDisconnected)
		}
		return nil, d.deleteObjectLocked(objectID)
	})
	return err
}

// Upload creates a file object via CreateObjectWithPropertiesAndData and
// streams exactly size bytes from r through IStream::Write, then calls
// IStream::Commit. CreateObjectWithPropertiesAndData returns a cookie rather
// than the final object ID, so Upload lists the parent afterwards to find the
// created object by name. Callers handle collision policy; on streaming or
// commit failure WPD Revert and best-effort deletion are attempted.
func (d *Device) Upload(ctx context.Context, parentObjectID, name string, r io.Reader, size int64) (Object, error) {
	res, err := runCOM(ctx, func() (any, error) {
		if d.closed {
			return nil, fmt.Errorf("%w: device is closed", mtp.ErrDisconnected)
		}
		if size < 0 {
			return nil, fmt.Errorf("%w: negative size", mtp.ErrInvalidArgument)
		}
		vals, err := createInstance(&clsidPortableDeviceValues, &iidPortableDeviceValues)
		if err != nil {
			return nil, err
		}
		defer release(vals)
		if err := valuesSetString(vals, &keyObjectParentID, parentObjectID); err != nil {
			return nil, err
		}
		if err := valuesSetString(vals, &keyObjectName, name); err != nil {
			return nil, err
		}
		if err := valuesSetString(vals, &keyObjectOriginalName, name); err != nil {
			return nil, err
		}
		if err := valuesSetUint64(vals, &keyObjectSize, uint64(size)); err != nil {
			return nil, err
		}
		if err := valuesSetGUID(vals, &keyObjectContentType, &wpdContentTypeGenericFile); err != nil {
			return nil, err
		}
		if err := valuesSetGUID(vals, &keyObjectFormat, &wpdFormatUnspecified); err != nil {
			return nil, err
		}
		var stream uintptr
		var optimal uint32
		var outIDPtr uintptr
		hr := comCall(d.content, contentCreateAndData,
			uintptr(unsafe.Pointer(vals)),
			uintptr(unsafe.Pointer(&stream)),
			uintptr(unsafe.Pointer(&optimal)),
			uintptr(unsafe.Pointer(&outIDPtr)))
		runtime.KeepAlive(&stream)
		runtime.KeepAlive(&optimal)
		runtime.KeepAlive(&outIDPtr)
		if err := hresultErr("CreateObjectWithPropertiesAndData", hr); err != nil {
			return nil, err
		}
		if stream == 0 || outIDPtr == 0 {
			return nil, fmt.Errorf("wpd: CreateObjectWithPropertiesAndData returned nil")
		}
		objID := utf16PtrToString(outIDPtr)
		coTaskMemFree(outIDPtr)

		cleanup := func() {
			comCall(stream, streamRevert)
			release(stream)
			// The value returned by CreateObjectWithPropertiesAndData is a
			// cookie, not necessarily the final object ID. Try it first, then
			// fall back to finding the partial object by name in the parent.
			if err := d.deleteObjectLocked(objID); err == nil || errors.Is(err, mtp.ErrNotFound) {
				return
			}
			ctxCleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			children, err := d.listObjectsLocked(ctxCleanup, parentObjectID)
			if err != nil {
				return
			}
			for _, ch := range children {
				if ch.Name == name {
					_ = d.deleteObjectLocked(ch.ObjectID)
				}
			}
		}
		fail := func(cause error) (any, error) {
			cleanup()
			return nil, cause
		}

		buf := make([]byte, 64<<10)
		var total int64
		for total < size {
			if err := ctx.Err(); err != nil {
				return fail(err)
			}
			want := int64(len(buf))
			if total+want > size {
				want = size - total
			}
			n, rerr := io.ReadFull(r, buf[:want])
			if rerr != nil && !errors.Is(rerr, io.ErrUnexpectedEOF) && !errors.Is(rerr, io.EOF) {
				return fail(fmt.Errorf("wpd: reading upload data: %w", rerr))
			}
			if int64(n) < want {
				return fail(fmt.Errorf("wpd: reading upload data: %w", io.ErrUnexpectedEOF))
			}
			var written uint32
			hr := comCall(stream, streamWrite,
				uintptr(unsafe.Pointer(&buf[0])), uintptr(n), uintptr(unsafe.Pointer(&written)))
			runtime.KeepAlive(buf)
			runtime.KeepAlive(&written)
			if err := hresultErr("IStream::Write", hr); err != nil {
				return fail(err)
			}
			if int(written) != n {
				return fail(fmt.Errorf("wpd: short IStream::Write %d/%d", written, n))
			}
			total += int64(n)
		}
		hr = comCall(stream, streamCommit, 0)
		runtime.KeepAlive(stream)
		if err := hresultErr("IStream::Commit", hr); err != nil {
			cleanup()
			return nil, err
		}
		release(stream)
		// CreateObjectWithPropertiesAndData returns a cookie, not the final
		// object ID; look up the created object by name in its parent.
		children, err := d.listObjectsLocked(ctx, parentObjectID)
		if err != nil {
			return nil, err
		}
		for i := range children {
			if children[i].Name == name {
				return Object{ObjectID: children[i].ObjectID, Name: children[i].Name, Size: size, Modified: children[i].Modified}, nil
			}
		}
		return nil, fmt.Errorf("wpd: uploaded object %q not found in parent", name)
	})
	if err != nil {
		return Object{}, err
	}
	return res.(Object), nil
}

// Download opens the default resource stream via
// IPortableDeviceResources::GetStream and copies it to w until EOF, checking
// context cancellation between reads. It returns bytes written.
func (d *Device) Download(ctx context.Context, objectID string, w io.Writer) (int64, error) {
	res, err := runCOM(ctx, func() (any, error) {
		if d.closed {
			return nil, fmt.Errorf("%w: device is closed", mtp.ErrDisconnected)
		}
		var resources uintptr
		hr := comCall(d.content, contentTransfer, uintptr(unsafe.Pointer(&resources)))
		runtime.KeepAlive(&resources)
		if err := hresultErr("IPortableDeviceContent::Transfer", hr); err != nil {
			return nil, err
		}
		if resources == 0 {
			return nil, fmt.Errorf("wpd: content Transfer returned nil")
		}
		defer release(resources)
		idp, err := utf16Ptr(objectID)
		if err != nil {
			return nil, err
		}
		var optimal uint32
		var stream uintptr
		hr = comCall(resources, resourcesGetStream,
			uintptr(unsafe.Pointer(idp)),
			uintptr(unsafe.Pointer(&keyResourceDefault)),
			0, // STGM_READ
			uintptr(unsafe.Pointer(&optimal)),
			uintptr(unsafe.Pointer(&stream)))
		runtime.KeepAlive(idp)
		runtime.KeepAlive(&optimal)
		runtime.KeepAlive(&stream)
		if err := hresultErr("IPortableDeviceResources::GetStream", hr); err != nil {
			return nil, err
		}
		if stream == 0 {
			return nil, fmt.Errorf("wpd: GetStream returned nil")
		}
		defer release(stream)

		buf := make([]byte, 64<<10)
		var total int64
		for {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			var n uint32
			hr := comCall(stream, streamRead,
				uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&n)))
			runtime.KeepAlive(buf)
			runtime.KeepAlive(&n)
			if err := hresultErr("IStream::Read", hr); err != nil {
				return total, err
			}
			if n == 0 {
				break
			}
			if int(n) > len(buf) {
				return total, fmt.Errorf("wpd: IStream::Read returned %d bytes", n)
			}
			if _, err := w.Write(buf[:n]); err != nil {
				return total, err
			}
			total += int64(n)
		}
		return total, nil
	})
	if err != nil {
		if n, ok := res.(int64); ok {
			return n, err
		}
		return 0, err
	}
	return res.(int64), nil
}

// Enumerate lists connected WPD devices. It combines IPortableDeviceManager::
// GetDevices with PnP Configuration Manager present-interface enumeration
// (CM_Get_Device_Interface_List with CM_GET_DEVICE_INTERFACE_LIST_PRESENT) for
// the WPD device interface class, deduplicating by device path. The PnP pass
// ignores stale registry entries for disconnected devices and finds devices
// attached before WPDBusEnum started. Manager metadata (friendly name,
// manufacturer) is used when available; otherwise the friendly name comes from
// the WPD devices registry key and vendor/product/serial are parsed from the
// device path.
func Enumerate(ctx context.Context) ([]DeviceInfo, error) {
	res, err := runCOM(ctx, func() (any, error) {
		var out []DeviceInfo
		seen := make(map[string]bool)
		managerErr := enumerateManager(&out, seen)
		ifaceErr := enumeratePresentInterfaces(&out, seen)
		if len(out) == 0 && managerErr != nil && ifaceErr != nil {
			return nil, managerErr
		}
		sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].ID) < strings.ToLower(out[j].ID) })
		if out == nil {
			out = []DeviceInfo{}
		}
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	return res.([]DeviceInfo), nil
}

func enumerateManager(out *[]DeviceInfo, seen map[string]bool) error {
	mgr, err := createInstance(&clsidPortableDeviceManager, &iidPortableDeviceManager)
	if err != nil {
		return err
	}
	defer release(mgr)
	comCall(mgr, 4) // RefreshDeviceList (best effort)
	var idsPtr uintptr
	var count uint32
	hr := comCall(mgr, managerGetDevices, uintptr(unsafe.Pointer(&idsPtr)), uintptr(unsafe.Pointer(&count)))
	runtime.KeepAlive(&idsPtr)
	runtime.KeepAlive(&count)
	if err := hresultErr("PortableDeviceManager::GetDevices", hr); err != nil {
		return err
	}
	for i := uint32(0); i < count; i++ {
		idp := *(*uintptr)(unsafe.Pointer(idsPtr + uintptr(i)*unsafe.Sizeof(uintptr(0))))
		id := utf16PtrToString(idp)
		if id == "" {
			coTaskMemFree(idp)
			continue
		}
		friendly := managerString(mgr, managerFriendlyName, idp)
		manufacturer := managerString(mgr, managerManufacturer, idp)
		description := managerString(mgr, managerDescription, idp)
		coTaskMemFree(idp)
		key := strings.ToLower(id)
		if seen[key] {
			continue
		}
		seen[key] = true
		vendor, product, serial := parsePnPID(id)
		prod := friendly
		if prod == "" {
			prod = description
		}
		*out = append(*out, DeviceInfo{
			ID:           id,
			VendorID:     vendor,
			ProductID:    product,
			Manufacturer: manufacturer,
			Product:      prod,
			Serial:       serial,
		})
	}
	coTaskMemFree(idsPtr)
	return nil
}

func managerString(mgr uintptr, method int, idPtr uintptr) string {
	buf := make([]uint16, 512)
	size := uint32(len(buf))
	hr := comCall(mgr, method, idPtr, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	runtime.KeepAlive(buf)
	runtime.KeepAlive(idPtr)
	runtime.KeepAlive(&size)
	if hr == 0x8007007a && size > 0 { // ERROR_INSUFFICIENT_BUFFER
		buf = make([]uint16, size+1)
		size = uint32(len(buf))
		hr = comCall(mgr, method, idPtr, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
		runtime.KeepAlive(buf)
		runtime.KeepAlive(&size)
	}
	if failed(hr) {
		return ""
	}
	n := int(size)
	if n > len(buf) {
		n = len(buf)
	}
	if n > 0 && buf[n-1] == 0 {
		n--
	}
	return syscall.UTF16ToString(buf[:n])
}

// enumeratePresentInterfaces asks PnP Configuration Manager for present WPD
// device interfaces. This filters out stale registry entries for disconnected
// devices and works even when WPDBusEnum did not register the device.
func enumeratePresentInterfaces(out *[]DeviceInfo, seen map[string]bool) error {
	var size uint32
	r, _, _ := procCMGetInterfaceSize.Call(
		uintptr(unsafe.Pointer(&size)),
		uintptr(unsafe.Pointer(&wpdDeviceInterfaceGUIDVal)),
		0, 0) // CM_GET_DEVICE_INTERFACE_LIST_PRESENT
	runtime.KeepAlive(&size)
	runtime.KeepAlive(&wpdDeviceInterfaceGUIDVal)
	if uint32(r) != 0 || size == 0 {
		return fmt.Errorf("wpd: CM_Get_Device_Interface_List_Size failed (0x%x)", uint32(r))
	}
	buf := make([]uint16, size+2)
	r, _, _ = procCMGetInterfaceList.Call(
		uintptr(unsafe.Pointer(&wpdDeviceInterfaceGUIDVal)),
		0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)), 0)
	runtime.KeepAlive(&wpdDeviceInterfaceGUIDVal)
	runtime.KeepAlive(buf)
	if uint32(r) != 0 {
		return fmt.Errorf("wpd: CM_Get_Device_Interface_List failed (0x%x)", uint32(r))
	}
	// Multi-string: NUL-separated interface paths ending with an empty string.
	for i := 0; i < len(buf); {
		if buf[i] == 0 {
			break
		}
		j := i
		for j < len(buf) && buf[j] != 0 {
			j++
		}
		path := syscall.UTF16ToString(buf[i:j])
		i = j + 1
		if path == "" {
			continue
		}
		key := strings.ToLower(path)
		if seen[key] {
			continue
		}
		seen[key] = true
		vendor, product, serial := parsePnPID(path)
		friendly := ""
		if k := registryKeyForInterface(path); k != "" {
			friendly = registryFriendlyName(k)
		}
		*out = append(*out, DeviceInfo{
			ID:        path,
			VendorID:  vendor,
			ProductID: product,
			Product:   friendly,
			Serial:    serial,
		})
	}
	return nil
}

func registryKeyForInterface(path string) string {
	s := strings.TrimPrefix(path, `\\?\`)
	if i := strings.Index(s, "#{"); i >= 0 {
		return s[:i]
	}
	return ""
}

func registryFriendlyName(keyName string) string {
	base, err := syscall.UTF16PtrFromString(`SOFTWARE\Microsoft\Windows Portable Devices\Devices`)
	if err != nil {
		return ""
	}
	var root syscall.Handle
	if err := syscall.RegOpenKeyEx(syscall.HKEY_LOCAL_MACHINE, base, 0, syscall.KEY_READ|syscall.KEY_WOW64_64KEY, &root); err != nil {
		return ""
	}
	defer syscall.RegCloseKey(root)
	kp, err := syscall.UTF16PtrFromString(keyName)
	if err != nil {
		return ""
	}
	var kh syscall.Handle
	if err := syscall.RegOpenKeyEx(root, kp, 0, syscall.KEY_READ, &kh); err != nil {
		return ""
	}
	defer syscall.RegCloseKey(kh)
	return regQueryString(kh, "FriendlyName")
}

func regQueryString(key syscall.Handle, name string) string {
	np, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return ""
	}
	buf := make([]byte, 2048)
	n := uint32(len(buf))
	var typ uint32
	if err := syscall.RegQueryValueEx(key, np, nil, &typ, &buf[0], &n); err != nil {
		return ""
	}
	if typ != syscall.REG_SZ && typ != syscall.REG_EXPAND_SZ {
		return ""
	}
	u16 := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[0])), n/2)
	return syscall.UTF16ToString(u16)
}

func parsePnPID(id string) (vendor, product uint16, serial string) {
	s := strings.ToLower(strings.TrimPrefix(id, `\\?\`))
	if i := strings.Index(s, "vid_"); i >= 0 && len(s) >= i+8 {
		if v, err := parseHex4(s[i+4 : i+8]); err == nil {
			vendor = v
		}
	}
	if i := strings.Index(s, "pid_"); i >= 0 && len(s) >= i+8 {
		if v, err := parseHex4(s[i+4 : i+8]); err == nil {
			product = v
		}
	}
	parts := strings.Split(s, "#")
	if len(parts) >= 3 && !strings.HasPrefix(parts[2], "{") {
		serial = parts[2]
	}
	return
}

func parseHex4(s string) (uint16, error) {
	var v uint16
	for i := 0; i < 4; i++ {
		c := s[i]
		var d uint16
		switch {
		case c >= '0' && c <= '9':
			d = uint16(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint16(c-'a') + 10
		default:
			return 0, fmt.Errorf("invalid hex")
		}
		v = v<<4 | d
	}
	return v, nil
}
