package gomtp

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/kiltum/gomtp/internal/mtp"
)

// usbDriver adapts mtp.Session to the driver interface.
type usbDriver struct {
	sess *mtp.Session
	t    mtp.Transport
}

func newUSBDriver(ctx context.Context, t mtp.Transport) (*usbDriver, error) {
	sess := mtp.NewSession(t)
	if err := sess.Open(ctx); err != nil {
		_ = t.Close()
		return nil, err
	}
	return &usbDriver{sess: sess, t: t}, nil
}

func (d *usbDriver) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err1 := d.sess.Close(ctx)
	err2 := d.t.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

func (d *usbDriver) Storages(ctx context.Context) ([]Storage, error) {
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
		Parent:    oi.ParentObject,
		StorageID: oi.StorageID,
		Name:      oi.Filename,
		IsDir:     oi.IsDir(),
		Size:      int64(oi.ObjectCompressedSize),
		Modified:  oi.ModificationDate,
	}
}

func (d *usbDriver) List(ctx context.Context, storageID, parentHandle uint32) ([]Object, error) {
	handles, err := d.sess.ObjectHandles(ctx, storageID, parentHandle)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(handles))
	for _, h := range handles {
		oi, err := d.sess.ObjectInfo(ctx, h)
		if err != nil {
			return nil, fmt.Errorf("object 0x%x: %w", h, err)
		}
		obj := toObject(oi)
		obj.Handle = h
		out = append(out, obj)
	}
	return out, nil
}

func validateName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("%w: invalid object name %q", ErrInvalidArgument, name)
	}
	return nil
}

func (d *usbDriver) Mkdir(ctx context.Context, storageID, parentHandle uint32, name string) (Object, error) {
	now := time.Now()
	info := &mtp.ObjectInfo{
		StorageID:        storageID,
		ObjectFormat:     mtp.ObjectFormatAssociation,
		ParentObject:     parentHandle,
		AssociationType:  mtp.AssociationTypeGenericFolder,
		Filename:         name,
		CaptureDate:      now,
		ModificationDate: now,
	}
	handle, err := d.sess.SendObjectInfo(ctx, storageID, parentHandle, info)
	if err != nil {
		return Object{}, err
	}
	return Object{
		Handle:    handle,
		Parent:    parentHandle,
		StorageID: storageID,
		Name:      name,
		IsDir:     true,
		Modified:  now,
	}, nil
}

func (d *usbDriver) Upload(ctx context.Context, storageID, parentHandle uint32, name string, r io.Reader, size int64) (Object, error) {
	// MTP SendObjectInfo needs the size up front and the container length is
	// 32-bit; 4 GiB+ uploads need the 64-bit extension (not implemented yet).
	if size > int64(0xffffffff-12) {
		return Object{}, fmt.Errorf("%w: file larger than 4 GiB", ErrUnsupported)
	}
	now := time.Now()
	info := &mtp.ObjectInfo{
		StorageID:            storageID,
		ObjectFormat:         mtp.ObjectFormatUndefined,
		ParentObject:         parentHandle,
		ObjectCompressedSize: uint64(size),
		Filename:             name,
		CaptureDate:          now,
		ModificationDate:     now,
	}
	handle, err := d.sess.SendObjectInfo(ctx, storageID, parentHandle, info)
	if err != nil {
		return Object{}, err
	}
	if err := d.sess.SendObject(ctx, r, size); err != nil {
		return Object{}, err
	}
	return Object{
		Handle:    handle,
		Parent:    parentHandle,
		StorageID: storageID,
		Name:      name,
		Size:      size,
		Modified:  now,
	}, nil
}

func (d *usbDriver) Download(ctx context.Context, objectHandle uint32, w io.Writer) (int64, error) {
	if w == nil {
		return 0, fmt.Errorf("%w: nil writer", ErrInvalidArgument)
	}
	return d.sess.GetObject(ctx, objectHandle, w)
}

func (d *usbDriver) Delete(ctx context.Context, objectHandle uint32) error {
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
