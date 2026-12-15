//go:build gomtp_hw

package gomtp

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestHardwareSmoke performs read-only operations against the first attached
// MTP device. Run with:
//
//	GOMTP_HW_TEST=1 go test -tags gomtp_hw -run TestHardwareSmoke -v .
func TestHardwareSmoke(t *testing.T) {
	if os.Getenv("GOMTP_HW_TEST") != "1" {
		t.Skip("set GOMTP_HW_TEST=1 to run hardware tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	defer d.Close()
	storages, err := d.Storages(ctx)
	if err != nil {
		t.Fatalf("Storages: %v", err)
	}
	if len(storages) == 0 {
		t.Fatal("no storages reported")
	}
	t.Logf("storages: %+v", storages)
	objs, err := d.List(ctx, storages[0].ID, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	t.Logf("root objects: %d", len(objs))
	for i, o := range objs {
		if i >= 10 {
			break
		}
		t.Logf("  %+v", o)
	}
}
