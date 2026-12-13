package usbip

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type ServerService struct {
	ctx           context.Context
	cancel        context.CancelFunc
	logger        logger.ContextLogger
	listen        ListenFunc
	listenAddress M.Socksaddr
	listener      *ServerListener
	host          ExportHost
	ledger        *exportLedger

	reconcileAccess sync.Mutex

	access    sync.Mutex
	closed    bool
	listeners map[*ServerListener]struct{}
	imports   sync.WaitGroup
}

// ServerListener serves a selection of the devices exported by a ServerService.
type ServerListener struct {
	service  *ServerService
	listener net.Listener
	all      bool

	access sync.Mutex
	closed bool
	filter func(DeviceKey) bool
}

func NewServerService(ctx context.Context, options ServerOptions) (*ServerService, error) {
	if len(options.Devices) == 0 && !options.AllDevices {
		return nil, E.New("devices: at least one match is required")
	}
	for i, deviceMatch := range options.Devices {
		if deviceMatch.IsZero() {
			return nil, E.New("devices[", i, "]: at least one of busid/vendor_id/product_id/serial is required")
		}
	}
	serviceLogger := options.Logger
	if serviceLogger == nil {
		serviceLogger = logger.NOP()
	}
	matches := options.Devices
	if options.AllDevices {
		matches = nil
	}
	ctx, cancel := context.WithCancel(ctx)
	host, err := newPlatformExportHost(ctx, serviceLogger, matches)
	if err != nil {
		cancel()
		return nil, err
	}
	return newServerServiceWithHost(ctx, cancel, serviceLogger, options, host), nil
}

func newServerServiceWithHost(ctx context.Context, cancel context.CancelFunc, serviceLogger logger.ContextLogger, options ServerOptions, host ExportHost) *ServerService {
	return &ServerService{
		ctx:           ctx,
		cancel:        cancel,
		logger:        serviceLogger,
		listen:        options.Listen,
		listenAddress: options.ListenAddress,
		host:          host,
		ledger:        newExportLedger(serviceLogger),
		listeners:     make(map[*ServerListener]struct{}),
	}
}

func (s *ServerService) Start() (err error) {
	defer func() {
		if err != nil {
			s.cancel()
			_ = s.host.Close()
		}
	}()
	err = s.host.Start()
	if err != nil {
		return err
	}
	events, err := s.host.Events()
	if err != nil {
		return E.Cause(err, "subscribe topology events")
	}
	err = s.reconcileAndBroadcast(false)
	if err != nil {
		return err
	}
	tcpListener, err := s.listenTCP()
	if err != nil {
		return err
	}
	s.listener, err = s.serveListener(tcpListener, true, nil)
	if err != nil {
		return err
	}
	go s.eventLoop(events)
	return nil
}

// AddListener serves the devices with the given busids on listener, sharing
// device state and occupancy with every other listener of the service. The
// service takes ownership of listener.
func (s *ServerService) AddListener(listener net.Listener, busids []string) (*ServerListener, error) {
	return s.serveListener(listener, false, busIDFilter(busids))
}

// AddFilteredListener takes ownership of listener. The filter must be safe
// for concurrent calls and must not call back into the service.
func (s *ServerService) AddFilteredListener(listener net.Listener, filter func(DeviceKey) bool) (*ServerListener, error) {
	return s.serveListener(listener, false, filter)
}

func (s *ServerService) serveListener(listener net.Listener, all bool, filter func(DeviceKey) bool) (*ServerListener, error) {
	serverListener := &ServerListener{
		service:  s,
		listener: listener,
		all:      all,
		filter:   filter,
	}
	s.access.Lock()
	if s.closed {
		s.access.Unlock()
		_ = listener.Close()
		return nil, E.New("service closed")
	}
	s.listeners[serverListener] = struct{}{}
	s.access.Unlock()
	go s.acceptLoop(serverListener)
	return serverListener, nil
}

func busIDFilter(busids []string) func(DeviceKey) bool {
	set := make(map[string]struct{}, len(busids))
	for _, busid := range busids {
		set[busid] = struct{}{}
	}
	return func(device DeviceKey) bool {
		_, allowed := set[device.BusID]
		return allowed
	}
}

func (l *ServerListener) Addr() net.Addr {
	return l.listener.Addr()
}

func (l *ServerListener) allows(device DeviceKey) bool {
	l.access.Lock()
	defer l.access.Unlock()
	return !l.closed && (l.all || l.filter != nil && l.filter(device))
}

// SetBusIDs replaces the devices served on the listener; sessions of devices
// that are no longer served are closed.
func (l *ServerListener) SetBusIDs(busids []string) {
	l.SetDeviceFilter(busIDFilter(busids))
}

