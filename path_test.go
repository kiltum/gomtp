package gomtp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// memDriver is a small in-memory driver used to test path helpers and the
// public Device wrapper without hardware.
type memDriver struct {
	mu       sync.Mutex
	nextID   uint32
	objects  map[uint32]*Object
	children map[uint32][]uint32 // parent -> handles
	data     map[uint32][]byte
	failGet  error
	closed   bool
}

func newMemDriver() *memDriver {
	return &memDriver{
		nextID:   1,
		objects:  map[uint32]*Object{},
		children: map[uint32][]uint32{},
		data:     map[uint32][]byte{},
	}
}

func (m *memDriver) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func (m *memDriver) Storages(ctx context.Context) ([]Storage, error) {
	return []Storage{{ID: 1, Name: "Internal", MaxBytes: 100, FreeBytes: 50}}, nil
}

func (m *memDriver) List(ctx context.Context, storageID, parent uint32) ([]Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Object
	for _, h := range m.children[parent] {
		o := *m.objects[h]
		out = append(out, o)
	}
	return out, nil
}

func (m *memDriver) Mkdir(ctx context.Context, storageID, parent uint32, name string) (Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.nextID
	m.nextID++
	o := &Object{Handle: h, Parent: parent, StorageID: storageID, Name: name, IsDir: true}
	m.objects[h] = o
	m.children[parent] = append(m.children[parent], h)
	return *o, nil
}

func (m *memDriver) Upload(ctx context.Context, storageID, parent uint32, name string, r io.Reader, size int64, overwrite bool) (Object, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return Object{}, err
	}
	if int64(len(b)) != size {
		return Object{}, fmt.Errorf("size mismatch: read %d want %d", len(b), size)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range m.children[parent] {
		o := m.objects[h]
		if o.Name != name {
			continue
		}
		if !overwrite || o.IsDir {
			return Object{}, fmt.Errorf("%w: %q", ErrAlreadyExists, name)
		}
		delete(m.objects, h)
		delete(m.data, h)
		siblings := m.children[parent]
		for i, sh := range siblings {
			if sh == h {
				m.children[parent] = append(siblings[:i], siblings[i+1:]...)
				break
			}
		}
		break
	}
	h := m.nextID
	m.nextID++
	o := &Object{Handle: h, Parent: parent, StorageID: storageID, Name: name, Size: size}
	m.objects[h] = o
	m.children[parent] = append(m.children[parent], h)
	m.data[h] = b
	return *o, nil
}

func (m *memDriver) Download(ctx context.Context, handle uint32, w io.Writer) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failGet != nil {
		return 0, m.failGet
	}
	b, ok := m.data[handle]
	if !ok {
		return 0, fmt.Errorf("%w: no data for handle %d", ErrNotFound, handle)
	}
	n, err := w.Write(b)
	return int64(n), err
}

func (m *memDriver) Delete(ctx context.Context, handle uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[handle]
	if !ok {
		return ErrNotFound
	}
	if o.IsDir && len(m.children[handle]) > 0 {
		return ErrDirNotEmpty
	}
	delete(m.objects, handle)
	delete(m.data, handle)
	siblings := m.children[o.Parent]
	for i, h := range siblings {
		if h == handle {
			m.children[o.Parent] = append(siblings[:i], siblings[i+1:]...)
			break
		}
	}
	return nil
}

func newTestDevice() *Device {
	return &Device{drv: newMemDriver()}
}

func TestEnsureDirAndResolvePath(t *testing.T) {
	ctx := context.Background()
	d := newTestDevice()
	dir, err := d.EnsureDir(ctx, 1, "Books/Fiction")
	if err != nil {
		t.Fatalf("EnsureDir: %v", err)
	}
	if !dir.IsDir || dir.Name != "Fiction" {
		t.Fatalf("unexpected dir: %+v", dir)
	}
	again, err := d.EnsureDir(ctx, 1, "Books/Fiction")
	if err != nil || again.Handle != dir.Handle {
		t.Fatalf("EnsureDir second call = %+v, %v", again, err)
	}
	resolved, err := d.ResolvePath(ctx, 1, "/Books/Fiction/")
	if err != nil || resolved.Handle != dir.Handle {
		t.Fatalf("ResolvePath = %+v, %v", resolved, err)
	}
	root, err := d.ResolvePath(ctx, 1, "")
	if err != nil || root.Handle != 0 || !root.IsDir {
		t.Fatalf("ResolvePath root = %+v, %v", root, err)
	}
	if _, err := d.ResolvePath(ctx, 1, "Books/Nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing path err = %v, want ErrNotFound", err)
	}
	if _, err := d.ResolvePath(ctx, 1, "../etc"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("dotdot err = %v, want ErrInvalidArgument", err)
	}
}

