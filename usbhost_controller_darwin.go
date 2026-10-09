//go:build darwin && !ios && cgo

package usbip

/*
#cgo CFLAGS: -x objective-c -fobjc-arc -fblocks
#cgo LDFLAGS: -framework Foundation -framework IOKit -framework IOUSBHost

#include <stdlib.h>
#include "usbhost_controller_darwin.h"
*/
import "C"

import (
	"runtime/cgo"
	"unsafe"
)

const (
	ciStatusSuccess         = int(C.IOUSBHostCIMessageStatusSuccess)
	ciStatusOffline         = int(C.IOUSBHostCIMessageStatusOffline)
	ciStatusNotPermitted    = int(C.IOUSBHostCIMessageStatusNotPermitted)
	ciStatusNoResources     = int(C.IOUSBHostCIMessageStatusNoResources)
	ciStatusEndpointStopped = int(C.IOUSBHostCIMessageStatusEndpointStopped)
	ciStatusError           = int(C.IOUSBHostCIMessageStatusError)

	ciMsgControllerPowerOn     = 0x10
	ciMsgControllerPowerOff    = 0x11
	ciMsgControllerStart       = 0x12
	ciMsgControllerPause       = 0x13
	ciMsgControllerFrameNumber = 0x14
	ciMsgPortPowerOn           = 0x18
	ciMsgPortPowerOff          = 0x19
	ciMsgPortResume            = 0x1a
	ciMsgPortSuspend           = 0x1b
	ciMsgPortReset             = 0x1c
	ciMsgPortDisable           = 0x1d
	ciMsgPortStatus            = 0x1e
	ciMsgDeviceCreate          = 0x20
	ciMsgDeviceDestroy         = 0x21
	ciMsgDeviceStart           = 0x22
	ciMsgDevicePause           = 0x23
	ciMsgDeviceUpdate          = 0x24
	ciMsgEndpointCreate        = 0x28
	ciMsgEndpointDestroy       = 0x29
	ciMsgEndpointPause         = 0x2b
	ciMsgEndpointUpdate        = 0x2c
	ciMsgEndpointReset         = 0x2d
	ciMsgEndpointSetNext       = 0x2e
	ciMsgSetupTransfer         = 0x38
	ciMsgNormalTransfer        = 0x39
	ciMsgStatusTransfer        = 0x3a
	ciMsgIsochronousTransfer   = 0x3b

	ciIsochronousTransferControlFramePhase = 16
	ciIsochronousTransferControlASAP       = 1 << 24
)

type darwinCIMessage struct {
	control uint32
	data0   uint32
	data1   uint64
	buffer  unsafe.Pointer
}

type darwinCITransfer struct {
	ptr     unsafe.Pointer
	message darwinCIMessage
}

type darwinUSBHostController struct {
	handle   *C.box_usbhost_controller_t
	callback cgoCallbackHandle
}

type darwinUSBHostDeviceSM struct {
	handle *C.box_usbhost_device_sm_t
}

type darwinUSBHostEndpointSM struct {
	handle *C.box_usbhost_endpoint_sm_t
}

func darwinCreateUSBHostController(controller *darwinVirtualController, portCount uint8, speed uint32) (*darwinUSBHostController, error) {
	ref := newCgoCallbackHandle(controller)
	var errorPtr *C.char
	handle := C.box_usbhost_controller_create(ref.token(), C.uint8_t(portCount), C.uint32_t(speed), &errorPtr)
	if handle == nil {
		ref.deleteRaw()
		return nil, darwinCError(errorPtr)
	}
	return &darwinUSBHostController{handle: handle, callback: ref}, nil
}

func (c *darwinUSBHostController) Close() {
	if c.handle == nil {
		return
	}
	c.callback.closeAfter(func() {
		C.box_usbhost_controller_destroy(c.handle)
		c.handle = nil
	})
}

func (c *darwinUSBHostController) respond(message darwinCIMessage, status int) error {
	cMessage := message.c()
	var errorPtr *C.char
	if !bool(C.box_usbhost_controller_respond(c.handle, &cMessage, C.int(status), &errorPtr)) {
		return darwinCError(errorPtr)
	}
	return nil
}

