//go:build windows

package gomtp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"sync"

	"github.com/kiltum/gomtp/backend/wpd"
)

func platformEnumerate(ctx context.Context) ([]DeviceInfo, error) {
	devs, err := wpd.Enumerate(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]DeviceInfo, 0, len(devs))
	for _, d := range devs {
		out = append(out, DeviceInfo{
			ID:           d.ID,
			VendorID:     d.VendorID,
			ProductID:    d.ProductID,
			Manufacturer: d.Manufacturer,
			Product:      d.Product,
			Serial:       d.Serial,
		})
	}
	return out, nil
}

func platformOpen(ctx context.Context, info DeviceInfo) (driver, error) {
	dev, err := wpd.Open(ctx, info.ID)
	if err != nil {
		return nil, err
	}
	d := &wpdDriver{
		dev:           dev,
		nextStorageID: 0x80000001,
		nextHandle:    0x80000000,
		objByHandle:   make(map[uint32]string),
		handleByObj:   make(map[string]uint32),
	}
	sts, err := dev.Storages(ctx)
	if err != nil {
		_ = dev.Close()
		return nil, fmt.Errorf("enumerate storages: %w", err)
	}
	d.mapStoragesLocked(sts)
	return d, nil
}

type wpdStorageRef struct {
	id       uint32
	objectID string
}

type wpdDriver struct {
	mu       sync.Mutex
	dev      *wpd.Device
	closed   bool
	storages []wpdStorageRef

	nextStorageID uint32
	nextHandle    uint32
	objByHandle   map[uint32]string
	handleByObj   map[string]uint32
}

func (d *wpdDriver) mapStoragesLocked(sts []wpd.Storage) []Storage {
	known := make(map[string]uint32, len(d.storages))
	for _, s := range d.storages {
		known[s.objectID] = s.id
	}
	refs := make([]wpdStorageRef, 0, len(sts))
	out := make([]Storage, 0, len(sts))
	for _, s := range sts {
		id, ok := known[s.ObjectID]
		if !ok {
			if parsed, okParse := parseWPDID(s.ObjectID, 's'); okParse {
				id = parsed
			} else {
				id = d.nextStorageID
				d.nextStorageID++
			}
		}
		refs = append(refs, wpdStorageRef{id: id, objectID: s.ObjectID})
		name := s.Description
		if name == "" {
			name = s.Name
		}
		if name == "" {
			name = fmt.Sprintf("Storage %d", id)
		}
		out = append(out, Storage{
			ID:        id,
			Name:      name,
			MaxBytes:  s.MaxBytes,
			FreeBytes: s.FreeBytes,
		})
	}
	d.storages = refs
	return out
}

func parseWPDID(objID string, prefix byte) (uint32, bool) {
	if len(objID) < 2 || (objID[0] != prefix && objID[0] != prefix-('a'-'A')) {
		return 0, false
	}
	v, err := strconv.ParseUint(objID[1:], 16, 32)
	if err != nil || v == 0 {
		return 0, false
	}
	return uint32(v), true
}

func (d *wpdDriver) storageObjectIDLocked(storageID uint32) (string, error) {
	for _, s := range d.storages {
		if s.id == storageID {
			return s.objectID, nil
		}
	}
	if storageID != 0 && storageID < 0x80000000 {
		return fmt.Sprintf("s%X", storageID), nil
	}
	return "", fmt.Errorf("%w: storage %d", ErrNotFound, storageID)
}

func (d *wpdDriver) parentObjectIDLocked(storageID, parentHandle uint32) (string, error) {
	if parentHandle == 0 || parentHandle == rootParent {
		return d.storageObjectIDLocked(storageID)
	}
	objID, ok := d.objByHandle[parentHandle]
	if !ok {
		if parentHandle != 0 && parentHandle < 0x80000000 {
			return fmt.Sprintf("o%X", parentHandle), nil
		}
		return "", fmt.Errorf("%w: object handle %d", ErrNotFound, parentHandle)
	}
	return objID, nil
}

func (d *wpdDriver) resolveHandleLocked(handle uint32) (string, error) {
	objID, ok := d.objByHandle[handle]
	if !ok {
		if handle != 0 && handle < 0x80000000 {
			return fmt.Sprintf("o%X", handle), nil
		}
		return "", fmt.Errorf("%w: object handle %d", ErrNotFound, handle)
	}
	return objID, nil
}

func (d *wpdDriver) handleForLocked(objID string) uint32 {
	if h, ok := d.handleByObj[objID]; ok {
		return h
	}
	if h, ok := parseWPDID(objID, 'o'); ok {
		d.handleByObj[objID] = h
		if _, used := d.objByHandle[h]; !used {
			d.objByHandle[h] = objID
		}
		return h
	}
	for {
		h := d.nextHandle
		d.nextHandle++
		if _, used := d.objByHandle[h]; used {
			continue
		}
		d.handleByObj[objID] = h
		d.objByHandle[h] = objID
		return h
	}
}

func (d *wpdDriver) removeHandleLocked(objID string) {
	if h, ok := d.handleByObj[objID]; ok {
		delete(d.handleByObj, objID)
		delete(d.objByHandle, h)
	}
}

func (d *wpdDriver) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	if d.dev != nil {
		err := d.dev.Close()
		d.dev = nil
		return err
	}
	return nil
}

