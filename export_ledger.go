package usbip

import (
	"maps"
	"net"
	"slices"
	"strings"
	"sync"

	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/logger"
)

type exportLedger struct {
	logger logger.ContextLogger

	broadcastAccess sync.Mutex
	nextSubID       uint64
	subs            map[uint64]*exportSubscriber
	state           map[string]ControlDeviceInfo
	nextListenerID  uint64
	stateListeners  map[uint64]func([]ControlDeviceInfo)

	inventoryAccess sync.Mutex
	exports         map[string]Export
	busy            map[string]bool
	revoked         map[string]bool
}

type exportSubscriber struct {
	id       uint64
	conn     net.Conn
	listener *ServerListener
	send     chan controlMessage
}

const controlSubscriberSendBuffer = 16

func newExportLedger(logger logger.ContextLogger) *exportLedger {
	return &exportLedger{
		logger:         logger,
		subs:           make(map[uint64]*exportSubscriber),
		state:          make(map[string]ControlDeviceInfo),
		stateListeners: make(map[uint64]func([]ControlDeviceInfo)),
		exports:        make(map[string]Export),
		busy:           make(map[string]bool),
		revoked:        make(map[string]bool),
	}
}

func (l *exportLedger) withInventoryWrite(body func() bool) {
	l.inventoryAccess.Lock()
	changed := body()
	l.inventoryAccess.Unlock()
	if changed {
		l.BroadcastIfChanged()
	}
}

func (l *exportLedger) withInventoryRead(body func()) {
	l.inventoryAccess.Lock()
	defer l.inventoryAccess.Unlock()
	body()
}

func (l *exportLedger) withInventoryWriteQuiet(body func()) {
	l.inventoryAccess.Lock()
	defer l.inventoryAccess.Unlock()
	body()
}

func (l *exportLedger) IsReserved(busid string) bool {
	var reserved bool
	l.withInventoryRead(func() {
		reserved = l.busy[busid]
	})
	return reserved
}

func (l *exportLedger) AvailableExports() []Export {
	var out []Export
	l.withInventoryRead(func() {
		out = make([]Export, 0, len(l.exports))
		for busid, export := range l.exports {
			if l.busy[busid] {
				continue
			}
			out = append(out, export)
		}
	})
	slices.SortFunc(out, func(a, b Export) int {
		return strings.Compare(a.BusID(), b.BusID())
	})
	return out
}

func (l *exportLedger) IsRevoked(busid string) bool {
	var revoked bool
	l.withInventoryRead(func() {
		revoked = l.revoked[busid]
	})
	return revoked
}

func (l *exportLedger) ApplyHostSnapshot(inventory ExportInventory) {
	l.withInventoryWriteQuiet(func() {
		l.exports = inventory.Exports
		for _, busid := range inventory.Released {
			delete(l.busy, busid)
			delete(l.revoked, busid)
		}
		for _, busid := range inventory.Revoked {
			if l.busy[busid] {
				l.revoked[busid] = true
			}
		}
	})
}

func (l *exportLedger) SeedBroadcastState() {
	l.broadcastAccess.Lock()
	l.state = controlDeviceInfoMap(l.snapshotDeviceState())
	l.broadcastAccess.Unlock()
}

func (l *exportLedger) BroadcastIfChanged() bool {
	l.broadcastAccess.Lock()
	defer l.broadcastAccess.Unlock()
	nextState := controlDeviceInfoMap(l.snapshotDeviceState())
	if maps.EqualFunc(l.state, nextState, controlDeviceInfoEqual) {
		return false
	}
	l.state = nextState
	devices := sortedControlDeviceInfoValues(nextState)
	for _, sub := range l.subs {
		l.enqueueSnapshot(sub, devices)
	}
	for _, listener := range l.stateListeners {
		listener(devices)
	}
	return true
}

func (l *exportLedger) StateSnapshot() []ControlDeviceInfo {
	l.broadcastAccess.Lock()
	defer l.broadcastAccess.Unlock()
	return sortedControlDeviceInfoValues(l.state)
}

func (l *exportLedger) AddStateListener(listener func([]ControlDeviceInfo)) uint64 {
	l.broadcastAccess.Lock()
	defer l.broadcastAccess.Unlock()
	l.nextListenerID++
	id := l.nextListenerID
	l.stateListeners[id] = listener
	listener(sortedControlDeviceInfoValues(l.state))
	return id
}

func (l *exportLedger) RemoveStateListener(id uint64) {
	l.broadcastAccess.Lock()
	delete(l.stateListeners, id)
	l.broadcastAccess.Unlock()
}

func (l *exportLedger) TryReserveForImport(busid string, listener *ServerListener) (Export, DeviceKey, uint32) {
	l.broadcastAccess.Lock()
	device, found := l.state[busid]
	l.broadcastAccess.Unlock()
	key := device.deviceKey()
	if !found || !listener.allows(key) {
		return nil, DeviceKey{}, OpStatusNoDevice
	}
	l.inventoryAccess.Lock()
	defer l.inventoryAccess.Unlock()
	export, found := l.exports[busid]
	if !found {
		return nil, DeviceKey{}, OpStatusNoDevice
	}
	if l.busy[busid] {
		return nil, DeviceKey{}, OpStatusDeviceBusy
	}
	l.busy[busid] = true
	return export, key, OpStatusOK
}

