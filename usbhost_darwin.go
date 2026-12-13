//go:build darwin && cgo && (!ios || with_ios_usbhost)

package usbip

/*
#cgo CFLAGS: -x objective-c -fobjc-arc -fblocks
#cgo LDFLAGS: -framework Foundation -framework IOKit
#cgo !ios LDFLAGS: -framework IOUSBHost

#include <stdlib.h>
#include "usbhost_darwin.h"
*/
import "C"

import (
	"context"
	"os"
	"runtime/cgo"
	"sync"
	"unsafe"

	E "github.com/sagernet/sing/common/exceptions"

	"golang.org/x/sys/unix"
)

// destroyC MUST synchronously drain the C-side queue before returning; only
// then is it safe to delete the handle.
type cgoCallbackHandle struct {
	handle cgo.Handle
}

func newCgoCallbackHandle(value any) cgoCallbackHandle {
	return cgoCallbackHandle{handle: cgo.NewHandle(value)}
}

func (c cgoCallbackHandle) token() C.uintptr_t {
	return C.uintptr_t(c.handle)
}

func (c cgoCallbackHandle) deleteRaw() {
	c.handle.Delete()
}

func (c cgoCallbackHandle) closeAfter(destroyC func()) {
	destroyC()
	c.handle.Delete()
}

type darwinUSBHostDeviceInfo struct {
	registryID uint64
	entry      DeviceEntry
	key        DeviceKey
}

type darwinUSBHostDevice struct {
	handle    *C.box_usbhost_device_t
	info      darwinUSBHostDeviceInfo
	closeOnce sync.Once
}

func darwinCopyUSBHostDevices() ([]darwinUSBHostDeviceInfo, error) {
	var list C.box_usbhost_device_list_t
	var errorPtr *C.char
	if !bool(C.box_usbhost_copy_devices(&list, &errorPtr)) {
		return nil, darwinCError(errorPtr)
	}
	defer C.box_usbhost_device_list_free(&list)
	if list.count == 0 {
		return nil, nil
	}
	raw := unsafe.Slice(list.items, int(list.count))
	devices := make([]darwinUSBHostDeviceInfo, 0, len(raw))
	for i := range raw {
		devices = append(devices, darwinDeviceInfoFromC(&raw[i]))
	}
	return devices, nil
}

func darwinOpenUSBHostDevice(registryID uint64, capture bool) (*darwinUSBHostDevice, error) {
	var info C.box_usbhost_device_info_t
	var status C.int32_t
	var errorPtr *C.char
	handle := C.box_usbhost_device_open(C.uint64_t(registryID), C.bool(capture), &info, &status, &errorPtr)
	if handle == nil {
		err := darwinCError(errorPtr)
		switch int32(status) {
		case int32(C.kIOReturnNotPermitted), int32(C.kIOReturnNotPrivileged):
			err = E.Cause1(err, os.ErrPermission)
		}
		return nil, err
	}
	return &darwinUSBHostDevice{
		handle: handle,
		info:   darwinDeviceInfoFromC(&info),
	}, nil
}

type darwinUSBHostDeviceWatcher struct {
	handle   *C.box_usbhost_device_watcher_t
	callback cgoCallbackHandle
}

func darwinWatchUSBHostDevices(callback func()) (*darwinUSBHostDeviceWatcher, error) {
	ref := newCgoCallbackHandle(callback)
	var errorPtr *C.char
	handle := C.box_usbhost_device_watcher_create(ref.token(), &errorPtr)
	if handle == nil {
		ref.deleteRaw()
		return nil, darwinCError(errorPtr)
	}
	return &darwinUSBHostDeviceWatcher{handle: handle, callback: ref}, nil
}

func (w *darwinUSBHostDeviceWatcher) Close() {
	if w.handle == nil {
		return
	}
	w.callback.closeAfter(func() {
		C.box_usbhost_device_watcher_destroy(w.handle)
		w.handle = nil
	})
}

//export box_usbip_darwin_usb_event
func box_usbip_darwin_usb_event(ref C.uintptr_t) {
	handle := cgo.Handle(ref)
	callback, ok := handle.Value().(func())
	if !ok {
		return
	}
	callback()
}

