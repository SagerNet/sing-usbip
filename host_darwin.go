//go:build darwin && !ios && cgo

package usbip

import (
	"context"
	"maps"
	"net"
	"slices"
	"sync"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
)

func newPlatformExportHost(ctx context.Context, logger logger.ContextLogger, matches []DeviceMatch) (ExportHost, error) {
	return newDarwinExportHost(ctx, logger, matches), nil
}

func newPlatformImportHost(logger logger.ContextLogger) (ImportHost, error) {
	return &darwinImportHost{logger: logger}, nil
}

type darwinExportHost struct {
	logger  logger.ContextLogger
	matches []DeviceMatch

	runCtx    context.Context
	runCancel context.CancelFunc

	access  sync.Mutex
	exports map[string]*darwinExport
}

func newDarwinExportHost(ctx context.Context, logger logger.ContextLogger, matches []DeviceMatch) *darwinExportHost {
	runCtx, runCancel := context.WithCancel(ctx)
	return &darwinExportHost{
		runCtx:    runCtx,
		runCancel: runCancel,
		logger:    logger,
		matches:   matches,
		exports:   make(map[string]*darwinExport),
	}
}

func (h *darwinExportHost) Start() error { return nil }

func (h *darwinExportHost) Close() error {
	h.runCancel()
	h.access.Lock()
	exports := h.exports
	h.exports = make(map[string]*darwinExport)
	h.access.Unlock()
	for _, export := range exports {
		if export.device != nil {
			export.device.Close()
		}
	}
	return nil
}

func (h *darwinExportHost) Events() (<-chan struct{}, error) {
	return darwinUSBHostEvents(h.runCtx)
}

func (h *darwinExportHost) Reconcile(isReserved func(busid string) bool) (ExportInventory, error) {
	devices, err := darwinCopyUSBHostDevices()
	if err != nil {
		h.access.Lock()
		defer h.access.Unlock()
		return ExportInventory{Exports: snapshotDarwinExports(h.exports)}, E.Cause(err, "enumerate IOUSBHost devices")
	}
	keys := make([]DeviceKey, len(devices))
	for i := range devices {
		keys[i] = devices[i].key
	}
	desired := make(map[string]darwinUSBHostDeviceInfo)
	for _, idx := range selectExportDevices(h.matches, keys) {
		if devices[idx].entry.Info.BDeviceClass == 0x09 {
			if h.matches != nil {
				h.logger.Warn("skip hub device ", devices[idx].key.BusID)
			}
			continue
		}
		desired[devices[idx].key.BusID] = devices[idx]
	}

	h.access.Lock()
	current := make(map[string]*darwinExport, len(h.exports))
	maps.Copy(current, h.exports)
	h.access.Unlock()

	var (
		toAdd           []*darwinExport
		toRemove        []*darwinExport
		toStale         []string
		released        []string
		reconcileErrors []error
	)
	for busid, info := range desired {
		export, ok := current[busid]
		if ok && !export.stale && export.registryID == info.registryID {
			continue
		}
		if ok {
			if isReserved(busid) {
				if !export.stale {
					toStale = append(toStale, busid)
				}
				continue
			}
			toRemove = append(toRemove, export)
			released = append(released, busid)
		}
		device, err := darwinOpenUSBHostDevice(info.registryID, true)
		if err != nil {
			reconcileErrors = append(reconcileErrors, E.Cause(err, "capture ", busid))
			continue
		}
		info = device.info
		toAdd = append(toAdd, &darwinExport{
			busid:      info.key.BusID,
			registryID: info.registryID,
			device:     device,
			entry:      info.entry,
			logger:     h.logger,
		})
		h.logger.Info("exported ", info.key.BusID, " through IOUSBHost capture")
	}
	for busid, export := range current {
		if _, ok := desired[busid]; ok {
			continue
		}
		if isReserved(busid) {
			if !export.stale {
				toStale = append(toStale, busid)
			}
			continue
		}
		toRemove = append(toRemove, export)
		h.logger.Info("released ", busid, " from IOUSBHost capture")
		released = append(released, busid)
	}

	committed := make(map[string]*darwinExport, len(current)+len(toAdd))
	maps.Copy(committed, current)
	for _, busid := range toStale {
		cloned := cloneDarwinExport(committed[busid])
		cloned.stale = true
		committed[busid] = cloned
	}
	for _, export := range toRemove {
		delete(committed, export.busid)
	}
	for _, export := range toAdd {
		committed[export.busid] = export
	}

	h.access.Lock()
	h.exports = committed
	h.access.Unlock()

	for _, export := range toRemove {
		if export.device != nil {
			export.device.Close()
		}
	}
	return ExportInventory{
		Exports:  snapshotDarwinExports(committed),
		Released: released,
		Revoked:  toStale,
	}, E.Errors(reconcileErrors...)
}

func (h *darwinExportHost) FinishImport(busid string) (bool, error) {
	h.access.Lock()
	export, ok := h.exports[busid]
	if !ok || !export.stale {
		h.access.Unlock()
		return false, nil
	}
	delete(h.exports, busid)
	h.access.Unlock()
	if export.device != nil {
		export.device.Close()
	}
	h.logger.Info("released ", busid, " from IOUSBHost capture")
	return true, nil
}

func snapshotDarwinExports(exports map[string]*darwinExport) map[string]Export {
	out := make(map[string]Export, len(exports))
	for busid, export := range exports {
		out[busid] = export
	}
	return out
}

func cloneDarwinExport(export *darwinExport) *darwinExport {
	clone := *export
	clone.entry.Interfaces = slices.Clone(export.entry.Interfaces)
	return &clone
}

type darwinExport struct {
	busid      string
	registryID uint64
	device     *darwinUSBHostDevice
	entry      DeviceEntry
	logger     logger.ContextLogger
	stale      bool
}

func (e *darwinExport) BusID() string {
	return e.busid
}

func (e *darwinExport) Snapshot(busy bool) ExportSnapshot {
	stableID := darwinStableID(e.registryID)
	if e.stale {
		return ExportSnapshot{
			Entry:        e.entry,
			Backend:      BackendIDDarwinIOKit,
			StableID:     stableID,
			State:        DeviceStateUnavailable,
			StatusReason: "device removed",
		}
	}
	state := DeviceStateIdle
	if busy {
		state = DeviceStateAttached
	}
	return ExportSnapshot{
		Entry:    e.entry,
		Backend:  BackendIDDarwinIOKit,
		StableID: stableID,
		State:    state,
	}
}

func (e *darwinExport) DeviceInfo() (DeviceInfoTruncated, error) {
	return e.entry.Info, nil
}

func (e *darwinExport) NewServerDataSession(ctx context.Context, conn net.Conn) (DataSession, error) {
	return newUserspaceURBSession(ctx, e.logger, conn, newDarwinIOUSBHostEngine(e.device)), nil
}

type darwinImportHost struct {
	logger logger.ContextLogger
}

func (h *darwinImportHost) Start() error {
	return nil
}

func (h *darwinImportHost) Close() error {
	return nil
}

func (h *darwinImportHost) Attach(ctx context.Context, info DeviceInfoTruncated, conn net.Conn) (AttachedSession, error) {
	controller := newDarwinVirtualController(ctx, h.logger, conn, info)
	err := controller.Start()
	if err != nil {
		_ = controller.Close()
		return nil, err
	}
	return controller, nil
}