func TestEnsureDirRejectsFileInPath(t *testing.T) {
	ctx := context.Background()
	d := newTestDevice()
	root, _ := d.ResolvePath(ctx, 1, "")
	if _, err := d.Upload(ctx, 1, root.Handle, "Books", bytes.NewReader([]byte("x")), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := d.EnsureDir(ctx, 1, "Books/Sub"); err == nil {
		t.Fatal("expected error when a file blocks the directory path")
	}
}

func TestUploadPathAndDownloadPath(t *testing.T) {
	ctx := context.Background()
	d := newTestDevice()
	tmp := t.TempDir()
	local := filepath.Join(tmp, "book.fb2")
	content := []byte("<?xml version=\"1.0\"?> <FictionBook>Книга</FictionBook>")
	if err := os.WriteFile(local, content, 0o644); err != nil {
		t.Fatal(err)
	}
	obj, err := d.UploadPath(ctx, 1, "Library/Фантастика/book.fb2", local)
	if err != nil {
		t.Fatalf("UploadPath: %v", err)
	}
	if obj.Name != "book.fb2" || obj.Size != int64(len(content)) {
		t.Fatalf("unexpected upload result: %+v", obj)
	}
	// Directory components were auto-created.
	if _, err := d.ResolvePath(ctx, 1, "Library/Фантастика"); err != nil {
		t.Fatalf("expected created dirs: %v", err)
	}
	out := filepath.Join(tmp, "out.fb2")
	if err := d.DownloadPath(ctx, obj.Handle, out); err != nil {
		t.Fatalf("DownloadPath: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("downloaded content mismatch: %q", got)
	}
}

func TestDownloadPathFailureKeepsExistingFile(t *testing.T) {
	ctx := context.Background()
	md := newMemDriver()
	md.failGet = errors.New("usb failure")
	d := &Device{drv: md}
	tmp := t.TempDir()
	out := filepath.Join(tmp, "keep.fb2")
	if err := os.WriteFile(out, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := d.DownloadPath(ctx, 1, out)
	if err == nil {
		t.Fatal("expected download failure")
	}
	got, _ := os.ReadFile(out)
	if string(got) != "old" {
		t.Fatalf("existing file was modified: %q", got)
	}
	entries, _ := os.ReadDir(tmp)
	if len(entries) != 1 {
		t.Fatalf("temp file left behind: %v", entries)
	}
}

func TestDeleteDirNotEmpty(t *testing.T) {
	ctx := context.Background()
	d := newTestDevice()
	dir, err := d.Mkdir(ctx, 1, 0, "Empty")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Upload(ctx, 1, dir.Handle, "f.txt", bytes.NewReader([]byte("a")), 1); err != nil {
		t.Fatal(err)
	}
	if err := d.Delete(ctx, dir.Handle); !errors.Is(err, ErrDirNotEmpty) {
		t.Fatalf("delete non-empty dir err = %v, want ErrDirNotEmpty", err)
	}
}

func TestDeviceClosed(t *testing.T) {
	ctx := context.Background()
	d := newTestDevice()
	if _, err := d.Storages(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := d.Storages(ctx); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("Storages after close err = %v, want ErrDisconnected", err)
	}
}

func TestInvalidNames(t *testing.T) {
	ctx := context.Background()
	d := newTestDevice()
	for _, name := range []string{"", ".", "..", "a/b"} {
		if _, err := d.Mkdir(ctx, 1, 0, name); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Mkdir(%q) err = %v, want ErrInvalidArgument", name, err)
		}
	}
	if _, err := d.Upload(ctx, 1, 0, "f", bytes.NewReader(nil), -1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("negative size err = %v", err)
	}
}

func TestUploadAlreadyExistsAndOverwrite(t *testing.T) {
	ctx := context.Background()
	d := newTestDevice()
	v1 := []byte("version one")
	obj, err := d.Upload(ctx, 1, 0, "book.fb2", bytes.NewReader(v1), int64(len(v1)))
	if err != nil {
		t.Fatalf("first upload: %v", err)
	}
	if _, err := d.Upload(ctx, 1, 0, "book.fb2", bytes.NewReader(v1), int64(len(v1))); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate upload err = %v, want ErrAlreadyExists", err)
	}
	if _, err := d.Mkdir(ctx, 1, 0, "dir"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Upload(ctx, 1, 0, "dir", bytes.NewReader(v1), int64(len(v1)), WithOverwrite()); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("overwrite directory err = %v, want ErrAlreadyExists", err)
	}
	v2 := []byte("version two, longer")
	updated, err := d.Upload(ctx, 1, 0, "book.fb2", bytes.NewReader(v2), int64(len(v2)), WithOverwrite())
	if err != nil {
		t.Fatalf("overwrite upload: %v", err)
	}
	if updated.Handle == obj.Handle {
		t.Fatalf("overwrite reused handle %d; want a new object", updated.Handle)
	}
	var got bytes.Buffer
	if _, err := d.Download(ctx, updated.Handle, &got); err != nil {
		t.Fatalf("download overwritten: %v", err)
	}
	if !bytes.Equal(got.Bytes(), v2) {
		t.Fatalf("overwritten content = %q, want %q", got.Bytes(), v2)
	}
	// UploadPath accepts the same option.
	tmp := t.TempDir()
	local := filepath.Join(tmp, "book.fb2")
	if err := os.WriteFile(local, []byte("version three"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := d.UploadPath(ctx, 1, "book.fb2", local); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("UploadPath duplicate err = %v, want ErrAlreadyExists", err)
	}
	if _, err := d.UploadPath(ctx, 1, "book.fb2", local, WithOverwrite()); err != nil {
		t.Fatalf("UploadPath overwrite: %v", err)
	}
}

func TestDownloadPathCreatesParentDirs(t *testing.T) {
	ctx := context.Background()
	d := newTestDevice()
	content := []byte("payload")
	obj, err := d.Upload(ctx, 1, 0, "a.txt", bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "nested", "dir", "a.txt")
	if err := d.DownloadPath(ctx, obj.Handle, out); err != nil {
		t.Fatalf("DownloadPath: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("content = %q, want %q", got, content)
	}
}