func (d *darwinUSBHostDevice) Close() {
	d.closeOnce.Do(func() {
		if d.handle == nil {
			return
		}
		C.box_usbhost_device_close(d.handle)
		d.handle = nil
	})
}

func (d *darwinUSBHostDevice) control(setup [8]byte, buffer []byte) (int32, int32, []byte, error) {
	var actual C.size_t
	var status C.int32_t
	var errorPtr *C.char
	var dataPtr *C.uint8_t
	if len(buffer) > 0 {
		dataPtr = (*C.uint8_t)(unsafe.Pointer(&buffer[0]))
	}
	setupPtr := (*C.uint8_t)(unsafe.Pointer(&setup[0]))
	if !bool(C.box_usbhost_device_control(d.handle, setupPtr, dataPtr, C.size_t(len(buffer)), &actual, &status, &errorPtr)) {
		return -int32(unix.EIO), 0, nil, darwinCError(errorPtr)
	}
	return darwinIOReturnToUSBIPStatus(int32(status)), int32(actual), buffer, nil
}

func (d *darwinUSBHostDevice) io(endpoint uint8, buffer []byte) (int32, int32, []byte, error) {
	var actual C.size_t
	var status C.int32_t
	var errorPtr *C.char
	var dataPtr *C.uint8_t
	if len(buffer) > 0 {
		dataPtr = (*C.uint8_t)(unsafe.Pointer(&buffer[0]))
	}
	if !bool(C.box_usbhost_device_io(d.handle, C.uint8_t(endpoint), dataPtr, C.size_t(len(buffer)), &actual, &status, &errorPtr)) {
		return -int32(unix.EIO), 0, nil, darwinCError(errorPtr)
	}
	return darwinIOReturnToUSBIPStatus(int32(status)), int32(actual), buffer, nil
}

func (d *darwinUSBHostDevice) iso(endpoint uint8, buffer []byte, startFrame int32, asap bool, packets []IsoPacketDescriptor) (int32, int32, []byte, []IsoPacketDescriptor, error) {
	var actual C.size_t
	var status C.int32_t
	var errorPtr *C.char
	var dataPtr *C.uint8_t
	if len(buffer) > 0 {
		dataPtr = (*C.uint8_t)(unsafe.Pointer(&buffer[0]))
	}
	cPackets := make([]C.box_usbhost_iso_packet_t, len(packets))
	for i := range packets {
		cPackets[i].offset = C.int32_t(packets[i].Offset)
		cPackets[i].length = C.int32_t(packets[i].Length)
		cPackets[i].actual_length = C.int32_t(packets[i].ActualLength)
		cPackets[i].status = C.int32_t(packets[i].Status)
	}
	var packetsPtr *C.box_usbhost_iso_packet_t
	if len(cPackets) > 0 {
		packetsPtr = (*C.box_usbhost_iso_packet_t)(unsafe.Pointer(&cPackets[0]))
	}
	if !bool(C.box_usbhost_device_iso(d.handle, C.uint8_t(endpoint), dataPtr, C.size_t(len(buffer)), C.int32_t(startFrame), C.bool(asap), packetsPtr, C.size_t(len(cPackets)), &actual, &status, &errorPtr)) {
		return -int32(unix.EIO), 0, nil, nil, darwinCError(errorPtr)
	}
	for i := range packets {
		packets[i].ActualLength = int32(cPackets[i].actual_length)
		packets[i].Status = darwinIOReturnToUSBIPStatus(int32(cPackets[i].status))
	}
	return darwinIOReturnToUSBIPStatus(int32(status)), int32(actual), buffer, packets, nil
}

func (d *darwinUSBHostDevice) abortEndpoint(endpoint uint8) error {
	var errorPtr *C.char
	if !bool(C.box_usbhost_device_abort_endpoint(d.handle, C.uint8_t(endpoint), &errorPtr)) {
		return darwinCError(errorPtr)
	}
	return nil
}

