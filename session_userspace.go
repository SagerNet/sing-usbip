package usbip

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
)

var _ DataSession = (*userspaceURBSession)(nil)

const (
	maxPendingSubmits     = 1024
	maxPendingSubmitBytes = 64 << 20
)

type userspaceURBSession struct {
	ctx    context.Context
	logger logger.ContextLogger
	conn   net.Conn
	engine URBEngine

	writeAccess  sync.Mutex
	access       sync.Mutex
	pending      map[uint32]*userspaceSubmit
	pendingBytes int
	endpoints    map[uint8][]*userspaceSubmit
	wg           sync.WaitGroup
	draining     bool

	done     chan struct{}
	doneOnce sync.Once
	runErr   error

	fatalOnce sync.Once
	fatalErr  error

	stateAccess sync.Mutex
	started     bool
	closed      bool
	closeOnce   sync.Once
	closeErr    error
}

type userspaceSubmit struct {
	command   SubmitCommand
	endpoint  uint8
	unlink    *UnlinkCommand
	finished  chan struct{}
	abortDone chan struct{}
}

func newUserspaceURBSession(ctx context.Context, logger logger.ContextLogger, conn net.Conn, engine URBEngine) *userspaceURBSession {
	return &userspaceURBSession{
		ctx:       ctx,
		logger:    logger,
		conn:      conn,
		engine:    engine,
		pending:   make(map[uint32]*userspaceSubmit),
		endpoints: make(map[uint8][]*userspaceSubmit),
		done:      make(chan struct{}),
	}
}

func (s *userspaceURBSession) Done() <-chan struct{} {
	return s.done
}

func (s *userspaceURBSession) Err() error {
	return s.runErr
}

func (s *userspaceURBSession) Start() error {
	s.stateAccess.Lock()
	defer s.stateAccess.Unlock()
	if s.started || s.closed {
		return nil
	}
	s.started = true
	go s.run()
	return nil
}

func (s *userspaceURBSession) Close() error {
	s.closeOnce.Do(func() {
		s.stateAccess.Lock()
		started := s.started
		s.closed = true
		s.stateAccess.Unlock()
		s.closeErr = common.Close(s.conn)
		if started {
			<-s.done
		} else {
			s.markDone(nil)
		}
		_ = s.engine.Close()
	})
	return s.closeErr
}

func (s *userspaceURBSession) markDone(err error) {
	s.doneOnce.Do(func() {
		s.runErr = err
		close(s.done)
	})
}

func (s *userspaceURBSession) run() {
	err := s.serve()
	if err != nil && (errors.Is(err, io.EOF) || E.IsClosedOrCanceled(err)) {
		err = nil
	}
	fatal := s.loadFatal()
	if fatal != nil {
		err = fatal
	}
	s.markDone(err)
}

func (s *userspaceURBSession) failFatal(err error) {
	s.fatalOnce.Do(func() {
		s.stateAccess.Lock()
		s.fatalErr = err
		s.stateAccess.Unlock()
		s.logger.Warn("device gone, tearing down session: ", err)
		_ = s.conn.Close()
	})
}

func (s *userspaceURBSession) loadFatal() error {
	s.stateAccess.Lock()
	defer s.stateAccess.Unlock()
	return s.fatalErr
}

func (s *userspaceURBSession) serve() error {
	stopCloseOnCancel := closeConnOnContextDone(s.ctx, s.conn)
	defer stopCloseOnCancel()
	defer s.drainSubmits()
	for {
		header, err := ReadDataHeader(s.conn)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch header.Command {
		case CmdSubmit:
			command, err := ReadSubmitCommandBody(s.conn, header)
			if err != nil {
				return err
			}
			if err = s.enqueueSubmit(command); err != nil {
				return err
			}
		case CmdUnlink:
			command, err := ReadUnlinkCommandBody(s.conn, header)
			if err != nil {
				return err
			}
			if err = s.unlinkSubmit(command); err != nil {
				return err
			}
		default:
			return E.New("unexpected USB/IP command ", fmt.Sprintf("0x%08x", header.Command))
		}
	}
}

