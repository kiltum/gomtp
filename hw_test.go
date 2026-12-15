//go:build gomtp_hw

package gomtp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func removeTreeBestEffort(ctx context.Context, d *Device, storageID, handle uint32) {
	children, err := d.List(ctx, storageID, handle)
	if err == nil {
		for _, c := range children {
			if c.IsDir {
				removeTreeBestEffort(ctx, d, storageID, c.Handle)
				continue
			}
			_ = d.Delete(ctx, c.Handle)
		}
	}
	_ = d.Delete(ctx, handle)
}

// Run with:
//
//	GOMTP_HW_TEST=1 go test -tags gomtp_hw -run TestHardware -v .
//
// These tests operate on the first attached MTP device and clean up every
// object they create.

func openHWDevice(t *testing.T) (*Device, uint32) {
	t.Helper()
	if os.Getenv("GOMTP_HW_TEST") != "1" {
		t.Skip("set GOMTP_HW_TEST=1 to run hardware tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	devs, err := Enumerate(ctx)
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	if len(devs) == 0 {
		t.Fatal("no MTP devices attached")
	}
	t.Logf("devices: %+v", devs)
	d, err := Open(ctx, devs[0])
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	storages, err := d.Storages(ctx)
	if err != nil {
		t.Fatalf("Storages: %v", err)
	}
	if len(storages) == 0 {
		t.Fatal("no storages reported")
	}
	t.Logf("storages: %+v", storages)
	return d, storages[0].ID
}

func TestHardwareSmoke(t *testing.T) {
	d, storageID := openHWDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	objs, err := d.List(ctx, storageID, 0)
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	t.Logf("root objects: %d", len(objs))
	for i, o := range objs {
		if i >= 10 {
			break
		}
		t.Logf("  %+v", o)
	}
}

func TestHardwareLifecycle(t *testing.T) {
	d, storageID := openHWDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	base := fmt.Sprintf("gomtp_hw_%d", time.Now().UnixNano())
	sub := "Книги"
	remoteFile := base + "/" + sub + "/Тест книга.fb2"

	// Best-effort cleanup of anything left behind.
	defer func() {
		for _, p := range []string{remoteFile, base + "/" + sub, base} {
			if obj, err := d.ResolvePath(ctx, storageID, p); err == nil {
				if err := d.Delete(ctx, obj.Handle); err != nil {
					t.Logf("cleanup %s: %v", p, err)
				}
			}
		}
	}()

	tmp := t.TempDir()
	content := bytes.Repeat([]byte("<?xml version=\"1.0\"?><FictionBook>Книга</FictionBook>\n"), 2000)
	local := filepath.Join(tmp, "book.fb2")
	if err := os.WriteFile(local, content, 0o644); err != nil {
		t.Fatal(err)
	}

	// UploadPath must create base/Книги at the storage root.
	obj, err := d.UploadPath(ctx, storageID, remoteFile, local)
	if err != nil {
		t.Fatalf("UploadPath: %v", err)
	}
	if obj.Name != "Тест книга.fb2" || obj.Size != int64(len(content)) {
		t.Fatalf("unexpected upload object: %+v", obj)
	}

	// ResolvePath and List must agree.
	resolved, err := d.ResolvePath(ctx, storageID, remoteFile)
	if err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}
	if resolved.Handle != obj.Handle || resolved.Size != int64(len(content)) {
		t.Fatalf("ResolvePath = %+v, want handle %d", resolved, obj.Handle)
	}
	children, err := d.List(ctx, storageID, resolved.Parent)
	if err != nil {
		t.Fatalf("List subdir: %v", err)
	}
	found := false
	for _, c := range children {
		if c.Handle == obj.Handle && c.Name == "Тест книга.fb2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("uploaded file not listed in %q: %+v", sub, children)
	}

	// DownloadPath must round-trip byte-for-byte.
	out := filepath.Join(tmp, "out.fb2")
	if err := d.DownloadPath(ctx, obj.Handle, out); err != nil {
		t.Fatalf("DownloadPath: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != sha256.Sum256(content) {
		t.Fatalf("downloaded content mismatch (%d vs %d bytes)", len(got), len(content))
	}

	// Deleting the non-empty top directory must fail clearly.
	top, err := d.ResolvePath(ctx, storageID, base)
	if err != nil {
		t.Fatalf("ResolvePath base: %v", err)
	}
	if err := d.Delete(ctx, top.Handle); !errors.Is(err, ErrDirNotEmpty) {
		t.Fatalf("Delete non-empty dir error = %v, want ErrDirNotEmpty", err)
	}

	// Delete in order: file, subdir, top dir.
	if err := d.Delete(ctx, obj.Handle); err != nil {
		t.Fatalf("Delete file: %v", err)
	}
	subObj, err := d.ResolvePath(ctx, storageID, base+"/"+sub)
	if err != nil {
		t.Fatalf("ResolvePath subdir: %v", err)
	}
	if err := d.Delete(ctx, subObj.Handle); err != nil {
		t.Fatalf("Delete subdir: %v", err)
	}
	if err := d.Delete(ctx, top.Handle); err != nil {
		t.Fatalf("Delete top dir: %v", err)
	}
	if _, err := d.ResolvePath(ctx, storageID, base); !errors.Is(err, ErrNotFound) {
		t.Fatalf("base still exists after delete: %v", err)
	}
}

type hwFailingReader struct {
	remaining int
}

func (r *hwFailingReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, errors.New("simulated local read failure")
	}
	if len(p) > r.remaining {
		p = p[:r.remaining]
	}
	for i := range p {
		p[i] = 'z'
	}
	r.remaining -= len(p)
	return len(p), nil
}

func TestHardwareOverwrite(t *testing.T) {
	d, storageID := openHWDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	base := fmt.Sprintf("gomtp_hw_%d", time.Now().UnixNano())
	dir, err := d.Mkdir(ctx, storageID, 0, base)
	if err != nil {
		t.Fatalf("Mkdir base: %v", err)
	}
	defer func() { removeTreeBestEffort(ctx, d, storageID, dir.Handle) }()

	v1 := []byte("version one")
	if _, err := d.Upload(ctx, storageID, dir.Handle, "same.txt", bytes.NewReader(v1), int64(len(v1))); err != nil {
		t.Fatalf("first upload: %v", err)
	}
	if _, err := d.Upload(ctx, storageID, dir.Handle, "same.txt", bytes.NewReader(v1), int64(len(v1))); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate upload err = %v, want ErrAlreadyExists", err)
	}
	children, err := d.List(ctx, storageID, dir.Handle)
	if err != nil {
		t.Fatalf("List after duplicate: %v", err)
	}
	count := 0
	for _, c := range children {
		if c.Name == "same.txt" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("same.txt count after rejected duplicate = %d, want 1", count)
	}
	v2 := []byte("version two, longer content")
	obj, err := d.Upload(ctx, storageID, dir.Handle, "same.txt", bytes.NewReader(v2), int64(len(v2)), WithOverwrite())
	if err != nil {
		t.Fatalf("overwrite upload: %v", err)
	}
	out := filepath.Join(t.TempDir(), "same.txt")
	if err := d.DownloadPath(ctx, obj.Handle, out); err != nil {
		t.Fatalf("DownloadPath: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, v2) {
		t.Fatalf("overwritten content = %q, want %q", got, v2)
	}
	// Overwriting an existing directory must fail even with WithOverwrite.
	sub, err := d.Mkdir(ctx, storageID, dir.Handle, "subdir")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Upload(ctx, storageID, dir.Handle, "subdir", bytes.NewReader(v1), int64(len(v1)), WithOverwrite()); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("overwrite directory err = %v, want ErrAlreadyExists", err)
	}
	_ = sub
}

