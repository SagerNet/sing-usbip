package usbip

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

const (
	clientReconnectDelay         = 5 * time.Second
	controlPingInterval          = 10 * time.Second
	controlReadTimeout           = 30 * time.Second
	controlWriteTimeout          = 5 * time.Second
	controlSessionIdleHint       = "control session lost"
	controlHandshakeBackoffStart = time.Second
	controlHandshakeBackoffMax   = 30 * time.Second
	devListPollInterval          = 5 * time.Second

	opExchangeWriteTimeout = 5 * time.Second
	opExchangeReadTimeout  = 30 * time.Second

	maxImmediateReconnects        = 3
	controlSessionHealthyDuration = 30 * time.Second
)

var (
	errImmediateReconnect = E.New("usbip control reconnect")
	errControlTransient   = E.New("usbip control transient")
)

type ImportRejectedError struct {
	BusID  string
	Status uint32
}

func (e *ImportRejectedError) Error() string {
	switch e.Status {
	case OpStatusDeviceBusy:
		return "import " + e.BusID + ": device busy"
	case OpStatusDeviceError:
		return "import " + e.BusID + ": device error"
	case OpStatusNoDevice:
		return "import " + e.BusID + ": device not found"
	default:
		return fmt.Sprint("import ", e.BusID, ": rejected with status ", e.Status)
	}
}

type RemoteClientOptions struct {
	Logger        logger.ContextLogger
	Dialer        N.Dialer
	ServerAddress M.Socksaddr
}

type RemoteClient struct {
	ctx        context.Context
	cancel     context.CancelFunc
	logger     logger.ContextLogger
	dialer     N.Dialer
	serverAddr M.Socksaddr
	done       chan struct{}
	startOnce  sync.Once

	stateAccess sync.Mutex
	devices     []ControlDeviceInfo
	err         error

	listenerAccess sync.Mutex
	nextListenerID uint64
	listeners      map[uint64]func([]ControlDeviceInfo, error)
}

func NewRemoteClient(ctx context.Context, options RemoteClientOptions) (*RemoteClient, error) {
	serverAddress := options.ServerAddress
	outboundDialer := options.Dialer
	if outboundDialer == nil {
		if !serverAddress.IsValid() {
			return nil, E.New("missing server address")
		}
		outboundDialer = N.SystemDialer
	}
	if serverAddress.IsValid() && serverAddress.Port == 0 {
		serverAddress.Port = DefaultPort
	}
	clientLogger := options.Logger
	if clientLogger == nil {
		clientLogger = logger.NOP()
	}
	ctx, cancel := context.WithCancel(ctx)
	return &RemoteClient{
		ctx:        ctx,
		cancel:     cancel,
		logger:     clientLogger,
		dialer:     outboundDialer,
		serverAddr: serverAddress,
		done:       make(chan struct{}),
		listeners:  make(map[uint64]func([]ControlDeviceInfo, error)),
	}, nil
}

func (c *RemoteClient) Start() error {
	c.startOnce.Do(func() { go c.run() })
	return c.ctx.Err()
}

func (c *RemoteClient) Close() error {
	c.cancel()
	c.startOnce.Do(func() { close(c.done) })
	<-c.done
	return nil
}

// DeviceSnapshot returns nil devices until the first snapshot, then retains
// the last known devices while the connection is failing.
func (c *RemoteClient) DeviceSnapshot() ([]ControlDeviceInfo, error) {
	c.stateAccess.Lock()
	defer c.stateAccess.Unlock()
	return c.devices, c.err
}

func (c *RemoteClient) Devices() []ControlDeviceInfo {
	devices, _ := c.DeviceSnapshot()
	return devices
}

func (c *RemoteClient) Err() error {
	_, err := c.DeviceSnapshot()
	return err
}

// SubscribeDevices calls listener with the current state and again on every
// change of the device list or the connection error, until ctx is done.
func (c *RemoteClient) SubscribeDevices(ctx context.Context, listener func(devices []ControlDeviceInfo, err error)) {
	c.listenerAccess.Lock()
	c.nextListenerID++
	id := c.nextListenerID
	c.listeners[id] = listener
	devices, err := c.DeviceSnapshot()
	listener(devices, err)
	c.listenerAccess.Unlock()
	defer func() {
		c.listenerAccess.Lock()
		delete(c.listeners, id)
		c.listenerAccess.Unlock()
	}()
	select {
	case <-ctx.Done():
	case <-c.ctx.Done():
	}
}