func (c *darwinUSBHostController) respondFrame(message darwinCIMessage, status int, frame uint64, timestamp uint64) error {
	cMessage := message.c()
	var errorPtr *C.char
	if !bool(C.box_usbhost_controller_respond_frame(c.handle, &cMessage, C.int(status), C.uint64_t(frame), C.uint64_t(timestamp), &errorPtr)) {
		return darwinCError(errorPtr)
	}
	return nil
}

func (c *darwinUSBHostController) respondPort(message darwinCIMessage, status int, powered bool, connected bool, speed uint32) error {
	cMessage := message.c()
	var errorPtr *C.char
	if !bool(C.box_usbhost_port_respond(c.handle, &cMessage, C.int(status), C.bool(powered), C.bool(connected), C.uint32_t(speed), &errorPtr)) {
		return darwinCError(errorPtr)
	}
	return nil
}

func (c *darwinUSBHostController) createDeviceSM(message darwinCIMessage) (*darwinUSBHostDeviceSM, error) {
	cMessage := message.c()
	var errorPtr *C.char
	handle := C.box_usbhost_device_sm_create(c.handle, &cMessage, &errorPtr)
	if handle == nil {
		return nil, darwinCError(errorPtr)
	}
	return &darwinUSBHostDeviceSM{handle: handle}, nil
}

func (s *darwinUSBHostDeviceSM) Close() {
	if s.handle == nil {
		return
	}
	C.box_usbhost_device_sm_destroy(s.handle)
	s.handle = nil
}

func (s *darwinUSBHostDeviceSM) respond(message darwinCIMessage, status int) error {
	cMessage := message.c()
	var errorPtr *C.char
	if !bool(C.box_usbhost_device_sm_respond(s.handle, &cMessage, C.int(status), &errorPtr)) {
		return darwinCError(errorPtr)
	}
	return nil
}

func (s *darwinUSBHostDeviceSM) respondCreate(message darwinCIMessage, status int, deviceAddress uint8) error {
	cMessage := message.c()
	var errorPtr *C.char
	if !bool(C.box_usbhost_device_sm_respond_create(s.handle, &cMessage, C.int(status), C.uint8_t(deviceAddress), &errorPtr)) {
		return darwinCError(errorPtr)
	}
	return nil
}

func (c *darwinUSBHostController) createEndpointSM(message darwinCIMessage) (*darwinUSBHostEndpointSM, error) {
	cMessage := message.c()
	var errorPtr *C.char
	handle := C.box_usbhost_endpoint_sm_create(c.handle, &cMessage, &errorPtr)
	if handle == nil {
		return nil, darwinCError(errorPtr)
	}
	return &darwinUSBHostEndpointSM{handle: handle}, nil
}

func (s *darwinUSBHostEndpointSM) Close() {
	if s.handle == nil {
		return
	}
	C.box_usbhost_endpoint_sm_destroy(s.handle)
	s.handle = nil
}

func (s *darwinUSBHostEndpointSM) inspect(message darwinCIMessage) error {
	cMessage := message.c()
	var errorPtr *C.char
	if !bool(C.box_usbhost_endpoint_sm_inspect(s.handle, &cMessage, &errorPtr)) {
		return darwinCError(errorPtr)
	}
	return nil
}

func (s *darwinUSBHostEndpointSM) halted() bool {
	return bool(C.box_usbhost_endpoint_sm_halted(s.handle))
}

func (s *darwinUSBHostEndpointSM) respond(message darwinCIMessage, status int) error {
	cMessage := message.c()
	var errorPtr *C.char
	if !bool(C.box_usbhost_endpoint_sm_respond(s.handle, &cMessage, C.int(status), &errorPtr)) {
		return darwinCError(errorPtr)
	}
	return nil
}

func (s *darwinUSBHostEndpointSM) processDoorbell(doorbell uint32) error {
	var errorPtr *C.char
	if !bool(C.box_usbhost_endpoint_sm_process_doorbell(s.handle, C.uint32_t(doorbell), &errorPtr)) {
		return darwinCError(errorPtr)
	}
	return nil
}

func (s *darwinUSBHostEndpointSM) currentTransfer() darwinCITransfer {
	ptr := C.box_usbhost_endpoint_sm_current_transfer(s.handle)
	if ptr == nil {
		return darwinCITransfer{}
	}
	return darwinCITransfer{
		ptr: unsafe.Pointer(ptr),
		message: darwinCIMessage{
			control: uint32(ptr.control),
			data0:   uint32(ptr.data0),
			data1:   uint64(ptr.data1),
			buffer:  C.box_usbhost_ci_normal_buffer(ptr),
		},
	}
}

