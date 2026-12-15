package gomtp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/kiltum/gomtp/internal/mtp"
)

// rootParent is the MTP pseudo-handle for a storage's root folder.
// GetObjectHandles(0) returns all objects in the storage (not root children),
// and devices such as ONYX BOOX reject object handle 0 as a parent for
// SendObjectInfo, so root is translated to 0xFFFFFFFF on the wire while the
// public API keeps using 0.
const rootParent uint32 = 0xffffffff

func canonicalParent(parent uint32) uint32 {
	if parent == 0 || parent == rootParent {
		return rootParent
	}
	return parent
}

func publicParent(parent uint32) uint32 {
	if parent == rootParent {
		return 0
	}
	return parent
}

// usbDriver adapts mtp.Session to the driver interface. Its mutex makes
// multi-command sequences (overwrite check + upload, list, delete) atomic.
type usbDriver struct {
	mu     sync.Mutex
	sess   *mtp.Session
	t      mtp.Transport
	reopen func(ctx context.Context) (mtp.Transport, error)
}

func newUSBDriver(ctx context.Context, t mtp.Transport, reopen func(context.Context) (mtp.Transport, error)) (*usbDriver, error) {
	sess := mtp.NewSession(t)
	if err := sess.Open(ctx); err != nil {
		_ = t.Close()
		return nil, err
	}
	return &usbDriver{sess: sess, t: t, reopen: reopen}, nil
}

func (d *usbDriver) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err1 error
	if d.sess != nil {
		err1 = d.sess.Close(ctx)
	}
	var err2 error
	if d.t != nil {
		err2 = d.t.Close()
	}
	if err1 != nil {
		return err1
	}
	return err2
}

func (d *usbDriver) Storages(ctx context.Context) ([]Storage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ids, err := d.sess.StorageIDs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Storage, 0, len(ids))
	for _, id := range ids {
		info, err := d.sess.StorageInfo(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("storage 0x%x: %w", id, err)
		}
		name := info.Description
		if name == "" {
			name = info.VolumeLabel
		}
		if name == "" {
			name = fmt.Sprintf("Storage 0x%x", id)
		}
		out = append(out, Storage{
			ID:        id,
			Name:      name,
			MaxBytes:  info.MaxCapacity,
			FreeBytes: info.FreeSpace,
		})
	}
	return out, nil
}

func toObject(oi *mtp.ObjectInfo) Object {
	return Object{
		Parent:    publicParent(oi.ParentObject),
		StorageID: oi.StorageID,
		Name:      oi.Filename,
		IsDir:     oi.IsDir(),
		Size:      int64(oi.ObjectCompressedSize),
		Modified:  oi.ModificationDate,
	}
}

func (d *usbDriver) List(ctx context.Context, storageID, parentHandle uint32) ([]Object, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	handles, err := d.sess.ObjectHandles(ctx, storageID, canonicalParent(parentHandle))
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(handles))
	for _, h := range handles {
		oi, err := d.sess.ObjectInfo(ctx, h)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				// Object disappeared between listing and lookup.
				continue
			}
			return nil, fmt.Errorf("object 0x%x: %w", h, err)
		}
		obj := toObject(oi)
		obj.Handle = h
		out = append(out, obj)
	}
	return out, nil
}

func (d *usbDriver) findChild(ctx context.Context, storageID, parentHandle uint32, name string) (*Object, error) {
	handles, err := d.sess.ObjectHandles(ctx, storageID, canonicalParent(parentHandle))
	if err != nil {
		return nil, err
	}
	for _, h := range handles {
		oi, err := d.sess.ObjectInfo(ctx, h)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("object 0x%x: %w", h, err)
		}
		if oi.Filename == name {
			obj := toObject(oi)
			obj.Handle = h
			return &obj, nil
		}
	}
	return nil, nil
}

func validateName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("%w: invalid object name %q", ErrInvalidArgument, name)
	}
	return nil
}

