//go:build darwin && !ios && cgo

package usbip

import (
	"context"
	"errors"
	"unsafe"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
)

const (
	usbEndpointTransferControl     uint8 = 0
	usbEndpointTransferIsochronous uint8 = 1
	usbEndpointTransferBulk        uint8 = 2
	usbEndpointTransferInterrupt   uint8 = 3
)

type darwinEndpoint struct {
	ctx    context.Context
	cancel context.CancelFunc
	logger logger.ContextLogger

	stateMachine *darwinUSBHostEndpointSM
	peer         *UsbIpPeer
	currentFrame func() uint64
	devID        uint32
	speed        uint32
	interval     int32
	key          darwinEndpointKey

	events     chan darwinControllerEvent
	workerDone chan struct{}

	setup         [8]byte
	setupSet      bool
	pausedControl uintptr
}

type pendingTransfer struct {
	transaction *UrbTransaction
	transfer    darwinCITransfer
	direction   uint32
	requestLen  int
	bufferPtr   unsafe.Pointer
	noResponse  bool
}

func newDarwinEndpoint(ctx context.Context, logger logger.ContextLogger, stateMachine *darwinUSBHostEndpointSM, peer *UsbIpPeer, currentFrame func() uint64, devID uint32, speed uint32, interval int32, key darwinEndpointKey) *darwinEndpoint {
	ctx, cancel := context.WithCancel(ctx)
	e := &darwinEndpoint{
		ctx:          ctx,
		cancel:       cancel,
		logger:       logger,
		stateMachine: stateMachine,
		peer:         peer,
		currentFrame: currentFrame,
		devID:        devID,
		speed:        speed,
		interval:     interval,
		key:          key,
		events:       make(chan darwinControllerEvent, 16),
		workerDone:   make(chan struct{}),
	}
	go e.worker()
	return e
}

func (e *darwinEndpoint) Command(message darwinCIMessage) {
	select {
	case e.events <- darwinControllerEvent{command: &message}:
	case <-e.ctx.Done():
	}
}

func (e *darwinEndpoint) EnqueueDoorbell(doorbell uint32) {
	select {
	case e.events <- darwinControllerEvent{doorbell: doorbell}:
	case <-e.ctx.Done():
	default:
		e.logger.Debug("endpoint doorbell queue overflow ", e.key.device, ".", e.key.endpoint)
	}
}

func (e *darwinEndpoint) Close() {
	e.cancel()
	<-e.workerDone
}

func (e *darwinEndpoint) Wait() {
	<-e.workerDone
}

func (e *darwinEndpoint) worker() {
	defer close(e.workerDone)
	defer e.stateMachine.Close()

	var pending *pendingTransfer
	var pendingDoorbell bool
	var previousNoResponse unsafe.Pointer

	for {
		var done <-chan struct{}
		if pending != nil {
			done = pending.transaction.Done()
		} else if pendingDoorbell {
			transfer := e.stateMachine.currentTransfer()
			if transfer.ptr == nil || !transfer.message.valid() {
				pendingDoorbell = false
				continue
			}
			noResponse := transfer.message.control&(1<<14) != 0
			if noResponse {
				if transfer.ptr == previousNoResponse {
					pendingDoorbell = false
					continue
				}
				previousNoResponse = transfer.ptr
			} else {
				previousNoResponse = nil
			}
			pending = e.startTransfer(transfer, noResponse)
			continue
		}

		select {
		case <-e.ctx.Done():
			if pending != nil {
				_ = pending.transaction.Cancel()
				e.finalizePending(pending, nil)
			}
			return
		case <-done:
			e.finalizePending(pending, nil)
			pending = nil
			pendingDoorbell = true
		case event := <-e.events:
			if event.command == nil {
				err := e.stateMachine.processDoorbell(event.doorbell)
				if err != nil {
					e.logger.Debug("process doorbell: ", err)
					continue
				}
				pendingDoorbell = true
				continue
			}
			if e.handleCommand(event.command, pending) {
				pending = nil
				pendingDoorbell = false
				previousNoResponse = nil
			}
			if event.command.messageType() == ciMsgEndpointDestroy {
				return
			}
		}
	}
}