func (d *wpdDriver) Storages(ctx context.Context) ([]Storage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.dev == nil {
		return nil, fmt.Errorf("%w: device is closed", ErrDisconnected)
	}
	sts, err := d.dev.Storages(ctx)
	if err != nil {
		return nil, err
	}
	return d.mapStoragesLocked(sts), nil
}

func toWPDObject(handle, parent, storageID uint32, o wpd.Object) Object {
	return Object{
		Handle:    handle,
		Parent:    parent,
		StorageID: storageID,
		Name:      o.Name,
		IsDir:     o.IsDir,
		Size:      o.Size,
		Modified:  o.Modified,
	}
}

func (d *wpdDriver) List(ctx context.Context, storageID, parentHandle uint32) ([]Object, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.dev == nil {
		return nil, fmt.Errorf("%w: device is closed", ErrDisconnected)
	}
	parentObj, err := d.parentObjectIDLocked(storageID, parentHandle)
	if err != nil {
		return nil, err
	}
	items, err := d.dev.List(ctx, parentObj)
	if err != nil {
		return nil, err
	}
	parent := publicParent(parentHandle)
	out := make([]Object, 0, len(items))
	for _, it := range items {
		h := d.handleForLocked(it.ObjectID)
		out = append(out, toWPDObject(h, parent, storageID, it))
	}
	return out, nil
}

func (d *wpdDriver) findChildLocked(ctx context.Context, storageID, parentHandle uint32, parentObj, name string) (*wpd.Object, error) {
	items, err := d.dev.List(ctx, parentObj)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if items[i].Name == name {
			return &items[i], nil
		}
	}
	return nil, nil
}

func (d *wpdDriver) Mkdir(ctx context.Context, storageID, parentHandle uint32, name string) (Object, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.dev == nil {
		return Object{}, fmt.Errorf("%w: device is closed", ErrDisconnected)
	}
	parentObj, err := d.parentObjectIDLocked(storageID, parentHandle)
	if err != nil {
		return Object{}, err
	}
	o, err := d.dev.Mkdir(ctx, parentObj, name)
	if err != nil {
		return Object{}, err
	}
	h := d.handleForLocked(o.ObjectID)
	return Object{
		Handle:    h,
		Parent:    publicParent(parentHandle),
		StorageID: storageID,
		Name:      name,
		IsDir:     true,
		Modified:  o.Modified,
	}, nil
}

func (d *wpdDriver) Upload(ctx context.Context, storageID, parentHandle uint32, name string, r io.Reader, size int64, overwrite bool) (Object, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.dev == nil {
		return Object{}, fmt.Errorf("%w: device is closed", ErrDisconnected)
	}
	parentObj, err := d.parentObjectIDLocked(storageID, parentHandle)
	if err != nil {
		return Object{}, err
	}
	// Pre-read the first chunk before creating/replacing anything, matching the
	// USB driver behavior for immediate reader errors.
	if size > 0 {
		firstWant := int64(64 << 10)
		if firstWant > size {
			firstWant = size
		}
		prefetch := make([]byte, firstWant)
		if _, err := io.ReadFull(r, prefetch); err != nil {
			return Object{}, fmt.Errorf("mtp: reading upload data: %w", err)
		}
		r = io.MultiReader(bytes.NewReader(prefetch), r)
	}
	existing, err := d.findChildLocked(ctx, storageID, parentHandle, parentObj, name)
	if err != nil {
		return Object{}, err
	}
	if existing != nil {
		if !overwrite {
			return Object{}, fmt.Errorf("%w: %q already exists", ErrAlreadyExists, name)
		}
		if existing.IsDir {
			return Object{}, fmt.Errorf("%w: %q is an existing directory", ErrAlreadyExists, name)
		}
		if err := d.dev.Delete(ctx, existing.ObjectID); err != nil {
			return Object{}, fmt.Errorf("overwrite %q: delete existing: %w", name, err)
		}
		d.removeHandleLocked(existing.ObjectID)
	}
	o, err := d.dev.Upload(ctx, parentObj, name, r, size)
	if err != nil {
		return Object{}, err
	}
	h := d.handleForLocked(o.ObjectID)
	return Object{
		Handle:    h,
		Parent:    publicParent(parentHandle),
		StorageID: storageID,
		Name:      name,
		Size:      size,
		Modified:  o.Modified,
	}, nil
}

func (d *wpdDriver) Download(ctx context.Context, objectHandle uint32, w io.Writer) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.dev == nil {
		return 0, fmt.Errorf("%w: device is closed", ErrDisconnected)
	}
	if w == nil {
		return 0, fmt.Errorf("%w: nil writer", ErrInvalidArgument)
	}
	objID, err := d.resolveHandleLocked(objectHandle)
	if err != nil {
		return 0, err
	}
	return d.dev.Download(ctx, objID, w)
}

func (d *wpdDriver) Delete(ctx context.Context, objectHandle uint32) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.dev == nil {
		return fmt.Errorf("%w: device is closed", ErrDisconnected)
	}
	objID, err := d.resolveHandleLocked(objectHandle)
	if err != nil {
		return err
	}
	info, err := d.dev.ObjectInfo(ctx, objID)
	if err != nil {
		return err
	}
	if info.IsDir {
		children, err := d.dev.List(ctx, objID)
		if err != nil {
			return err
		}
		if len(children) > 0 {
			return fmt.Errorf("%w: object 0x%x is a directory with %d entries", ErrDirNotEmpty, objectHandle, len(children))
		}
	}
	if err := d.dev.Delete(ctx, objID); err != nil {
		return err
	}
	d.removeHandleLocked(objID)
	return nil
}