func TestHardwareUploadFailureCleanup(t *testing.T) {
	d, storageID := openHWDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	base := fmt.Sprintf("gomtp_hw_%d", time.Now().UnixNano())
	dir, err := d.Mkdir(ctx, storageID, 0, base)
	if err != nil {
		t.Fatalf("Mkdir base: %v", err)
	}
	defer func() { removeTreeBestEffort(ctx, d, storageID, dir.Handle) }()

	// Case 1: reader fails before the first chunk is sent.
	if _, err := d.Upload(ctx, storageID, dir.Handle, "bad1.bin", &hwFailingReader{remaining: 8 << 10}, 100<<10); err == nil {
		t.Fatal("expected upload failure from failing reader before first chunk")
	}
	// Case 2: reader supplies one full chunk plus part of the next, then fails;
	// the library must finish the declared data phase (zero padding) so the
	// device returns to command mode and the partial object can be deleted.
	if _, err := d.Upload(ctx, storageID, dir.Handle, "bad2.bin", &hwFailingReader{remaining: 70 << 10}, 200<<10); err == nil {
		t.Fatal("expected upload failure from failing reader mid-stream")
	}
	// Both partial objects must be gone and the session must remain usable.
	children, err := d.List(ctx, storageID, dir.Handle)
	if err != nil {
		t.Fatalf("List after failed uploads: %v", err)
	}
	for _, c := range children {
		if c.Name == "bad1.bin" || c.Name == "bad2.bin" {
			t.Fatalf("partial object remained after failed upload: %+v", c)
		}
	}
	good := []byte("works after recovery")
	obj, err := d.Upload(ctx, storageID, dir.Handle, "good.txt", bytes.NewReader(good), int64(len(good)))
	if err != nil {
		t.Fatalf("upload after failed upload: %v", err)
	}
	var got bytes.Buffer
	if _, err := d.Download(ctx, obj.Handle, &got); err != nil {
		t.Fatalf("download after failed upload: %v", err)
	}
	if !bytes.Equal(got.Bytes(), good) {
		t.Fatalf("content after recovery = %q, want %q", got.Bytes(), good)
	}
}