func (l *exportLedger) ReleaseImport(busid string, removeExport bool) {
	l.withInventoryWrite(func() bool {
		delete(l.busy, busid)
		delete(l.revoked, busid)
		if removeExport {
			delete(l.exports, busid)
		}
		return true
	})
}

func (l *exportLedger) Subscribe(conn net.Conn, listener *ServerListener) *exportSubscriber {
	l.broadcastAccess.Lock()
	defer l.broadcastAccess.Unlock()
	l.nextSubID++
	sub := &exportSubscriber{
		id:       l.nextSubID,
		conn:     conn,
		listener: listener,
		send:     make(chan controlMessage, controlSubscriberSendBuffer),
	}
	l.enqueueSnapshot(sub, sortedControlDeviceInfoValues(l.state))
	l.subs[sub.id] = sub
	return sub
}

func (l *exportLedger) RefreshListener(listener *ServerListener) {
	l.broadcastAccess.Lock()
	defer l.broadcastAccess.Unlock()
	devices := sortedControlDeviceInfoValues(l.state)
	for _, sub := range l.subs {
		if sub.listener == listener {
			l.enqueueSnapshot(sub, devices)
		}
	}
}

func (l *exportLedger) CloseSubscribers(listener *ServerListener) []net.Conn {
	l.broadcastAccess.Lock()
	defer l.broadcastAccess.Unlock()
	var conns []net.Conn
	for id, sub := range l.subs {
		if sub.listener == listener {
			conns = append(conns, sub.conn)
			delete(l.subs, id)
		}
	}
	return conns
}

func (l *exportLedger) enqueueSnapshot(sub *exportSubscriber, devices []ControlDeviceInfo) {
	l.enqueuePayload(sub, controlFrame{
		Type:    controlFrameDeviceSnapshot,
		Version: controlProtocolVersion,
	}, controlDeviceSnapshot{Devices: common.Filter(devices, func(device ControlDeviceInfo) bool {
		return sub.listener.allows(device.deviceKey())
	})})
}

func (l *exportLedger) Unsubscribe(sub *exportSubscriber) {
	l.broadcastAccess.Lock()
	delete(l.subs, sub.id)
	l.broadcastAccess.Unlock()
}

func (l *exportLedger) CloseAllSubscribers() []net.Conn {
	l.broadcastAccess.Lock()
	conns := make([]net.Conn, 0, len(l.subs))
	for _, sub := range l.subs {
		conns = append(conns, sub.conn)
	}
	l.subs = make(map[uint64]*exportSubscriber)
	l.broadcastAccess.Unlock()
	return conns
}

func (l *exportLedger) ResetForClose() {
	l.withInventoryWriteQuiet(func() {
		l.exports = make(map[string]Export)
		l.busy = make(map[string]bool)
		l.revoked = make(map[string]bool)
	})
}

func (l *exportLedger) snapshotDeviceState() []ControlDeviceInfo {
	type entry struct {
		export Export
		busy   bool
	}
	var entries []entry
	l.withInventoryRead(func() {
		entries = make([]entry, 0, len(l.exports))
		for busid, export := range l.exports {
			entries = append(entries, entry{export: export, busy: l.busy[busid]})
		}
	})
	if len(entries) == 0 {
		return nil
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return strings.Compare(a.export.BusID(), b.export.BusID())
	})
	out := make([]ControlDeviceInfo, 0, len(entries))
	for _, e := range entries {
		snapshot := e.export.Snapshot(e.busy)
		if snapshot.State == DeviceStateUnavailable && snapshot.Entry.Info.BusIDString() == "" {
			continue
		}
		out = append(out, controlDeviceInfoFromEntry(snapshot.Entry, snapshot.Backend, snapshot.StableID, snapshot.State, snapshot.RawStatus, snapshot.StatusReason))
	}
	return out
}

func (l *exportLedger) enqueueFrame(sub *exportSubscriber, frame controlFrame) {
	select {
	case sub.send <- controlMessage{Frame: frame}:
	default:
		l.logger.Debug("control subscriber ", sub.id, " lagged behind")
		_ = sub.conn.Close()
	}
}

func (l *exportLedger) enqueuePayload(sub *exportSubscriber, frame controlFrame, payload any) {
	rawPayload, err := marshalControlPayload(payload)
	if err != nil || len(rawPayload) > maxControlPayloadLength {
		l.logger.Debug("control subscriber ", sub.id, " payload encode failed; closing")
		_ = sub.conn.Close()
		return
	}
	select {
	case sub.send <- controlMessage{Frame: frame, Payload: rawPayload}:
	default:
		l.logger.Debug("control subscriber ", sub.id, " lagged behind")
		_ = sub.conn.Close()
	}
}
