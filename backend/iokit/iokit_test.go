//go:build darwin

package iokit

import (
	"context"
	"errors"
	"testing"

	"github.com/kiltum/gomtp/internal/mtp"
)

func TestOpenMissingDevice(t *testing.T) {
	_, err := Open(context.Background(), "iokit:deadbeef")
	if !errors.Is(err, mtp.ErrDisconnected) {
		t.Fatalf("Open missing device err = %v, want ErrDisconnected", err)
	}
}

func TestEnumerateSmoke(t *testing.T) {
	devs, err := Enumerate(context.Background())
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	t.Logf("found %d MTP device(s)", len(devs))
	for _, d := range devs {
		t.Logf("%+v", d)
	}
}
