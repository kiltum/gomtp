//go:build windows

package wpd

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"github.com/kiltum/gomtp/internal/mtp"
)

type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

func (g guid) String() string {
	return fmt.Sprintf("%08x-%04x-%04x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		g.Data1, g.Data2, g.Data3, g.Data4[0], g.Data4[1], g.Data4[2], g.Data4[3],
		g.Data4[4], g.Data4[5], g.Data4[6], g.Data4[7])
}

func (g guid) equal(o guid) bool {
	return g.Data1 == o.Data1 && g.Data2 == o.Data2 && g.Data3 == o.Data3 && g.Data4 == o.Data4
}

type propertyKey struct {
	fmtid guid
	pid   uint32
}

// propVariant matches the 64-bit Windows PROPVARIANT header layout: an 8-byte
// type/reserved prefix followed by a 16-byte union. We only read/write string,
// date, and filetime members.
type propVariant struct {
	vt         uint16
	r1, r2, r3 uint16
	val1       uintptr
	val2       uintptr
}

const (
	vtDate     = 7
	vtLpwstr   = 31
	vtFiletime = 64
)

var (
	procCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")
	procCoTaskMemFree    = ole32.NewProc("CoTaskMemFree")
	procCoTaskMemAlloc   = ole32.NewProc("CoTaskMemAlloc")
	procPropVariantClear = ole32.NewProc("PropVariantClear")
)

var ole32 = syscall.NewLazyDLL("ole32.dll")

// WPD CLSIDs and IIDs.
var (
	clsidPortableDeviceManager = guid{0x0af10cec, 0x2ecd, 0x4b92, [8]byte{0x95, 0x81, 0x34, 0xf6, 0xae, 0x06, 0x37, 0xf3}}
	iidPortableDeviceManager   = guid{0xa1567595, 0x4c2f, 0x4574, [8]byte{0xa6, 0xfa, 0xec, 0xef, 0x91, 0x7b, 0x9a, 0x40}}
	clsidPortableDevice        = guid{0x728a21c5, 0x3d9e, 0x48d7, [8]byte{0x98, 0x10, 0x86, 0x48, 0x48, 0xf0, 0xf4, 0x04}}
	clsidPortableDeviceFTM     = guid{0xf7c0039a, 0x4762, 0x488a, [8]byte{0xb4, 0xb3, 0x76, 0x0e, 0xf9, 0xa1, 0xba, 0x9b}}
	iidPortableDevice          = guid{0x625e2df8, 0x6392, 0x4cf0, [8]byte{0x9a, 0xd1, 0x3c, 0xfa, 0x5f, 0x17, 0x77, 0x5c}}
	iidPortableDeviceContent   = guid{0x6a96ed84, 0x7c73, 0x4480, [8]byte{0x99, 0x38, 0xbf, 0x5a, 0xf4, 0x77, 0xd4, 0x26}}
	iidPortableDeviceProps     = guid{0x7f6d695c, 0x03df, 0x4439, [8]byte{0xa8, 0x09, 0x59, 0x26, 0x6b, 0xee, 0xe3, 0xa6}}
	iidPortableDeviceResources = guid{0xfd8878ac, 0xd841, 0x4d17, [8]byte{0x89, 0x1c, 0xe6, 0x82, 0x9c, 0xdb, 0x69, 0x34}}
	iidPortableDeviceCaps      = guid{0x2c8c6dbf, 0xe3dc, 0x4061, [8]byte{0xbe, 0xcc, 0x85, 0x42, 0xe8, 0x10, 0xd1, 0x26}}
	clsidPortableDeviceValues  = guid{0x0c15d503, 0xd017, 0x47ce, [8]byte{0x90, 0x16, 0x7b, 0x3f, 0x97, 0x87, 0x21, 0xcc}}
	iidPortableDeviceValues    = guid{0x6848f6f2, 0x3155, 0x4f86, [8]byte{0xb6, 0xf5, 0x26, 0x3e, 0xee, 0xab, 0x31, 0x43}}
	clsidPropVariantCollection = guid{0x08a99e2f, 0x6d6d, 0x4b80, [8]byte{0xaf, 0x5a, 0xba, 0xf2, 0xbc, 0xbe, 0x4c, 0xb9}}
	iidPropVariantCollection   = guid{0x89b2e422, 0x4f1b, 0x4316, [8]byte{0xbc, 0xef, 0xa4, 0x4a, 0xfe, 0xa8, 0x3e, 0xb3}}
)