func (d *usbDriver) Mkdir(ctx context.Context, storageID, parentHandle uint32, name string) (Object, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	parent := canonicalParent(parentHandle)
	now := time.Now()
	info := &mtp.ObjectInfo{
		StorageID:        storageID,
		ObjectFormat:     mtp.ObjectFormatAssociation,
		ParentObject:     parent,
		AssociationType:  mtp.AssociationTypeGenericFolder,
		Filename:         name,
		CaptureDate:      now,
		ModificationDate: now,
	}
	handle, err := d.sess.SendObjectInfo(ctx, storageID, parent, info)
	if err != nil {
		return Object{}, err
	}
	return Object{
		Handle:    handle,
		Parent:    publicParent(parentHandle),
		StorageID: storageID,
		Name:      name,
		IsDir:     true,
		Modified:  now,
	}, nil
}

func (d *usbDriver) Upload(ctx context.Context, storageID, parentHandle uint32, name string, r io.Reader, size int64, overwrite bool) (Object, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// MTP SendObjectInfo needs the size up front and the container length is
	// 32-bit; 4 GiB+ uploads need the 64-bit extension (not implemented yet).
	if size > int64(0xffffffff-12) {
		return Object{}, fmt.Errorf("%w: file larger than 4 GiB", ErrUnsupported)
	}
	// Pre-read the first chunk before creating (or replacing) anything, so an
	// immediate reader error leaves the device untouched and does not delete an
	// existing file chosen for overwrite.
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
	existing, err := d.findChild(ctx, storageID, parentHandle, name)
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
		if err := d.sess.DeleteObject(ctx, existing.Handle); err != nil {
			return Object{}, fmt.Errorf("overwrite %q: delete existing: %w", name, err)
		}
	}
	parent := canonicalParent(parentHandle)
	now := time.Now()
	info := &mtp.ObjectInfo{
		StorageID:            storageID,
		ObjectFormat:         mtp.ObjectFormatUndefined,
		ParentObject:         parent,
		ObjectCompressedSize: uint64(size),
		Filename:             name,
		CaptureDate:          now,
		ModificationDate:     now,
	}
	handle, err := d.sess.SendObjectInfo(ctx, storageID, parent, info)
	if err != nil {
		return Object{}, err
	}
	if err := d.sess.SendObject(ctx, r, size); err != nil {
		d.cleanupFailedUpload(handle)
		return Object{}, err
	}
	return Object{
		Handle:    handle,
		Parent:    publicParent(parentHandle),
		StorageID: storageID,
		Name:      name,
		Size:      size,
		Modified:  now,
	}, nil
}

// cleanupFailedUpload removes the object created by SendObjectInfo when the
// data phase failed (reader error, transport error, or device rejection).
// If the session is desynchronized mid-data-phase, it drops the transport and
// reopens the device before deleting, so the device stays usable.
func (d *usbDriver) cleanupFailedUpload(handle uint32) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !d.sess.Broken() {
		err := d.sess.DeleteObject(ctx, handle)
		if err == nil || errors.Is(err, ErrNotFound) {
			return
		}
		if !errors.Is(err, ErrDisconnected) && !errors.Is(err, ErrTimeout) && !errors.Is(err, mtp.ErrMalformed) {
			return
		}
	}
	if d.t != nil {
		_ = d.t.Close()
	}
	if d.reopen == nil {
		return
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	t2, err := d.reopen(ctx2)
	if err != nil {
		return
	}
	sess2 := mtp.NewSession(t2)
	if err := sess2.Open(ctx2); err != nil {
		_ = t2.Close()
		return
	}
	// Best effort: the reserved object may not exist on every device.
	_ = sess2.DeleteObject(ctx2, handle)
	d.sess = sess2
	d.t = t2
}

func (d *usbDriver) Download(ctx context.Context, objectHandle uint32, w io.Writer) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if w == nil {
		return 0, fmt.Errorf("%w: nil writer", ErrInvalidArgument)
	}
	return d.sess.GetObject(ctx, objectHandle, w)
}

func (d *usbDriver) Delete(ctx context.Context, objectHandle uint32) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	oi, err := d.sess.ObjectInfo(ctx, objectHandle)
	if err != nil {
		return err
	}
	if oi.IsDir() {
		children, err := d.sess.ObjectHandles(ctx, oi.StorageID, objectHandle)
		if err != nil {
			return err
		}
		if len(children) > 0 {
			return fmt.Errorf("%w: object 0x%x is a directory with %d entries", ErrDirNotEmpty, objectHandle, len(children))
		}
	}
	return d.sess.DeleteObject(ctx, objectHandle)
}