func (e *darwinEndpoint) handleCommand(message *darwinCIMessage, pending *pendingTransfer) bool {
	inspectErr := e.stateMachine.inspect(*message)
	if inspectErr != nil {
		e.logger.Debug("inspect endpoint command: ", inspectErr)
	} else if pending != nil {
		_ = pending.transaction.Cancel()
		e.finalizePending(pending, message)
	}

	status := ciStatusSuccess
	var updatedInterval int32
	var hasUpdatedInterval bool
	switch {
	case inspectErr != nil || message.messageType() == ciMsgEndpointPause && e.stateMachine.halted():
		status = ciStatusNotPermitted
	case message.messageType() == ciMsgEndpointReset:
		e.setupSet = false
		e.pausedControl = 0
	case message.messageType() == ciMsgEndpointUpdate:
		if transferType, bInterval, ok := message.endpointDescriptor(); ok {
			updatedInterval = usbipEndpointInterval(e.speed, transferType, bInterval)
			hasUpdatedInterval = true
		}
	}
	err := e.stateMachine.respond(*message, status)
	if err != nil {
		e.logger.Debug("respond endpoint command: ", err)
	} else if hasUpdatedInterval {
		e.interval = updatedInterval
	}
	return inspectErr == nil
}

func (e *darwinEndpoint) finalizePending(pending *pendingTransfer, command *darwinCIMessage) {
	response, err := pending.transaction.Wait()
	var status int
	var length int
	switch {
	case command != nil && errors.Is(err, ErrCanceled):
		if command.messageType() == ciMsgEndpointPause && e.key.endpoint == 0 {
			e.pausedControl = uintptr(pending.transfer.ptr)
			// AppleUSBUserHCI retires a stopped status stage, but the
			// user-mode state machine resumes at the same descriptor.
			if pending.transfer.message.messageType() == ciMsgStatusTransfer {
				return
			}
		}
		status = ciStatusEndpointStopped
	case errors.Is(err, ErrCanceled), errors.Is(err, ErrPeerClosed):
		status = ciStatusOffline
	case err != nil:
		status = ciStatusError
	default:
		usbStatus, actualLength, acceptErr := pending.accept(response)
		if acceptErr != nil {
			e.logger.Debug("RET_SUBMIT validation: ", acceptErr, " (request length ", pending.requestLen, ")")
			e.cancel()
		}
		status = darwinUSBIPStatusToCIStatus(usbStatus)
		length = actualLength
	}
	if pending.noResponse {
		return
	}
	completeErr := e.stateMachine.complete(pending.transfer, status, length)
	if completeErr != nil {
		e.logger.Debug("complete transfer: ", completeErr)
		e.cancel()
	}
}

func (p *pendingTransfer) validateResponse(response SubmitResponse) (int32, error) {
	if response.ActualLength < 0 {
		return usbipStatusEPROTO, E.New("RET_SUBMIT actual_length is negative: ", response.ActualLength)
	}
	if int(response.ActualLength) > p.requestLen {
		return usbipStatusEOVERFLOW, E.New("RET_SUBMIT actual_length exceeds request length: actual_length ", response.ActualLength, ", request ", p.requestLen)
	}
	if p.direction != USBIPDirIn {
		return 0, nil
	}
	if len(response.Buffer) > p.requestLen {
		return usbipStatusEOVERFLOW, E.New("RET_SUBMIT buffer exceeds request length: buffer ", len(response.Buffer), ", request ", p.requestLen)
	}
	if len(response.IsoPackets) > 0 {
		err := ValidateIsoResponse(p.requestLen, int(response.ActualLength), response.IsoPackets, len(response.Buffer))
		if err != nil {
			return usbipStatusEPROTO, err
		}
	}
	return 0, nil
}