// WPD content type GUIDs, formats, and functional category GUIDs.
var (
	wpdContentTypeFolder         = guid{0x27e2e392, 0xa111, 0x48e0, [8]byte{0xab, 0x0c, 0xe1, 0x77, 0x05, 0xa0, 0x5f, 0x85}}
	wpdContentTypeGenericFile    = guid{0x0085e0a6, 0x8d34, 0x45d7, [8]byte{0xbc, 0x5c, 0x44, 0x7e, 0x59, 0xc7, 0x3d, 0x48}}
	wpdFormatPropertiesOnly      = guid{0x30010000, 0xae6c, 0x4804, [8]byte{0x98, 0xba, 0xc5, 0x7b, 0x46, 0x96, 0x5f, 0xe7}}
	wpdFormatUnspecified         = guid{0x30000000, 0xae6c, 0x4804, [8]byte{0x98, 0xba, 0xc5, 0x7b, 0x46, 0x96, 0x5f, 0xe7}}
	wpdFunctionalCategoryStorage = guid{0x23f05bbc, 0x15de, 0x4c2a, [8]byte{0xa5, 0x5b, 0xa9, 0xaf, 0x5c, 0xe4, 0x12, 0xef}}
)

const wpdDeviceInterfaceGUID = "{6ac27878-a6fa-4155-ba85-f98f491d4f33}"

var wpdDeviceInterfaceGUIDVal = guid{0x6ac27878, 0xa6fa, 0x4155, [8]byte{0xba, 0x85, 0xf9, 0x8f, 0x49, 0x1d, 0x4f, 0x33}}

var (
	cfgmgr32               = syscall.NewLazyDLL("cfgmgr32.dll")
	procCMGetInterfaceSize = cfgmgr32.NewProc("CM_Get_Device_Interface_List_SizeW")
	procCMGetInterfaceList = cfgmgr32.NewProc("CM_Get_Device_Interface_ListW")
)

// WPD property keys.
var (
	wpdObjectPropertiesV1   = guid{0xef6b490d, 0x5cd8, 0x437a, [8]byte{0xaf, 0xfc, 0xda, 0x8b, 0x60, 0xee, 0x4a, 0x3c}}
	wpdClientPropertiesV1   = guid{0x204d9f0c, 0x2292, 0x4080, [8]byte{0x9f, 0x42, 0x40, 0x66, 0x4e, 0x70, 0xf8, 0x59}}
	wpdStoragePropertiesV1  = guid{0x01a3057a, 0x74d6, 0x4e80, [8]byte{0xbe, 0xa7, 0xdc, 0x4c, 0x21, 0x2c, 0xe5, 0x0a}}
	wpdDevicePropertiesV1   = guid{0x26d4979a, 0xe643, 0x4626, [8]byte{0x9e, 0x2b, 0x73, 0x6d, 0xc0, 0xc9, 0x2f, 0xdc}}
	wpdResourceDefaultFmtid = guid{0xe81e79be, 0x34f0, 0x41bf, [8]byte{0xb5, 0x3f, 0xf1, 0xa0, 0x6a, 0xe8, 0x78, 0x42}}

	keyClientName         = propertyKey{wpdClientPropertiesV1, 2}
	keyClientMajorVersion = propertyKey{wpdClientPropertiesV1, 3}
	keyClientMinorVersion = propertyKey{wpdClientPropertiesV1, 4}
	keyClientRevision     = propertyKey{wpdClientPropertiesV1, 5}
	keyObjectID           = propertyKey{wpdObjectPropertiesV1, 2}
	keyObjectParentID     = propertyKey{wpdObjectPropertiesV1, 3}
	keyObjectName         = propertyKey{wpdObjectPropertiesV1, 4}
	keyObjectFormat       = propertyKey{wpdObjectPropertiesV1, 6}
	keyObjectContentType  = propertyKey{wpdObjectPropertiesV1, 7}
	keyObjectSize         = propertyKey{wpdObjectPropertiesV1, 11}
	keyObjectOriginalName = propertyKey{wpdObjectPropertiesV1, 12}
	keyObjectDateModified = propertyKey{wpdObjectPropertiesV1, 19}
	keyStorageType        = propertyKey{wpdStoragePropertiesV1, 2}
	keyStorageCapacity    = propertyKey{wpdStoragePropertiesV1, 4}
	keyStorageFreeSpace   = propertyKey{wpdStoragePropertiesV1, 5}
	keyStorageDescription = propertyKey{wpdStoragePropertiesV1, 7}
	keyDeviceManufacturer = propertyKey{wpdDevicePropertiesV1, 7}
	keyDeviceModel        = propertyKey{wpdDevicePropertiesV1, 8}
	keyDeviceSerialNumber = propertyKey{wpdDevicePropertiesV1, 9}
	keyDeviceFriendlyName = propertyKey{wpdDevicePropertiesV1, 12}
	keyResourceDefault    = propertyKey{wpdResourceDefaultFmtid, 0}
)

