package usbip

import (
	"context"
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
	busy            map[string]*importReservation
}

// Keep the original device reserved until its session has stopped. A bus ID
// can be reused by a different device between two inventory updates.
type importReservation struct {
	export   Export
	listener *ServerListener
	device   DeviceKey
	ctx      context.Context
	cancel   context.CancelFunc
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
		busy:           make(map[string]*importReservation),
	}
}

func (l *exportLedger) IsReserved(busid string) bool {
	l.inventoryAccess.Lock()
	defer l.inventoryAccess.Unlock()
	return l.busy[busid] != nil
}

func (l *exportLedger) AvailableExports() []Export {
	l.inventoryAccess.Lock()
	out := make([]Export, 0, len(l.exports))
	for busid, export := range l.exports {
		if l.busy[busid] == nil {
			out = append(out, export)
		}
	}
	l.inventoryAccess.Unlock()
	slices.SortFunc(out, func(a, b Export) int {
		return strings.Compare(a.BusID(), b.BusID())
	})
	return out
}

func (l *exportLedger) ApplyHostSnapshot(inventory ExportInventory) {
	l.inventoryAccess.Lock()
	defer l.inventoryAccess.Unlock()
	l.exports = inventory.Exports
	for busid, reservation := range l.busy {
		if l.exports[busid] != reservation.export || slices.Contains(inventory.Revoked, busid) {
			reservation.cancel()
		}
	}
}

func (l *exportLedger) revokeExcluded(listener *ServerListener) {
	l.inventoryAccess.Lock()
	defer l.inventoryAccess.Unlock()
	for _, reservation := range l.busy {
		if reservation.listener == listener && !listener.allows(reservation.device) {
			reservation.cancel()
		}
	}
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

func (l *exportLedger) TryReserveForImport(ctx context.Context, busid string, listener *ServerListener) (*importReservation, uint32) {
	l.inventoryAccess.Lock()
	defer l.inventoryAccess.Unlock()
	export, found := l.exports[busid]
	if !found {
		return nil, OpStatusNoDevice
	}
	snapshot := export.Snapshot(false)
	key := entryDeviceKey(snapshot.Entry)
	if !listener.allows(key) {
		return nil, OpStatusNoDevice
	}
	if l.busy[busid] != nil || snapshot.State == DeviceStateAttached {
		return nil, OpStatusDeviceBusy
	}
	if snapshot.State != DeviceStateIdle {
		return nil, OpStatusDeviceError
	}
	ctx, cancel := context.WithCancel(ctx)
	reservation := &importReservation{export: export, device: key, listener: listener, ctx: ctx, cancel: cancel}
	l.busy[busid] = reservation
	return reservation, OpStatusOK
}

func (l *exportLedger) ReleaseImport(reservation *importReservation, removeExport bool) {
	busid := reservation.device.BusID
	l.inventoryAccess.Lock()
	defer l.inventoryAccess.Unlock()
	delete(l.busy, busid)
	if removeExport && l.exports[busid] == reservation.export {
		delete(l.exports, busid)
	}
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
	l.inventoryAccess.Lock()
	l.exports = nil
	l.busy = nil
	l.inventoryAccess.Unlock()
}

func (l *exportLedger) snapshotDeviceState() []ControlDeviceInfo {
	type entry struct {
		export Export
		busy   bool
	}
	l.inventoryAccess.Lock()
	entries := make([]entry, 0, len(l.exports))
	for busid, export := range l.exports {
		entries = append(entries, entry{export: export, busy: l.busy[busid] != nil})
	}
	l.inventoryAccess.Unlock()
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
