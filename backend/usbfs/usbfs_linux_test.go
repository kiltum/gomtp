//go:build linux

package usbfs

import (
	"errors"
	"testing"
	"unsafe"

	"github.com/kiltum/gomtp/internal/mtp"
)

func TestURBLayout(t *testing.T) {
	if got := unsafe.Sizeof(usbdevfsURB{}); got != 56 {
		t.Fatalf("sizeof(usbdevfsURB) = %d, want 56 (matches struct usbdevfs_urb on 64-bit)", got)
	}
}

func TestIoctlNumbers(t *testing.T) {
	// Values from <linux/usbdevice_fs.h> for 64-bit Linux.
	cases := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"SUBMITURB", ioctlSubmitURB, 0x8038550a},
		{"DISCARDURB", ioctlDiscardURB, 0x0000550b},
		{"REAPURB", ioctlReapURB, 0x4008550c},
		{"CLAIMINTERFACE", ioctlClaimInterface, 0x8004550f},
		{"RELEASEINTERFACE", ioctlReleaseInterface, 0x80045510},
		{"CLEAR_HALT", ioctlClearHalt, 0x80045515},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s ioctl = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

func TestMapErrno(t *testing.T) {
	if err := mapErrno(0); err != nil {
		t.Fatalf("mapErrno(0) = %v", err)
	}
	if !errors.Is(mapErrno(13), mtp.ErrPermission) { // EACCES
		t.Fatal("EACCES should map to ErrPermission")
	}
	if !errors.Is(mapErrno(16), mtp.ErrDeviceBusy) { // EBUSY
		t.Fatal("EBUSY should map to ErrDeviceBusy")
	}
	if !errors.Is(mapErrno(19), mtp.ErrDisconnected) { // ENODEV
		t.Fatal("ENODEV should map to ErrDisconnected")
	}
}