func (p *pendingTransfer) accept(response SubmitResponse) (int32, int, error) {
	errStatus, err := p.validateResponse(response)
	if err != nil {
		return errStatus, 0, err
	}
	actualLength := int(response.ActualLength)
	if p.direction != USBIPDirIn {
		return response.Status, actualLength, nil
	}
	copyLength := min(actualLength, len(response.Buffer))
	if copyLength > 0 && p.bufferPtr != nil {
		dst := unsafe.Slice((*byte)(p.bufferPtr), p.requestLen)
		if len(response.IsoPackets) > 0 {
			ScatterIsoResponse(dst, response.Buffer[:copyLength], response.IsoPackets)
		} else {
			copy(dst[:copyLength], response.Buffer[:copyLength])
		}
	}
	return response.Status, actualLength, nil
}

func (e *darwinEndpoint) startTransfer(transfer darwinCITransfer, noResponse bool) *pendingTransfer {
	if e.pausedControl != 0 {
		e.setupSet = e.pausedControl == uintptr(transfer.ptr)
		e.pausedControl = 0
	}
	message := transfer.message
	switch message.messageType() {
	case ciMsgSetupTransfer:
		e.setup = message.setup()
		e.setupSet = true
		if !noResponse {
			err := e.stateMachine.complete(transfer, ciStatusSuccess, 0)
			if err != nil {
				e.logger.Debug("complete setup transfer: ", err)
				e.cancel()
			}
		}
		return nil
	case ciMsgStatusTransfer:
		return e.startControlStatusTransfer(transfer, noResponse)
	case ciMsgNormalTransfer:
		if e.key.endpoint == 0 {
			return e.startControlDataTransfer(transfer, message, noResponse)
		}
		return e.startNormalTransfer(transfer, message, noResponse)
	case ciMsgIsochronousTransfer:
		return e.startIsoTransfer(transfer, message, noResponse)
	default:
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEIO), 0)
		}
		return nil
	}
}

func (e *darwinEndpoint) startControlStatusTransfer(transfer darwinCITransfer, noResponse bool) *pendingTransfer {
	if !e.setupSet {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, ciStatusSuccess, 0)
		}
		return nil
	}
	setup := e.setup
	e.setupSet = false
	if setup[6] != 0 || setup[7] != 0 {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, ciStatusSuccess, 0)
		}
		return nil
	}
	transaction, err := e.peer.Submit(SubmitCommand{
		Header: DataHeader{
			Command:   CmdSubmit,
			DevID:     e.devID,
			Direction: USBIPDirOut,
			Endpoint:  0,
		},
		NumberOfPackets: nonIsoPacketCount,
		Setup:           setup,
	})
	if err != nil {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEIO), 0)
		}
		return nil
	}
	return &pendingTransfer{
		transaction: transaction,
		transfer:    transfer,
		direction:   USBIPDirOut,
		noResponse:  noResponse,
	}
}

func (e *darwinEndpoint) startControlDataTransfer(transfer darwinCITransfer, message darwinCIMessage, noResponse bool) *pendingTransfer {
	if !e.setupSet {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEPROTO), 0)
		}
		return nil
	}
	setup := e.setup
	length := int(message.normalLength())
	direction := USBIPDirOut
	var buffer []byte
	if setup[0]&0x80 != 0 {
		direction = USBIPDirIn
	} else {
		buffer = bytesFromUnsafe(message.bufferPointer(), length)
	}
	transaction, err := e.peer.Submit(SubmitCommand{
		Header: DataHeader{
			Command:   CmdSubmit,
			DevID:     e.devID,
			Direction: direction,
			Endpoint:  0,
		},
		TransferBufferLength: int32(length),
		NumberOfPackets:      nonIsoPacketCount,
		Setup:                setup,
		Buffer:               buffer,
	})
	if err != nil {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEIO), 0)
		}
		return nil
	}
	return &pendingTransfer{
		transaction: transaction,
		transfer:    transfer,
		direction:   direction,
		requestLen:  length,
		bufferPtr:   message.bufferPointer(),
		noResponse:  noResponse,
	}
}

