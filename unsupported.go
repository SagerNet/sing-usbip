//go:build !linux && !windows && !(darwin && cgo && (!ios || with_ios_usbhost))

package usbip

import (
	"context"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
)

var errHostUnsupported = E.New("usb host backend is not available on this platform")

func newPlatformExportHost(_ context.Context, _ logger.ContextLogger, _ []DeviceMatch) (ExportHost, error) {
	return nil, errHostUnsupported
}

func newPlatformImportHost(_ logger.ContextLogger) (ImportHost, error) {
	return nil, errHostUnsupported
}

func OpenLocalDevice(_ string, _ bool) (LocalDevice, error) {
	return nil, errHostUnsupported
}

func WatchLocalDevices(_ context.Context, _ func()) error {
	return errHostUnsupported
}

func ListLocalDevices() ([]LocalDeviceInfo, error) {
	return nil, errHostUnsupported
}