// SetDeviceFilter changes the selection and disconnects excluded devices.
// The filter has the same requirements as in AddFilteredListener.
func (l *ServerListener) SetDeviceFilter(filter func(DeviceKey) bool) {
	l.access.Lock()
	l.filter = filter
	l.access.Unlock()
	l.service.ledger.RefreshListener(l)
	l.service.ledger.revokeExcluded(l)
}

func (l *ServerListener) Close() error {
	l.access.Lock()
	if l.closed {
		l.access.Unlock()
		return nil
	}
	l.closed = true
	l.access.Unlock()
	err := l.listener.Close()
	s := l.service
	s.access.Lock()
	delete(s.listeners, l)
	s.access.Unlock()
	for _, conn := range s.ledger.CloseSubscribers(l) {
		_ = conn.Close()
	}
	s.ledger.revokeExcluded(l)
	return err
}

func (s *ServerService) Close() error {
	s.reconcileAccess.Lock()
	s.cancel()
	s.reconcileAccess.Unlock()
	s.access.Lock()
	s.closed = true
	listeners := make([]net.Listener, 0, len(s.listeners))
	for listener := range s.listeners {
		listeners = append(listeners, listener.listener)
	}
	s.access.Unlock()

	for _, conn := range s.ledger.CloseAllSubscribers() {
		_ = conn.Close()
	}
	var errs []error
	for _, listener := range listeners {
		errs = append(errs, listener.Close())
	}

	s.imports.Wait()
	s.reconcileAccess.Lock()
	defer s.reconcileAccess.Unlock()
	_ = s.host.Close()
	s.ledger.ResetForClose()
	return E.Errors(errs...)
}

func (s *ServerService) ListenAddr() net.Addr {
	if s.listener == nil {
		return nil
	}
	return s.listener.Addr()
}

func (s *ServerService) DeviceSnapshot() []ControlDeviceInfo {
	return s.ledger.StateSnapshot()
}

func (s *ServerService) SubscribeDevices(ctx context.Context, listener func([]ControlDeviceInfo)) {
	id := s.ledger.AddStateListener(listener)
	defer s.ledger.RemoveStateListener(id)
	select {
	case <-ctx.Done():
	case <-s.ctx.Done():
	}
}

func (s *ServerService) listenTCP() (net.Listener, error) {
	if s.listen != nil {
		listener, err := s.listen(s.ctx)
		if err != nil {
			return nil, err
		}
		return listener, nil
	}
	listenAddress := s.listenAddress
	if !listenAddress.IsValid() {
		listenAddress = M.ParseSocksaddrHostPort("127.0.0.1", DefaultPort)
	}
	var listenConfig net.ListenConfig
	tcpListener, err := listenConfig.Listen(s.ctx, N.NetworkTCP, listenAddress.String())
	if err != nil {
		return nil, err
	}
	s.logger.Info("tcp server started at ", tcpListener.Addr())
	return tcpListener, nil
}

func (s *ServerService) eventLoop(events <-chan struct{}) {
	for {
		select {
		case <-s.ctx.Done():
			return
		case _, ok := <-events:
			if !ok {
				return
			}
		}
		err := s.reconcileAndBroadcast(true)
		if err != nil {
			s.logger.Warn("reconcile exports: ", err)
		}
	}
}

func (s *ServerService) finishImport(reservation *importReservation, opened bool) {
	defer s.imports.Done()
	defer reservation.cancel()
	busid := reservation.export.BusID()
	s.reconcileAccess.Lock()
	revoked := reservation.ctx.Err() != nil
	var released bool
	if opened && !revoked {
		var err error
		released, err = s.host.FinishImport(busid)
		if err != nil {
			s.logger.Debug("finish import ", busid, ": ", err)
		}
	}
	s.ledger.ReleaseImport(reservation, released)
	if released || revoked {
		if err := s.reconcileLocked(true); err != nil {
			s.logger.Debug("reconcile after ", busid, ": ", err)
		}
	} else {
		s.ledger.BroadcastIfChanged()
	}
	s.reconcileAccess.Unlock()
}

func (s *ServerService) reconcileAndBroadcast(notify bool) error {
	s.reconcileAccess.Lock()
	defer s.reconcileAccess.Unlock()
	return s.reconcileLocked(notify)
}

func (s *ServerService) reconcileLocked(notify bool) error {
	if s.ctx.Err() != nil {
		return nil
	}
	inventory, err := s.host.Reconcile(s.ledger.IsReserved)
	s.ledger.ApplyHostSnapshot(inventory)
	if notify {
		s.ledger.BroadcastIfChanged()
	} else {
		s.ledger.SeedBroadcastState()
	}
	return err
}