// COM interface method indices.
const (
	iunknownRelease = 2

	valuesGetValue     = 6
	idxValuesSetString = 7
	idxValuesGetString = 8
	idxValuesSetUint32 = 9
	valuesGetUint32    = 10
	idxValuesSetUint64 = 13
	idxValuesGetUint64 = 14
	valuesSetBool      = 23
	valuesGetBool      = 24
	idxValuesSetGUID   = 27
	idxValuesGetGUID   = 28
	valuesGetAt        = 4
	valuesGetCount     = 3
	collectionGetCount = 3
	collectionGetAt    = 4
	collectionAdd      = 5

	contentEnumObjects      = 3
	contentProperties       = 4
	contentTransfer         = 5
	contentCreateProperties = 6
	contentCreateAndData    = 7
	contentDelete           = 8

	enumNext                 = 3
	propsGetValues           = 5
	resourcesGetStream       = 5
	capsGetFunctionalObjects = 6

	deviceOpen         = 3
	deviceContent      = 5
	deviceCapabilities = 6
	deviceClose        = 8

	managerGetDevices   = 3
	managerFriendlyName = 5
	managerDescription  = 6
	managerManufacturer = 7

	streamRead   = 3
	streamWrite  = 4
	streamCommit = 8
	streamRevert = 9
)

// COM worker: all WPD calls happen on one OS thread so COM pointers created
// there are always used from the thread that initialized the apartment.
type comRequest struct {
	fn   func() (any, error)
	res  any
	err  error
	done chan struct{}
}

var (
	comOnce    sync.Once
	comCh      chan *comRequest
	comReady   = make(chan struct{})
	comInitErr error
)

func comWorker() {
	runtime.LockOSThread()
	r, _, _ := procCoInitializeEx.Call(0, 0) // COINIT_MULTITHREADED
	hr := uint32(r)
	if failed(hr) && hr != 0x80010106 { // RPC_E_CHANGED_MODE
		comInitErr = fmt.Errorf("wpd: CoInitializeEx failed (HRESULT 0x%08x)", hr)
		close(comReady)
		for req := range comCh {
			req.err = comInitErr
			close(req.done)
		}
		return
	}
	close(comReady)
	for req := range comCh {
		req.res, req.err = req.fn()
		close(req.done)
	}
}