func (e *darwinEndpoint) startNormalTransfer(transfer darwinCITransfer, message darwinCIMessage, noResponse bool) *pendingTransfer {
	length := int(message.normalLength())
	direction := USBIPDirOut
	var buffer []byte
	if e.key.endpoint&0x80 != 0 {
		direction = USBIPDirIn
	} else {
		buffer = bytesFromUnsafe(message.bufferPointer(), length)
	}
	transaction, err := e.peer.Submit(SubmitCommand{
		Header: DataHeader{
			Command:   CmdSubmit,
			DevID:     e.devID,
			Direction: direction,
			Endpoint:  uint32(e.key.endpoint & 0x0f),
		},
		TransferBufferLength: int32(length),
		NumberOfPackets:      nonIsoPacketCount,
		Interval:             e.interval,
		Buffer:               buffer,
	})
	if err != nil {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEIO), 0)
		}
		return nil
	}
	return &pendingTransfer{
		transaction: transaction,
		transfer:    transfer,
		direction:   direction,
		requestLen:  length,
		bufferPtr:   message.bufferPointer(),
		noResponse:  noResponse,
	}
}

func (e *darwinEndpoint) startIsoTransfer(transfer darwinCITransfer, message darwinCIMessage, noResponse bool) *pendingTransfer {
	length := int(message.normalLength())
	direction := USBIPDirOut
	var buffer []byte
	if e.key.endpoint&0x80 != 0 {
		direction = USBIPDirIn
	} else {
		buffer = bytesFromUnsafe(message.bufferPointer(), length)
	}
	ciFrame := uint8(message.control >> ciIsochronousTransferControlFramePhase)
	asap := message.control&ciIsochronousTransferControlASAP != 0
	command := EncodeIsoSubmit(e.currentFrame(), SubmitCommand{
		Header: DataHeader{
			Command:   CmdSubmit,
			DevID:     e.devID,
			Direction: direction,
			Endpoint:  uint32(e.key.endpoint & 0x0f),
		},
		TransferBufferLength: int32(length),
		NumberOfPackets:      1,
		Interval:             e.interval,
		Buffer:               buffer,
		IsoPackets: []IsoPacketDescriptor{{
			Offset: 0,
			Length: int32(length),
		}},
	}, ciFrame, asap)
	transaction, err := e.peer.Submit(command)
	if err != nil {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEIO), 0)
		}
		return nil
	}
	return &pendingTransfer{
		transaction: transaction,
		transfer:    transfer,
		direction:   direction,
		requestLen:  length,
		bufferPtr:   message.bufferPointer(),
		noResponse:  noResponse,
	}
}

func usbipEndpointInterval(speed uint32, transferType uint8, bInterval uint8) int32 {
	switch transferType {
	case usbEndpointTransferInterrupt:
		if speed != SpeedHigh && speed != SpeedSuper && speed != SpeedSuperPlus {
			if bInterval == 0 {
				return 1
			}
			return int32(bInterval)
		}
		fallthrough
	case usbEndpointTransferIsochronous:
		if bInterval < 1 {
			bInterval = 1
		} else if bInterval > 16 {
			bInterval = 16
		}
		return int32(1) << (bInterval - 1)
	default:
		return 0
	}
}

func bytesFromUnsafe(ptr unsafe.Pointer, length int) []byte {
	if ptr == nil || length == 0 {
		return nil
	}
	out := make([]byte, length)
	copy(out, unsafe.Slice((*byte)(ptr), length))
	return out
}
