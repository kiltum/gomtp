package gomtp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func splitRemotePath(remotePath string) ([]string, error) {
	var out []string
	for _, part := range strings.Split(remotePath, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			return nil, fmt.Errorf("%w: remote path %q contains '..'", ErrInvalidArgument, remotePath)
		}
		out = append(out, part)
	}
	return out, nil
}

func rootObject(storageID uint32) Object {
	return Object{StorageID: storageID, IsDir: true}
}

// ResolvePath resolves a slash-separated remote path relative to the storage
// root to an existing object. Leading/trailing slashes, empty components, and
// "." components are ignored; ".." is rejected with ErrInvalidArgument. Names
// are matched exactly (case-sensitive, including spaces and Unicode). An empty
// path (or "/") returns a synthetic root Object with Handle 0.
//
// Each path component is looked up with List, so resolution takes one or more
// round trips per component. Missing components return ErrNotFound; an
// intermediate component that is a file returns an error. The path helpers are
// not atomic against concurrent modifications of the same folders.
func (d *Device) ResolvePath(ctx context.Context, storageID uint32, remotePath string) (Object, error) {
	parts, err := splitRemotePath(remotePath)
	if err != nil {
		return Object{}, err
	}
	if len(parts) == 0 {
		return rootObject(storageID), nil
	}
	parent := rootObject(storageID)
	for i, part := range parts {
		children, err := d.List(ctx, storageID, parent.Handle)
		if err != nil {
			return Object{}, err
		}
		found := false
		for _, child := range children {
			if child.Name != part {
				continue
			}
			if i < len(parts)-1 && !child.IsDir {
				return Object{}, fmt.Errorf("gomtp: resolve %q: %q is not a directory", remotePath, part)
			}
			parent = child
			found = true
			break
		}
		if !found {
			return Object{}, fmt.Errorf("gomtp: resolve %q: %w: %q", remotePath, ErrNotFound, part)
		}
	}
	return parent, nil
}

// EnsureDir resolves remotePath and creates any missing directories along the
// way, returning the final directory Object. An empty path returns the storage
// root (handle 0). It validates each component and stops with an error if an
// existing component with the same name is not a directory. Existing
// directories are reused, so calling EnsureDir repeatedly with the same path is
// safe in sequential use (it is not atomic against concurrent callers).
func (d *Device) EnsureDir(ctx context.Context, storageID uint32, remotePath string) (Object, error) {
	parts, err := splitRemotePath(remotePath)
	if err != nil {
		return Object{}, err
	}
	parent := rootObject(storageID)
	for _, part := range parts {
		children, err := d.List(ctx, storageID, parent.Handle)
		if err != nil {
			return Object{}, err
		}
		var existing *Object
		for i := range children {
			if children[i].Name == part {
				existing = &children[i]
				break
			}
		}
		if existing != nil {
			if !existing.IsDir {
				return Object{}, fmt.Errorf("gomtp: ensure dir %q: %q exists and is not a directory", remotePath, part)
			}
			parent = *existing
			continue
		}
		created, err := d.Mkdir(ctx, storageID, parent.Handle, part)
		if err != nil {
			return Object{}, err
		}
		parent = created
	}
	return parent, nil
}

// UploadPath uploads localPath to remotePath on the device, creating missing
// parent directories with EnsureDir. The remote path must include a file name;
// the local path must be a regular file. Upload options (such as WithOverwrite)
// apply only to the final file upload, not directory creation.
//
// Like other path helpers, it is not atomic with respect to concurrent
// modifications of the same folders. The file size is taken from os.Stat before
// uploading; changing the file while UploadPath runs can cause a transfer
// error.
func (d *Device) UploadPath(ctx context.Context, storageID uint32, remotePath, localPath string, opts ...UploadOption) (Object, error) {
	parts, err := splitRemotePath(remotePath)
	if err != nil {
		return Object{}, err
	}
	if len(parts) == 0 {
		return Object{}, fmt.Errorf("%w: remote path %q has no file name", ErrInvalidArgument, remotePath)
	}
	parentPath := strings.Join(parts[:len(parts)-1], "/")
	parent, err := d.EnsureDir(ctx, storageID, parentPath)
	if err != nil {
		return Object{}, err
	}
	f, err := os.Open(localPath)
	if err != nil {
		return Object{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Object{}, err
	}
	if !st.Mode().IsRegular() {
		return Object{}, fmt.Errorf("%w: %q is not a regular file", ErrInvalidArgument, localPath)
	}
	return d.Upload(ctx, storageID, parent.Handle, parts[len(parts)-1], f, st.Size(), opts...)
}

// DownloadPath downloads objectHandle to localPath, creating missing parent
// directories. It writes to a temporary file in the same directory with mode
// 0644 and renames it into place on success, so an existing localPath is left
// untouched if the download fails (the temporary file is removed).
func (d *Device) DownloadPath(ctx context.Context, objectHandle uint32, localPath string) error {
	dir := filepath.Dir(localPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".gomtp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := d.Download(ctx, objectHandle, tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, localPath); err != nil {
		return err
	}
	return nil
}