// Import performs the OP_REQ_IMPORT handshake for busid and returns the
// connection positioned at the start of the USB/IP data phase. A rejection
// by the server is reported as *ImportRejectedError.
func (c *RemoteClient) Import(ctx context.Context, busid string) (net.Conn, DeviceInfoTruncated, error) {
	return importDevice(ctx, c.dialer, c.serverAddr, busid)
}

func (c *RemoteClient) updateState(devices []ControlDeviceInfo, err error) {
	c.listenerAccess.Lock()
	defer c.listenerAccess.Unlock()
	c.stateAccess.Lock()
	changed := (c.devices == nil) != (devices == nil) || !slices.EqualFunc(c.devices, devices, controlDeviceInfoEqual) || errorString(c.err) != errorString(err)
	c.devices = devices
	c.err = err
	c.stateAccess.Unlock()
	if !changed {
		return
	}
	for _, listener := range c.listeners {
		listener(devices, err)
	}
}

func (c *RemoteClient) updateDevices(devices []ControlDeviceInfo) {
	c.updateState(devices, nil)
}

func (c *RemoteClient) updateError(err error) {
	c.updateState(c.Devices(), err)
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (c *RemoteClient) run() {
	defer close(c.done)

	var transientStreak int
	var immediateStreak int
	backoff := controlHandshakeBackoffStart
	immediate := true

	for {
		if !immediate {
			delay := clientReconnectDelay
			if transientStreak > 0 {
				delay = backoff
				backoff *= 2
				if backoff > controlHandshakeBackoffMax {
					backoff = controlHandshakeBackoffMax
				}
			}
			if !sleepCtx(c.ctx, delay) {
				return
			}
		}
		immediate = false

		sessionStart := time.Now()
		err := c.runSession()
		if c.ctx.Err() != nil {
			return
		}
		if time.Since(sessionStart) >= controlSessionHealthyDuration {
			immediateStreak = 0
		}
		if err == nil {
			immediate = true
			continue
		}
		c.updateError(err)

		if errors.Is(err, errControlTransient) {
			transientStreak++
			c.logger.Warn("control handshake ", c.serverAddr, ": ", err)
			continue
		}

		c.logger.Error("control ", c.serverAddr, ": ", err)
		transientStreak = 0
		backoff = controlHandshakeBackoffStart
		if errors.Is(err, errImmediateReconnect) && immediateStreak < maxImmediateReconnects {
			immediateStreak++
			immediate = true
		}
	}
}

func (c *RemoteClient) runSession() error {
	conn, err := c.dialer.DialContext(c.ctx, N.NetworkTCP, c.serverAddr)
	if err != nil {
		return E.Cause(err, "dial ", c.serverAddr)
	}
	err = c.runControlSession(conn)
	if !errors.Is(err, errControlTransient) {
		return err
	}
	entries, devListErr := fetchDevList(c.ctx, c.dialer, c.serverAddr)
	if devListErr != nil {
		return E.Cause(errControlTransient, "fetch device list: ", devListErr)
	}
	c.logger.Debug("polling USB/IP device list on ", c.serverAddr)
	retryControl := time.Now().Add(time.Minute)
	c.updateDevices(controlDeviceInfoFromDevList(entries))
	for {
		if !sleepCtx(c.ctx, devListPollInterval) {
			return nil
		}
		if !time.Now().Before(retryControl) {
			return nil
		}
		entries, err = fetchDevList(c.ctx, c.dialer, c.serverAddr)
		if err != nil {
			return E.Cause(err, "poll device list")
		}
		c.updateDevices(controlDeviceInfoFromDevList(entries))
	}
}

func (c *RemoteClient) runControlSession(conn net.Conn) error {
	defer conn.Close()
	stopCloseOnCancel := closeConnOnContextDone(c.ctx, conn)
	defer stopCloseOnCancel()

	_ = conn.SetWriteDeadline(time.Now().Add(controlWriteTimeout))
	_ = conn.SetReadDeadline(time.Now().Add(controlWriteTimeout))
	err := controlHandshake(conn)
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Time{})
	_ = conn.SetReadDeadline(time.Time{})

	pingDone := make(chan struct{})
	go c.controlPingLoop(conn, pingDone)
	defer close(pingDone)

	var reader controlReader
	for {
		err = conn.SetReadDeadline(time.Now().Add(controlReadTimeout))
		if err != nil {
			return err
		}
		var message controlMessage
		message, err = reader.read(conn)
		if err != nil {
			return E.Cause(errImmediateReconnect, controlSessionIdleHint, ": ", err)
		}
		switch message.Frame.Type {
		case controlFrameDeviceSnapshot:
			var snapshot controlDeviceSnapshot
			err = unmarshalControlPayload(message.Payload, &snapshot)
			if err != nil {
				return E.Cause(errImmediateReconnect, "read device snapshot: ", err)
			}
			c.updateDevices(sortedControlDeviceInfoValues(controlDeviceInfoMap(snapshot.Devices)))
		case controlFramePong:
		default:
			return E.Cause(errImmediateReconnect, "unexpected control frame ", message.Frame.Type)
		}
	}
}