func runCOM(ctx context.Context, fn func() (any, error)) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	comOnce.Do(func() {
		comCh = make(chan *comRequest)
		go comWorker()
	})
	select {
	case <-comReady:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if comInitErr != nil {
		return nil, comInitErr
	}
	req := &comRequest{fn: fn, done: make(chan struct{})}
	select {
	case comCh <- req:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-req.done:
		return req.res, req.err
	case <-ctx.Done():
		// Wait for the worker to finish so captured buffers stay valid.
		<-req.done
		return nil, ctx.Err()
	}
}

func failed(hr uint32) bool { return int32(hr) < 0 }

func hresultErr(op string, hr uint32) error {
	if !failed(hr) {
		return nil
	}
	switch hr {
	case 0x80070002, 0x80070003, 0x80070490, 0x800a0003, 0x800a0004:
		return fmt.Errorf("%w: %s (HRESULT 0x%08x)", mtp.ErrNotFound, op, hr)
	case 0x80070005:
		return fmt.Errorf("%w: %s (HRESULT 0x%08x)", mtp.ErrPermission, op, hr)
	case 0x80070020, 0x80070021, 0x800700aa:
		return fmt.Errorf("%w: %s (HRESULT 0x%08x)", mtp.ErrDeviceBusy, op, hr)
	case 0x80070070, 0x80070027:
		return fmt.Errorf("%w: %s (HRESULT 0x%08x)", mtp.ErrStorageFull, op, hr)
	case 0x8007001f, 0x80070015, 0x8007048f, 0x800a0002:
		return fmt.Errorf("%w: %s (HRESULT 0x%08x)", mtp.ErrDisconnected, op, hr)
	case 0x800705b4, 0x800a0006:
		return fmt.Errorf("%w: %s (HRESULT 0x%08x)", mtp.ErrTimeout, op, hr)
	default:
		return fmt.Errorf("wpd: %s failed (HRESULT 0x%08x)", op, hr)
	}
}

func comCall(obj uintptr, idx int, args ...uintptr) uint32 {
	vt := *(*uintptr)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Pointer(vt + uintptr(idx)*unsafe.Sizeof(uintptr(0))))
	a := make([]uintptr, 0, len(args)+1)
	a = append(a, obj)
	a = append(a, args...)
	r, _, _ := syscall.SyscallN(fn, a...)
	return uint32(r)
}

func release(obj uintptr) {
	if obj != 0 {
		comCall(obj, iunknownRelease)
	}
}

func createInstance(clsid, iid *guid) (uintptr, error) {
	var out uintptr
	r, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(clsid)), 0, 0x17,
		uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(clsid)
	runtime.KeepAlive(iid)
	runtime.KeepAlive(&out)
	if err := hresultErr("CoCreateInstance", uint32(r)); err != nil {
		return 0, err
	}
	if out == 0 {
		return 0, fmt.Errorf("wpd: CoCreateInstance returned nil")
	}
	return out, nil
}

func utf16PtrToString(p uintptr) string {
	if p == 0 {
		return ""
	}
	n := 0
	for *(*uint16)(unsafe.Pointer(p + uintptr(n)*2)) != 0 {
		n++
	}
	if n == 0 {
		return ""
	}
	b := make([]uint16, n)
	for i := range b {
		b[i] = *(*uint16)(unsafe.Pointer(p + uintptr(i)*2))
	}
	return syscall.UTF16ToString(b)
}

func coTaskMemFree(p uintptr) {
	if p != 0 {
		procCoTaskMemFree.Call(p)
	}
}

func utf16Ptr(s string) (*uint16, error) {
	return syscall.UTF16PtrFromString(s)
}

func propVariantClear(pv *propVariant) {
	if pv != nil {
		procPropVariantClear.Call(uintptr(unsafe.Pointer(pv)))
		runtime.KeepAlive(pv)
	}
}

// IPortableDeviceValues helpers.

func valuesGetString(vals uintptr, key *propertyKey) (string, error) {
	var p uintptr
	hr := comCall(vals, idxValuesGetString, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&p)))
	runtime.KeepAlive(key)
	runtime.KeepAlive(&p)
	if err := hresultErr("GetStringValue", hr); err != nil {
		return "", err
	}
	s := utf16PtrToString(p)
	coTaskMemFree(p)
	return s, nil
}

