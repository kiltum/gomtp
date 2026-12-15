//go:build linux

package gomtp

import (
	"context"
	"fmt"

	"github.com/kiltum/gomtp/backend/usbfs"
	"github.com/kiltum/gomtp/internal/mtp"
)

func platformEnumerate(ctx context.Context) ([]DeviceInfo, error) {
	devs, err := usbfs.Enumerate(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]DeviceInfo, 0, len(devs))
	for _, d := range devs {
		out = append(out, DeviceInfo{
			ID:           d.ID,
			VendorID:     d.VendorID,
			ProductID:    d.ProductID,
			Manufacturer: d.Manufacturer,
			Product:      d.Product,
			Serial:       d.Serial,
		})
	}
	return out, nil
}

func platformOpen(ctx context.Context, info DeviceInfo) (driver, error) {
	t, err := usbfs.Open(ctx, info.ID)
	if err != nil {
		return nil, err
	}
	reopen := func(c context.Context) (mtp.Transport, error) {
		return usbfs.Open(c, info.ID)
	}
	drv, err := newUSBDriver(ctx, t, reopen)
	if err != nil {
		return nil, fmt.Errorf("open MTP session: %w", err)
	}
	return drv, nil
}
