//go:build darwin

package gomtp

import (
	"context"
	"fmt"

	"github.com/kiltum/gomtp/backend/iokit"
)

func platformEnumerate(ctx context.Context) ([]DeviceInfo, error) {
	devs, err := iokit.Enumerate(ctx)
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
	t, err := iokit.Open(ctx, info.ID)
	if err != nil {
		return nil, err
	}
	drv, err := newUSBDriver(ctx, t)
	if err != nil {
		return nil, fmt.Errorf("open MTP session: %w", err)
	}
	return drv, nil
}