func (s *ServerService) handleStandardConn(conn net.Conn, listener *ServerListener, header OpHeader) {
	defer conn.Close()
	switch header.Code {
	case OpReqDevList:
		entries := s.buildDevListEntries(listener)
		err := WriteOpRepDevList(conn, entries)
		if err != nil {
			s.logger.Debug("write devlist: ", err)
		}
	case OpReqImport:
		busid, err := ReadOpReqImportBody(conn)
		if err != nil {
			s.logger.Debug("read import body: ", err)
			break
		}
		_ = conn.SetReadDeadline(time.Time{})
		s.handleImportBusID(conn, listener, busid)
	default:
		s.logger.Debug(fmt.Sprintf("unknown opcode 0x%04x", header.Code))
	}
}

func (s *ServerService) handleControlConn(conn net.Conn, listener *ServerListener) {
	defer conn.Close()
	var reader controlReader
	helloMessage, err := reader.read(conn)
	if err != nil {
		s.logger.Debug("read control hello: ", err)
		return
	}
	hello := helloMessage.Frame
	if hello.Type != controlFrameHello {
		s.logger.Debug("unexpected control frame ", hello.Type, " before hello")
		return
	}
	if hello.Version != controlProtocolVersion {
		s.logger.Debug("unsupported control version ", hello.Version)
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	sub := s.ledger.Subscribe(conn, listener)
	defer s.ledger.Unsubscribe(sub)
	_ = conn.SetWriteDeadline(time.Now().Add(controlWriteTimeout))
	err = writeControlMessage(conn, controlFrame{
		Type:    controlFrameAck,
		Version: controlProtocolVersion,
	}, nil)
	_ = conn.SetWriteDeadline(time.Time{})
	if err != nil {
		s.logger.Debug("write control ack: ", err)
		return
	}
	readDone := make(chan struct{})
	go s.readControlConn(sub, readDone)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-readDone:
			return
		case message := <-sub.send:
			_ = conn.SetWriteDeadline(time.Now().Add(controlWriteTimeout))
			err = writeControlMessage(conn, message.Frame, message.Payload)
			_ = conn.SetWriteDeadline(time.Time{})
			if err != nil {
				s.logger.Debug("write control frame: ", err)
				return
			}
		}
	}
}

func (s *ServerService) buildDevListEntries(listener *ServerListener) []DeviceEntry {
	exports := s.ledger.AvailableExports()
	if len(exports) == 0 {
		return nil
	}
	entries := make([]DeviceEntry, 0, len(exports))
	for _, export := range exports {
		snapshot := export.Snapshot(false)
		if snapshot.State != DeviceStateIdle || !listener.allows(entryDeviceKey(snapshot.Entry)) {
			continue
		}
		entries = append(entries, snapshot.Entry)
	}
	return entries
}

func (s *ServerService) handleImportBusID(conn net.Conn, listener *ServerListener, busid string) {
	s.reconcileAccess.Lock()
	if s.ctx.Err() != nil {
		s.reconcileAccess.Unlock()
		return
	}
	reservation, status := s.ledger.TryReserveForImport(s.ctx, busid, listener)
	if reservation != nil {
		s.imports.Add(1)
	}
	s.reconcileAccess.Unlock()
	if reservation == nil {
		s.logger.Info("import rejected (", (&ImportRejectedError{BusID: busid, Status: status}).Error(), ")")
		_ = WriteOpRepImport(conn, OpRepImport, status, nil)
		return
	}
	var session DataSession
	defer func() {
		if session != nil {
			_ = session.Close()
		}
		s.finishImport(reservation, session != nil)
	}()
	stop := closeConnOnContextDone(reservation.ctx, conn)
	defer stop()
	export := reservation.export
	info, err := export.DeviceInfo()
	if err != nil {
		s.logger.Warn("refresh ", busid, ": ", err)
		_ = WriteOpRepImport(conn, OpRepImport, OpStatusDeviceError, nil)
		return
	}
	if reservation.ctx.Err() != nil {
		return
	}
	session, err = export.NewServerDataSession(reservation.ctx, conn)
	if err != nil {
		s.logger.Warn("open data session ", busid, ": ", err)
		_ = WriteOpRepImport(conn, OpRepImport, OpStatusDeviceError, nil)
		return
	}
	if reservation.ctx.Err() != nil {
		return
	}
	s.ledger.BroadcastIfChanged()
	err = WriteOpRepImport(conn, OpRepImport, OpStatusOK, &info)
	if err != nil {
		s.logger.Warn("reply import ", busid, ": ", err)
		return
	}
	err = session.Start()
	if err != nil {
		s.logger.Warn("start data session ", busid, ": ", err)
		return
	}
	s.logger.Info("attached ", busid, " to remote ", conn.RemoteAddr())
	select {
	case <-session.Done():
	case <-reservation.ctx.Done():
	}
}