func darwinDeviceInfoFromC(info *C.box_usbhost_device_info_t) darwinUSBHostDeviceInfo {
	busid := cCharArrayString(unsafe.Pointer(&info.busid[0]))
	serial := cCharArrayString(unsafe.Pointer(&info.serial[0]))
	product := cCharArrayString(unsafe.Pointer(&info.product[0]))
	path := cCharArrayString(unsafe.Pointer(&info.path[0]))
	entry := DeviceEntry{
		Info: DeviceInfoTruncated{
			BusNum:              uint32(info.busnum),
			DevNum:              uint32(info.devnum),
			Speed:               uint32(info.speed),
			IDVendor:            uint16(info.vendor_id),
			IDProduct:           uint16(info.product_id),
			BCDDevice:           uint16(info.bcd_device),
			BDeviceClass:        uint8(info.class_id),
			BDeviceSubClass:     uint8(info.subclass_id),
			BDeviceProtocol:     uint8(info.protocol_id),
			BConfigurationValue: uint8(info.configuration_value),
			BNumConfigurations:  uint8(info.num_configurations),
			BNumInterfaces:      uint8(info.interface_count),
		},
		Serial:  serial,
		Product: product,
	}
	copy(entry.Info.BusID[:], busid)
	encodePathField(&entry.Info.Path, path)
	interfaceCount := min(int(info.interface_count), C.BOX_USBHOST_MAX_INTERFACES)
	if interfaceCount > 0 {
		rawInterfaces := unsafe.Slice(&info.interfaces[0], interfaceCount)
		entry.Interfaces = make([]DeviceInterface, interfaceCount)
		for i := range rawInterfaces {
			entry.Interfaces[i] = DeviceInterface{
				BInterfaceClass:    uint8(rawInterfaces[i].class_id),
				BInterfaceSubClass: uint8(rawInterfaces[i].subclass_id),
				BInterfaceProtocol: uint8(rawInterfaces[i].protocol_id),
			}
		}
	}
	return darwinUSBHostDeviceInfo{
		registryID: uint64(info.registry_id),
		entry:      entry,
		key: DeviceKey{
			BusID:     busid,
			VendorID:  uint16(info.vendor_id),
			ProductID: uint16(info.product_id),
			Serial:    serial,
		},
	}
}

func cCharArrayString(ptr unsafe.Pointer) string {
	if ptr == nil {
		return ""
	}
	return C.GoString((*C.char)(ptr))
}

func darwinCError(errorPtr *C.char) error {
	if errorPtr == nil {
		return E.New("IOUSBHost: unknown error")
	}
	defer C.box_usbhost_free_error(errorPtr)
	return E.New(C.GoString(errorPtr))
}

func darwinIOReturnToUSBIPStatus(status int32) int32 {
	if status == 0 {
		return 0
	}
	switch status {
	case int32(C.kIOUSBPipeStalled), int32(C.kUSBHostReturnPipeStalled):
		return -int32(unix.EPIPE)
	case int32(C.kIOReturnAborted), int32(C.kIOReturnNotResponding):
		return -int32(unix.ECONNRESET)
	case int32(C.kIOReturnNoDevice), int32(C.kIOReturnOffline):
		return -int32(unix.ENODEV)
	case int32(C.kIOReturnNotPermitted):
		return -int32(unix.EPERM)
	case int32(C.kIOReturnTimeout):
		return -int32(unix.ETIMEDOUT)
	case int32(C.kIOReturnNoResources), int32(C.kIOReturnNoMemory):
		return -int32(unix.ENOMEM)
	case int32(C.kIOReturnBadArgument):
		return -int32(unix.EINVAL)
	default:
		return -int32(unix.EIO)
	}
}

func darwinUSBHostEvents(ctx context.Context) (<-chan struct{}, error) {
	events := make(chan struct{}, 1)
	watcher, err := darwinWatchUSBHostDevices(func() {
		select {
		case events <- struct{}{}:
		default:
		}
	})
	if err != nil {
		return nil, err
	}
	go func() {
		<-ctx.Done()
		watcher.Close()
		close(events)
	}()
	return events, nil
}