func (c *RemoteClient) controlPingLoop(conn net.Conn, done <-chan struct{}) {
	ticker := time.NewTicker(controlPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-done:
			return
		case <-ticker.C:
			_ = conn.SetWriteDeadline(time.Now().Add(controlWriteTimeout))
			err := writeControlMessage(conn, controlFrame{
				Type:    controlFramePing,
				Version: controlProtocolVersion,
			}, nil)
			_ = conn.SetWriteDeadline(time.Time{})
			if err != nil {
				_ = conn.Close()
				return
			}
		}
	}
}

func controlDeviceInfoFromDevList(entries []DeviceEntry) []ControlDeviceInfo {
	devices := make([]ControlDeviceInfo, 0, len(entries))
	for _, entry := range entries {
		devices = append(devices, controlDeviceInfoFromEntry(entry, BackendIDUnspecified, "", DeviceStateIdle, 0, ""))
	}
	return sortedControlDeviceInfoValues(controlDeviceInfoMap(devices))
}

func controlHandshake(conn net.Conn) error {
	_, err := conn.Write(controlPreface[:])
	if err != nil {
		return E.Cause(errControlTransient, "write control preface: ", err)
	}
	err = writeControlMessage(conn, controlFrame{
		Type:    controlFrameHello,
		Version: controlProtocolVersion,
	}, nil)
	if err != nil {
		return E.Cause(errControlTransient, "write control hello: ", err)
	}
	var ackReader controlReader
	ackMessage, err := ackReader.read(conn)
	if err != nil {
		return E.Cause(errControlTransient, "read control ack: ", err)
	}
	if len(ackMessage.Payload) > 0 {
		return E.Cause(errControlTransient, "unexpected control ack payload length ", len(ackMessage.Payload))
	}
	ack := ackMessage.Frame
	if ack.Type != controlFrameAck {
		return E.Cause(errControlTransient, "unexpected control ack frame ", ack.Type)
	}
	if ack.Version != controlProtocolVersion {
		return E.Cause(errControlTransient, "unsupported control version ", ack.Version)
	}
	return nil
}

// FetchDeviceEntries prefers the control snapshot, which also carries serial
// numbers and product names. Standard servers require a fresh connection.
func FetchDeviceEntries(ctx context.Context, dialer N.Dialer, serverAddr M.Socksaddr) ([]DeviceEntry, error) {
	conn, err := dialer.DialContext(ctx, N.NetworkTCP, serverAddr)
	if err != nil {
		return nil, err
	}
	stop := closeConnOnContextDone(ctx, conn)
	_ = conn.SetDeadline(time.Now().Add(controlWriteTimeout))
	entries, err := FetchControlDeviceEntries(conn)
	stop()
	_ = conn.Close()
	if errors.Is(err, errControlTransient) && ctx.Err() == nil {
		return fetchDevList(ctx, dialer, serverAddr)
	}
	return entries, err
}

