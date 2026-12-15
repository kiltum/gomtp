package gomtp_test

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/kiltum/gomtp"
)

// Example demonstrates a complete send-to-device workflow: enumerate, open,
// find the first storage, ensure a folder exists, upload an FB2 file with
// overwrite protection, list the folder, download an object, and delete it.
//
// It is a compile-checked documentation example and does not run during tests.
func Example() {
	ctx := context.Background()

	// 1. Find connected devices. Returns an empty slice with nil error if none.
	devs, err := gomtp.Enumerate(ctx)
	if err != nil {
		// Classify with errors.Is(err, gomtp.ErrPermission) etc.
		fmt.Println("enumerate:", err)
		return
	}
	if len(devs) == 0 {
		fmt.Println("no MTP device connected (unlock it and choose USB File Transfer mode)")
		return
	}

	// 2. Open the first device. The returned *gomtp.Device is safe for
	// concurrent use; operations on it are serialized internally.
	dev, err := gomtp.Open(ctx, devs[0])
	if err != nil {
		// ErrDeviceBusy: another MTP client owns the interface.
		// ErrPermission: missing Linux udev rule.
		fmt.Println("open:", err)
		return
	}
	defer dev.Close()

	// 3. Pick a storage (internal memory, SD card, ...).
	storages, err := dev.Storages(ctx)
	if err != nil || len(storages) == 0 {
		fmt.Println("storages:", err)
		return
	}
	storageID := storages[0].ID

	// 4. Create/reuse "Books" at the storage root (parent handle 0).
	dir, err := dev.EnsureDir(ctx, storageID, "Books")
	if err != nil {
		fmt.Println("ensure dir:", err)
		return
	}

	// 5. Upload a local file. MTP requires the size up front, so stat first.
	f, err := os.Open("book.fb2")
	if err != nil {
		fmt.Println("open local:", err)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fmt.Println("stat local:", err)
		return
	}
	// Default: return ErrAlreadyExists if "Books/book.fb2" already exists.
	// Pass gomtp.WithOverwrite() to replace an existing file instead.
	obj, err := dev.Upload(ctx, storageID, dir.Handle, "book.fb2", f, st.Size())
	if err != nil {
		fmt.Println("upload:", err)
		return
	}
	fmt.Printf("uploaded %q as handle %d\n", obj.Name, obj.Handle)

	// 6. List a folder (direct children only; handle 0 = root of storage).
	children, err := dev.List(ctx, storageID, dir.Handle)
	if err != nil {
		fmt.Println("list:", err)
		return
	}
	for _, child := range children {
		fmt.Printf("  dir=%v size=%d name=%q handle=%d\n", child.IsDir, child.Size, child.Name, child.Handle)
	}

	// 7. Path helpers combine resolution and operations:
	//    obj, err := dev.UploadPath(ctx, storageID, "Books/book.fb2", "./book.fb2", gomtp.WithOverwrite())
	//    err = dev.DownloadPath(ctx, obj.Handle, "./downloaded.fb2")
	//    found, err := dev.ResolvePath(ctx, storageID, "Books/book.fb2")

	// 8. Download an object to any io.Writer, or to a local path atomically.
	var w io.Writer = os.Stdout
	_ = w
	if err := dev.DownloadPath(ctx, obj.Handle, "./downloaded.fb2"); err != nil {
		fmt.Println("download:", err)
		return
	}

	// 9. Delete a file or empty directory (non-empty dirs return ErrDirNotEmpty).
	if err := dev.Delete(ctx, obj.Handle); err != nil {
		fmt.Println("delete:", err)
		return
	}
}

// ExampleWithOverwrite shows how to replace an existing remote file. It is
// compile-checked documentation only.
func ExampleWithOverwrite() {
	ctx := context.Background()
	devs, _ := gomtp.Enumerate(ctx)
	if len(devs) == 0 {
		return
	}
	dev, err := gomtp.Open(ctx, devs[0])
	if err != nil {
		return
	}
	defer dev.Close()
	storages, _ := dev.Storages(ctx)
	if len(storages) == 0 {
		return
	}
	// WithOverwrite deletes an existing file with the same name first; a
	// failed upload then leaves the name missing.
	_, _ = dev.UploadPath(ctx, storages[0].ID, "Books/book.fb2", "./book.fb2", gomtp.WithOverwrite())
}
