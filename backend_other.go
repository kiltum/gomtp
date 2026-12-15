//go:build !darwin && !linux && !windows

package gomtp

import (
	"context"
	"fmt"
)

func platformEnumerate(ctx context.Context) ([]DeviceInfo, error) {
	return nil, fmt.Errorf("%w: no MTP backend for this OS yet (macOS is implemented; Linux usbfs and Windows WPD are on the roadmap)", ErrUnsupported)
}

func platformOpen(ctx context.Context, info DeviceInfo) (driver, error) {
	return nil, fmt.Errorf("%w: no MTP backend for this OS yet", ErrUnsupported)
}