// Each endpoint processes its own queue. Both directions of endpoint zero
// share a single control pipe.
func (s *userspaceURBSession) enqueueSubmit(command SubmitCommand) error {
	var endpoint uint8
	if command.Header.Endpoint != 0 {
		endpoint = commandEndpoint(command)
	}
	seq := command.Header.SeqNum
	s.access.Lock()
	defer s.access.Unlock()
	if _, exists := s.pending[seq]; exists {
		return E.New("duplicate submit seqnum ", seq)
	}
	if len(s.pending) >= maxPendingSubmits {
		return E.New("too many outstanding submits (", len(s.pending), ")")
	}
	if s.pendingBytes+len(command.Buffer) > maxPendingSubmitBytes {
		return E.New("outstanding submit payloads exceed ", maxPendingSubmitBytes, " bytes")
	}
	request := &userspaceSubmit{command: command, endpoint: endpoint}
	s.pending[seq] = request
	s.pendingBytes += len(command.Buffer)
	s.endpoints[endpoint] = append(s.endpoints[endpoint], request)
	if len(s.endpoints[endpoint]) == 1 {
		s.wg.Add(1)
		go s.runEndpoint(request)
	}
	return nil
}

func (s *userspaceURBSession) runEndpoint(request *userspaceSubmit) {
	defer s.wg.Done()
	endpoint := request.endpoint
	for {
		s.access.Lock()
		skip := request.unlink != nil || s.draining
		s.access.Unlock()
		var response SubmitResponse
		var submitErr error
		if !skip {
			response, submitErr = s.handleSubmit(request.command)
		}

		// Commit the completion and write it in the same order. A late
		// CMD_UNLINK must never overtake the corresponding RET_SUBMIT.
		s.writeAccess.Lock()
		s.access.Lock()
		delete(s.pending, request.command.Header.SeqNum)
		s.pendingBytes -= len(request.command.Buffer)
		unlink := request.unlink
		draining := s.draining
		if request.finished != nil {
			close(request.finished)
		}
		s.access.Unlock()
		var err error
		if !draining {
			// usbfs discards an active URB with usb_kill_urb (-ENOENT).
			if unlink != nil && (skip || response.Status == usbipStatusECONNRESET || response.Status == usbipStatusENOENT) {
				err = s.writeUnlink(*unlink, usbipStatusECONNRESET)
			} else {
				// A completed transfer won the race with AbortEndpoint. Keep
				// its result and acknowledge the redundant unlink afterwards.
				err = WriteSubmitResponse(s.conn, response)
				if err == nil && unlink != nil {
					err = s.writeUnlink(*unlink, 0)
				}
			}
		}
		s.writeAccess.Unlock()
		// AbortEndpoint acts on the whole pipe. Do not let a late abort
		// hit the next transfer, even if the queue was empty at unlink.
		if request.abortDone != nil {
			<-request.abortDone
		}
		if err != nil || submitErr != nil {
			s.failFatal(E.Errors(err, submitErr))
			return
		}
		s.access.Lock()
		queue := s.endpoints[endpoint]
		if s.draining || len(queue) == 1 {
			delete(s.endpoints, endpoint)
			s.access.Unlock()
			return
		}
		queue[0] = nil
		s.endpoints[endpoint] = queue[1:]
		request = queue[1]
		s.access.Unlock()
	}
}

func (s *userspaceURBSession) unlinkSubmit(command UnlinkCommand) error {
	s.access.Lock()
	request := s.pending[command.SeqNum]
	var status int32
	if request != nil && request.unlink == nil {
		queue := s.endpoints[request.endpoint]
		if queue[0] == request {
			request.unlink = &command
			s.abortSubmit(request)
			s.access.Unlock()
			return nil
		}
		index := slices.Index(queue, request)
		s.endpoints[request.endpoint] = slices.Delete(queue, index, index+1)
		delete(s.pending, command.SeqNum)
		s.pendingBytes -= len(request.command.Buffer)
		status = usbipStatusECONNRESET
	}
	s.access.Unlock()
	s.writeAccess.Lock()
	defer s.writeAccess.Unlock()
	return s.writeUnlink(command, status)
}