func FetchControlDeviceEntries(conn net.Conn) ([]DeviceEntry, error) {
	err := controlHandshake(conn)
	if err != nil {
		return nil, err
	}
	var reader controlReader
	for {
		var message controlMessage
		message, err = reader.read(conn)
		if err != nil {
			return nil, E.Cause(err, "read control frame")
		}
		switch message.Frame.Type {
		case controlFrameDeviceSnapshot:
			var snapshot controlDeviceSnapshot
			err = unmarshalControlPayload(message.Payload, &snapshot)
			if err != nil {
				return nil, E.Cause(err, "read device snapshot")
			}
			return controlDeviceInfoToEntries(snapshot.Devices, true), nil
		case controlFramePong:
		default:
			return nil, E.New("unexpected control frame ", message.Frame.Type)
		}
	}
}

// ProbeServer checks for a valid USB/IP device list, including an empty list.
func ProbeServer(ctx context.Context, serverAddr M.Socksaddr) error {
	_, err := fetchDevList(ctx, N.SystemDialer, serverAddr)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func fetchDevList(ctx context.Context, dialer N.Dialer, serverAddr M.Socksaddr) ([]DeviceEntry, error) {
	conn, err := dialer.DialContext(ctx, N.NetworkTCP, serverAddr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stopCloseOnCancel := closeConnOnContextDone(ctx, conn)
	defer stopCloseOnCancel()
	_ = conn.SetWriteDeadline(time.Now().Add(opExchangeWriteTimeout))
	err = WriteOpHeader(conn, OpReqDevList, OpStatusOK)
	_ = conn.SetWriteDeadline(time.Time{})
	if err != nil {
		return nil, E.Cause(err, "send OP_REQ_DEVLIST")
	}
	_ = conn.SetReadDeadline(time.Now().Add(opExchangeReadTimeout))
	header, err := ReadOpHeader(conn)
	if err != nil {
		return nil, E.Cause(err, "read OP_REP_DEVLIST header")
	}
	if header.Version != ProtocolVersion {
		return nil, E.New("unexpected reply version ", fmt.Sprintf("0x%04x", header.Version))
	}
	if header.Code != OpRepDevList || header.Status != OpStatusOK {
		return nil, E.New("OP_REP_DEVLIST status=", header.Status, " code=", fmt.Sprintf("0x%04x", header.Code))
	}
	return ReadOpRepDevListBody(conn)
}

func importDevice(ctx context.Context, dialer N.Dialer, serverAddr M.Socksaddr, busid string) (net.Conn, DeviceInfoTruncated, error) {
	conn, err := dialer.DialContext(ctx, N.NetworkTCP, serverAddr)
	if err != nil {
		return nil, DeviceInfoTruncated{}, E.Cause(err, "dial ", serverAddr)
	}
	releaseConn := true
	defer func() {
		if releaseConn {
			_ = conn.Close()
		}
	}()
	stopCloseOnCancel := closeConnOnContextDone(ctx, conn)
	defer stopCloseOnCancel()

	_ = conn.SetWriteDeadline(time.Now().Add(opExchangeWriteTimeout))
	err = WriteOpReqImport(conn, busid)
	_ = conn.SetWriteDeadline(time.Time{})
	if err != nil {
		return nil, DeviceInfoTruncated{}, E.Cause(err, "write OP_REQ_IMPORT")
	}
	_ = conn.SetReadDeadline(time.Now().Add(opExchangeReadTimeout))
	header, err := ReadOpHeader(conn)
	if err != nil {
		return nil, DeviceInfoTruncated{}, E.Cause(err, "read OP_REP_IMPORT header")
	}
	if header.Version != ProtocolVersion {
		return nil, DeviceInfoTruncated{}, E.New("unexpected reply version ", fmt.Sprintf("0x%04x", header.Version))
	}
	if header.Code != OpRepImport {
		return nil, DeviceInfoTruncated{}, E.New("unexpected reply code ", fmt.Sprintf("0x%04x", header.Code))
	}
	if header.Status != OpStatusOK {
		return nil, DeviceInfoTruncated{}, &ImportRejectedError{BusID: busid, Status: header.Status}
	}
	info, err := ReadOpRepImportBody(conn)
	if err != nil {
		return nil, DeviceInfoTruncated{}, E.Cause(err, "read OP_REP_IMPORT body")
	}
	_ = conn.SetReadDeadline(time.Time{})
	replyBusID := info.BusIDString()
	if replyBusID != busid {
		return nil, DeviceInfoTruncated{}, E.New("server attached ", replyBusID, " instead of ", busid)
	}
	releaseConn = false
	return conn, info, nil
}