func (s *darwinUSBHostEndpointSM) complete(transfer darwinCITransfer, status int, length int) error {
	var errorPtr *C.char
	if !bool(C.box_usbhost_endpoint_sm_complete(s.handle, (*C.IOUSBHostCIMessage)(transfer.ptr), C.int(status), C.size_t(length), &errorPtr)) {
		return darwinCError(errorPtr)
	}
	return nil
}

func (m darwinCIMessage) c() C.IOUSBHostCIMessage {
	return C.IOUSBHostCIMessage{
		control: C.uint32_t(m.control),
		data0:   C.uint32_t(m.data0),
		data1:   C.uint64_t(m.data1),
	}
}

func (m darwinCIMessage) messageType() uint8 {
	return uint8(m.control & 0x3f)
}

func (m darwinCIMessage) valid() bool {
	return m.control&(1<<15) != 0
}

func (m darwinCIMessage) deviceAddress() uint8 {
	return uint8(m.data0 & 0xff)
}

func (m darwinCIMessage) endpointAddress() uint8 {
	return uint8((m.data0 >> 8) & 0xff)
}

func (m darwinCIMessage) setup() [8]byte {
	var setup [8]byte
	value := m.data1
	for i := range setup {
		setup[i] = byte(value >> (8 * i))
	}
	return setup
}

func (m darwinCIMessage) normalLength() uint32 {
	return m.data0 & ((1 << 28) - 1)
}

func (m darwinCIMessage) bufferPointer() unsafe.Pointer {
	return m.buffer
}

func (m darwinCIMessage) endpointDescriptor() (uint8, uint8, bool) {
	cMessage := m.c()
	var transferType C.uint8_t
	var interval C.uint8_t
	if !bool(C.box_usbhost_ci_endpoint_descriptor(&cMessage, &transferType, &interval)) {
		return 0, 0, false
	}
	return uint8(transferType), uint8(interval), true
}

func darwinCIFrameTimestamp() uint64 {
	return uint64(C.box_usbhost_now())
}

//export box_usbip_darwin_controller_command
func box_usbip_darwin_controller_command(ref C.uintptr_t, message C.IOUSBHostCIMessage) {
	handle := cgo.Handle(ref)
	controller, ok := handle.Value().(*darwinVirtualController)
	if !ok {
		return
	}
	controller.enqueueEvent(darwinControllerEvent{command: &darwinCIMessage{
		control: uint32(message.control),
		data0:   uint32(message.data0),
		data1:   uint64(message.data1),
	}})
}

//export box_usbip_darwin_controller_doorbell
func box_usbip_darwin_controller_doorbell(ref C.uintptr_t, doorbell C.uint32_t) {
	handle := cgo.Handle(ref)
	controller, ok := handle.Value().(*darwinVirtualController)
	if !ok {
		return
	}
	controller.enqueueEvent(darwinControllerEvent{doorbell: uint32(doorbell)})
}

//export box_usbip_darwin_controller_exception
func box_usbip_darwin_controller_exception(ref C.uintptr_t, code C.uintptr_t) {
	controller := cgo.Handle(ref).Value().(*darwinVirtualController)
	controller.logger.Warn("IOUSBHostControllerInterface exception ", uintptr(code))
	controller.requestClose()
}

func darwinUSBIPStatusToCIStatus(status int32) int {
	if status == 0 {
		return ciStatusSuccess
	}
	switch status {
	case usbipStatusEPIPE:
		return int(C.IOUSBHostCIMessageStatusStallError)
	case usbipStatusENODEV, usbipStatusECONNRESET:
		return ciStatusOffline
	case usbipStatusETIMEDOUT:
		return int(C.IOUSBHostCIMessageStatusTimeout)
	case usbipStatusENOMEM:
		return ciStatusNoResources
	case usbipStatusEINVAL:
		return int(C.IOUSBHostCIMessageStatusBadArgument)
	case usbipStatusEPERM:
		return ciStatusNotPermitted
	case usbipStatusEOVERFLOW:
		return int(C.IOUSBHostCIMessageStatusOverrunError)
	default:
		return ciStatusError
	}
}
