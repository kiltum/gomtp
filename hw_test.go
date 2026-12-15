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
