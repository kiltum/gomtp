//go:build windows

package gomtp

import (
	"testing"

	"github.com/kiltum/gomtp/backend/wpd"
)

func TestParseWPDID(t *testing.T) {
	cases := []struct {
		id   string
		pfx  byte
		want uint32
		ok   bool
	}{
		{"oA", 'o', 10, true},
		{"oa", 'o', 10, true},
		{"s10001", 's', 0x10001, true},
		{"oZZ", 'o', 0, false},
		{"o0", 'o', 0, false},
		{"s10001", 'o', 0, false},
		{"", 'o', 0, false},
	}
	for _, c := range cases {
		got, ok := parseWPDID(c.id, c.pfx)
		if ok != c.ok || got != c.want {
			t.Errorf("parseWPDID(%q, %q) = (%d,%v), want (%d,%v)", c.id, c.pfx, got, ok, c.want, c.ok)
		}
	}
}

func TestWPDHandleMapping(t *testing.T) {
	d := &wpdDriver{
		nextHandle:  0x80000000,
		objByHandle: make(map[uint32]string),
		handleByObj: make(map[string]uint32),
	}
	if h := d.handleForLocked("oA"); h != 10 {
		t.Fatalf("handleForLocked(oA) = %d, want 10", h)
	}
	if obj, err := d.resolveHandleLocked(10); err != nil || obj != "oA" {
		t.Fatalf("resolveHandleLocked(10) = (%q,%v), want oA", obj, err)
	}
	// Unknown MTP-style handle is reconstructed for cross-process CLI use.
	if obj, err := d.resolveHandleLocked(0x2B); err != nil || obj != "o2B" {
		t.Fatalf("resolveHandleLocked(0x2B) = (%q,%v), want o2B", obj, err)
	}
	// Opaque WPD IDs get synthetic high handles.
	opaque := d.handleForLocked("opaque-wpd-id")
	if opaque < 0x80000000 {
		t.Fatalf("synthetic handle = %#x, want high range", opaque)
	}
	if obj, err := d.resolveHandleLocked(opaque); err != nil || obj != "opaque-wpd-id" {
		t.Fatalf("resolveHandleLocked(synthetic) = (%q,%v)", obj, err)
	}
}

func TestWPDStorageIDMapping(t *testing.T) {
	d := &wpdDriver{nextStorageID: 0x80000001}
	out := d.mapStoragesLocked([]wpd.Storage{{ObjectID: "s10001", Name: "Internal", MaxBytes: 100, FreeBytes: 50}})
	if len(out) != 1 || out[0].ID != 0x10001 || out[0].Name != "Internal" {
		t.Fatalf("mapStoragesLocked = %+v", out)
	}
	if id, err := d.storageObjectIDLocked(0x10001); err != nil || id != "s10001" {
		t.Fatalf("storageObjectIDLocked = (%q,%v)", id, err)
	}
}