func (s *userspaceURBSession) writeUnlink(command UnlinkCommand, status int32) error {
	header := command.Header
	header.Command = RetUnlink
	return WriteUnlinkResponse(s.conn, UnlinkResponse{Header: header, Status: status})
}

// Called with access held. The first abort can race with the driver
// queueing the transfer. Retry until the submission has returned.
func (s *userspaceURBSession) abortSubmit(request *userspaceSubmit) {
	if request.finished != nil {
		return
	}
	request.finished = make(chan struct{})
	request.abortDone = make(chan struct{})
	go func() {
		defer close(request.abortDone)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-request.finished:
				return
			default:
			}
			err := s.engine.AbortEndpoint(request.endpoint)
			if err != nil {
				s.logger.Debug("abort endpoint ", fmt.Sprintf("0x%02x", request.endpoint), ": ", err)
			}
			select {
			case <-request.finished:
				return
			case <-ticker.C:
			}
		}
	}()
}

func (s *userspaceURBSession) drainSubmits() {
	_ = s.conn.Close()
	s.access.Lock()
	s.draining = true
	for _, queue := range s.endpoints {
		request := queue[0]
		if s.pending[request.command.Header.SeqNum] == request {
			s.abortSubmit(request)
		}
	}
	s.access.Unlock()
	s.wg.Wait()
}

func (s *userspaceURBSession) handleSubmit(command SubmitCommand) (SubmitResponse, error) {
	response := SubmitResponse{
		Header: DataHeader{
			Command:   RetSubmit,
			SeqNum:    command.Header.SeqNum,
			DevID:     command.Header.DevID,
			Direction: command.Header.Direction,
			Endpoint:  command.Header.Endpoint,
		},
		StartFrame:      command.StartFrame,
		NumberOfPackets: command.NumberOfPackets,
		IsoPackets:      slices.Clone(command.IsoPackets),
	}
	buffer := command.Buffer
	if command.Header.Direction == USBIPDirIn && command.TransferBufferLength > 0 {
		buffer = make([]byte, int(command.TransferBufferLength))
	}
	endpoint := commandEndpoint(command)
	result := s.engine.Submit(URBRequest{
		Command:    command,
		Endpoint:   endpoint,
		Buffer:     buffer,
		IsoPackets: response.IsoPackets,
	})
	if result.Error != nil {
		response.Status = usbipStatusEIO
		return response, E.Cause(result.Error, "submit seq ", command.Header.SeqNum, " endpoint ", fmt.Sprintf("0x%02x", endpoint))
	}
	response.Status = result.Status
	if result.IsoPackets != nil {
		response.IsoPackets = result.IsoPackets
	}
	actual := result.ActualLength
	if actual < 0 {
		actual = 0
	}
	response.ActualLength = actual
	if command.Header.Direction == USBIPDirIn && actual > 0 {
		if command.NumberOfPackets > 0 {
			response.Buffer = packIsoInResponseBuffer(result.Buffer, response.IsoPackets)
			response.ActualLength = int32(len(response.Buffer))
		} else {
			response.Buffer = result.Buffer[:min(int(actual), len(result.Buffer))]
		}
	}
	return response, nil
}

func packIsoInResponseBuffer(buffer []byte, packets []IsoPacketDescriptor) []byte {
	var total int
	for i := range packets {
		length := int(packets[i].ActualLength)
		if length <= 0 {
			packets[i].ActualLength = 0
			continue
		}
		offset := int(packets[i].Offset)
		if offset < 0 || offset >= len(buffer) {
			packets[i].ActualLength = 0
			continue
		}
		if offset+length > len(buffer) {
			length = len(buffer) - offset
			packets[i].ActualLength = int32(length)
		}
		total += length
	}
	if total == 0 {
		return nil
	}
	packed := make([]byte, 0, total)
	for i := range packets {
		length := int(packets[i].ActualLength)
		if length <= 0 {
			continue
		}
		offset := int(packets[i].Offset)
		packed = append(packed, buffer[offset:offset+length]...)
	}
	return packed
}

func commandEndpoint(command SubmitCommand) uint8 {
	endpoint := uint8(command.Header.Endpoint & 0x0f)
	if command.Header.Direction == USBIPDirIn {
		endpoint |= 0x80
	}
	return endpoint
}