func valuesGetUint64(vals uintptr, key *propertyKey) (uint64, error) {
	var v uint64
	hr := comCall(vals, idxValuesGetUint64, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&v)))
	runtime.KeepAlive(key)
	runtime.KeepAlive(&v)
	if err := hresultErr("GetUnsignedLargeIntegerValue", hr); err != nil {
		return 0, err
	}
	return v, nil
}

func valuesGetGUID(vals uintptr, key *propertyKey) (guid, error) {
	var g guid
	hr := comCall(vals, idxValuesGetGUID, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&g)))
	runtime.KeepAlive(key)
	runtime.KeepAlive(&g)
	if err := hresultErr("GetGuidValue", hr); err != nil {
		return guid{}, err
	}
	return g, nil
}

func valuesSetString(vals uintptr, key *propertyKey, value string) error {
	p, err := utf16Ptr(value)
	if err != nil {
		return err
	}
	hr := comCall(vals, idxValuesSetString, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(p)))
	runtime.KeepAlive(key)
	runtime.KeepAlive(p)
	return hresultErr("SetStringValue", hr)
}

func valuesSetUint32(vals uintptr, key *propertyKey, value uint32) error {
	hr := comCall(vals, idxValuesSetUint32, uintptr(unsafe.Pointer(key)), uintptr(value))
	runtime.KeepAlive(key)
	return hresultErr("SetUnsignedIntegerValue", hr)
}

func valuesSetUint64(vals uintptr, key *propertyKey, value uint64) error {
	hr := comCall(vals, idxValuesSetUint64, uintptr(unsafe.Pointer(key)), uintptr(value))
	runtime.KeepAlive(key)
	return hresultErr("SetUnsignedLargeIntegerValue", hr)
}

func valuesSetGUID(vals uintptr, key *propertyKey, value *guid) error {
	hr := comCall(vals, idxValuesSetGUID, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(value)))
	runtime.KeepAlive(key)
	runtime.KeepAlive(value)
	return hresultErr("SetGuidValue", hr)
}

// PropVariantCollection helpers.

func newStringCollection() (uintptr, error) {
	return createInstance(&clsidPropVariantCollection, &iidPropVariantCollection)
}

func collectionAddString(coll uintptr, s string) error {
	u, err := syscall.UTF16FromString(s)
	if err != nil {
		return err
	}
	size := uintptr(len(u) * 2)
	ptr, _, _ := procCoTaskMemAlloc.Call(size)
	if ptr == 0 {
		return fmt.Errorf("wpd: CoTaskMemAlloc failed")
	}
	dst := unsafe.Slice((*uint16)(unsafe.Pointer(ptr)), len(u))
	copy(dst, u)
	pv := propVariant{vt: vtLpwstr, val1: ptr}
	hr := comCall(coll, collectionAdd, uintptr(unsafe.Pointer(&pv)))
	runtime.KeepAlive(&pv)
	runtime.KeepAlive(dst)
	runtime.KeepAlive(u)
	coTaskMemFree(ptr)
	return hresultErr("PropVariantCollection::Add", hr)
}

func collectionStrings(coll uintptr) ([]string, error) {
	var n uint32
	hr := comCall(coll, collectionGetCount, uintptr(unsafe.Pointer(&n)))
	runtime.KeepAlive(&n)
	if err := hresultErr("PropVariantCollection::GetCount", hr); err != nil {
		return nil, err
	}
	out := make([]string, 0, n)
	for i := uint32(0); i < n; i++ {
		var pv propVariant
		hr := comCall(coll, collectionGetAt, uintptr(i), uintptr(unsafe.Pointer(&pv)))
		runtime.KeepAlive(&pv)
		if err := hresultErr("PropVariantCollection::GetAt", hr); err != nil {
			return out, err
		}
		if pv.vt == vtLpwstr {
			out = append(out, utf16PtrToString(pv.val1))
		}
		propVariantClear(&pv)
	}
	return out, nil
}
