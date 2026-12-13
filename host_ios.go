//go:build ios && cgo && with_ios_usbhost

package usbip

import (
	"context"
	"net"
	"sync"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
)

// The iOS export host captures a device only while it is imported: capture
// detaches the system drivers, which must stay attached to every device that
// is merely listed.
func newPlatformExportHost(ctx context.Context, logger logger.ContextLogger, matches []DeviceMatch) (ExportHost, error) {
	runCtx, runCancel := context.WithCancel(ctx)
	return &iosExportHost{
		logger:    logger,
		matches:   matches,
		runCtx:    runCtx,
		runCancel: runCancel,
		exports:   make(map[string]*iosExport),
	}, nil
}

func newPlatformImportHost(_ logger.ContextLogger) (ImportHost, error) {
	return nil, E.New("usbip import host is not available on iOS")
}

type iosExportHost struct {
	logger    logger.ContextLogger
	matches   []DeviceMatch
	runCtx    context.Context
	runCancel context.CancelFunc

	access  sync.Mutex
	exports map[string]*iosExport
}

func (h *iosExportHost) Start() error { return nil }

func (h *iosExportHost) Close() error {
	h.runCancel()
	return nil
}

func (h *iosExportHost) Events() (<-chan struct{}, error) {
	return darwinUSBHostEvents(h.runCtx)
}

func (h *iosExportHost) Reconcile(isReserved func(busid string) bool) (ExportInventory, error) {
	devices, err := darwinCopyUSBHostDevices()
	if err != nil {
		h.access.Lock()
		defer h.access.Unlock()
		return ExportInventory{Exports: snapshotIOSExports(h.exports)}, E.Cause(err, "enumerate IOUSBHost devices")
	}
	keys := make([]DeviceKey, len(devices))
	for i := range devices {
		keys[i] = devices[i].key
	}
	desired := make(map[string]darwinUSBHostDeviceInfo)
	for _, index := range selectExportDevices(h.matches, keys) {
		if devices[index].entry.Info.BDeviceClass == 0x09 {
			continue
		}
		desired[devices[index].key.BusID] = devices[index]
	}

	h.access.Lock()
	defer h.access.Unlock()
	next := make(map[string]*iosExport, len(desired))
	var released, revoked []string
	for busid, export := range h.exports {
		info, present := desired[busid]
		if present && !export.stale && info.registryID == export.registryID {
			next[busid] = export
			continue
		}
		if isReserved(busid) {
			if !export.stale {
				stale := *export
				stale.stale = true
				export = &stale
				revoked = append(revoked, busid)
			}
			next[busid] = export
			continue
		}
		released = append(released, busid)
	}
	for busid, info := range desired {
		if _, reserved := next[busid]; reserved {
			continue
		}
		next[busid] = &iosExport{
			busid:      busid,
			registryID: info.registryID,
			entry:      info.entry,
			logger:     h.logger,
		}
	}
	h.exports = next
	return ExportInventory{
		Exports:  snapshotIOSExports(next),
		Released: released,
		Revoked:  revoked,
	}, nil
}

func (h *iosExportHost) FinishImport(busid string) (bool, error) {
	h.access.Lock()
	defer h.access.Unlock()
	export, found := h.exports[busid]
	if !found || !export.stale {
		return false, nil
	}
	delete(h.exports, busid)
	return true, nil
}

func snapshotIOSExports(exports map[string]*iosExport) map[string]Export {
	snapshot := make(map[string]Export, len(exports))
	for busid, export := range exports {
		snapshot[busid] = export
	}
	return snapshot
}

type iosExport struct {
	busid      string
	registryID uint64
	entry      DeviceEntry
	logger     logger.ContextLogger
	stale      bool
}

func (e *iosExport) BusID() string {
	return e.busid
}

func (e *iosExport) Snapshot(busy bool) ExportSnapshot {
	snapshot := ExportSnapshot{
		Entry:    e.entry,
		Backend:  BackendIDDarwinIOKit,
		StableID: darwinStableID(e.registryID),
		State:    DeviceStateIdle,
	}
	switch {
	case e.stale:
		snapshot.State = DeviceStateUnavailable
		snapshot.StatusReason = "device removed"
	case busy:
		snapshot.State = DeviceStateAttached
	}
	return snapshot
}

func (e *iosExport) DeviceInfo() (DeviceInfoTruncated, error) {
	return e.entry.Info, nil
}

func (e *iosExport) NewServerDataSession(ctx context.Context, conn net.Conn) (DataSession, error) {
	device, err := openDarwinLocalDevice(e.registryID, true)
	if err != nil {
		return nil, E.Cause(err, "capture ", e.busid)
	}
	e.logger.Info("captured ", e.busid)
	return newUserspaceURBSession(ctx, e.logger, conn, device), nil
}
