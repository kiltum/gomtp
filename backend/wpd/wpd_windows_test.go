//go:build windows

package wpd

import (
	"errors"
	"testing"

	"github.com/kiltum/gomtp/internal/mtp"
)

func TestParsePnPID(t *testing.T) {
	cases := []struct {
		id      string
		vendor  uint16
		product uint16
		serial  string
	}{
		{`\\?\usb#vid_18d1&pid_4ee1#11ebda6b#{6ac27878-a6fa-4155-ba85-f98f491d4f33}`, 0x18d1, 0x4ee1, "11ebda6b"},
		{"USB#VID_18D1&PID_4EE1#11EBDA6B", 0x18d1, 0x4ee1, "11ebda6b"},
		{"USB#VID_0000&PID_0001#serial", 0, 1, "serial"},
	}
	for _, c := range cases {
		v, p, s := parsePnPID(c.id)
		if v != c.vendor || p != c.product || s != c.serial {
			t.Errorf("parsePnPID(%q) = (%04x,%04x,%q), want (%04x,%04x,%q)", c.id, v, p, s, c.vendor, c.product, c.serial)
		}
	}
}

func TestHRESULTErrorMapping(t *testing.T) {
	if err := hresultErr("ok", 0); err != nil {
		t.Fatalf("success HRESULT returned error: %v", err)
	}
	if err := hresultErr("sfalse", 1); err != nil {
		t.Fatalf("S_FALSE returned error: %v", err)
	}
	cases := []struct {
		hr   uint32
		want error
	}{
		{0x80070002, mtp.ErrNotFound},
		{0x800a0004, mtp.ErrNotFound},
		{0x80070005, mtp.ErrPermission},
		{0x80070020, mtp.ErrDeviceBusy},
		{0x80070070, mtp.ErrStorageFull},
		{0x8007048f, mtp.ErrDisconnected},
		{0x800705b4, mtp.ErrTimeout},
	}
	for _, c := range cases {
		err := hresultErr("op", c.hr)
		if !errors.Is(err, c.want) {
			t.Errorf("hresultErr(0x%08x) = %v, want %v", c.hr, err, c.want)
		}
	}
	if err := hresultErr("op", 0x80004005); err == nil || errors.Is(err, mtp.ErrNotFound) {
		t.Errorf("E_FAIL mapping = %v", err)
	}
}

func TestRegistryKeyForInterface(t *testing.T) {
	path := `\\?\USB#VID_18D1&PID_4EE1#11EBDA6B#{6ac27878-a6fa-4155-ba85-f98f491d4f33}`
	if got := registryKeyForInterface(path); got != "USB#VID_18D1&PID_4EE1#11EBDA6B" {
		t.Fatalf("registryKeyForInterface = %q", got)
	}
	if got := registryKeyForInterface("no-guid"); got != "" {
		t.Fatalf("registryKeyForInterface(no-guid) = %q", got)
	}
}
