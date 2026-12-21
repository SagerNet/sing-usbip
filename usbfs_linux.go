//go:build linux

package usbip

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unsafe"

	E "github.com/sagernet/sing/common/exceptions"

	"golang.org/x/sys/unix"
)

// usbfs ioctl encoding (include/uapi/asm-generic/ioctl.h). Request numbers are
// derived from the Go struct sizes so the 32/64-bit pointer width is matched
// automatically; the structs below use uintptr for the kernel's void* fields,
// which gives them the same natural alignment as the C ABI on every arch.
const (
	usbfsIocNRShift   = 0
	usbfsIocTypeShift = 8
	usbfsIocSizeShift = 16
	usbfsIocDirShift  = 30

	usbfsIocNone  = 0
	usbfsIocWrite = 1
	usbfsIocRead  = 2
)

func usbfsIOC(dir, nr, size uintptr) uintptr {
	return dir<<usbfsIocDirShift |
		uintptr('U')<<usbfsIocTypeShift |
		nr<<usbfsIocNRShift |
		size<<usbfsIocSizeShift
}

const (
	usbfsURBTypeISO       = 0
	usbfsURBTypeInterrupt = 1
	usbfsURBTypeControl   = 2
	usbfsURBTypeBulk      = 3
)

type usbfsURB struct {
	Type            uint8
	Endpoint        uint8
	Status          int32
	Flags           uint32
	Buffer          uintptr
	BufferLength    int32
	ActualLength    int32
	StartFrame      int32
	NumberOfPackets int32
	ErrorCount      int32
	SigNr           uint32
	UserContext     uintptr
}

type usbfsDisconnectClaim struct {
	Interface uint32
	Flags     uint32
	Driver    [256]byte
}

type usbfsDriver struct {
	Interface uint32
	Driver    [256]byte
}

type usbfsDriverCommand struct {
	Interface int32
	Code      int32
	Data      uintptr
}

var (
	usbfsSetInterface       = usbfsIOC(usbfsIocRead, 4, 8)
	usbfsSetConfiguration   = usbfsIOC(usbfsIocRead, 5, 4)
	usbfsGetDriver          = usbfsIOC(usbfsIocWrite, 8, unsafe.Sizeof(usbfsDriver{}))
	usbfsDriverIOCTL        = usbfsIOC(usbfsIocRead|usbfsIocWrite, 18, unsafe.Sizeof(usbfsDriverCommand{}))
	usbfsClearHalt          = usbfsIOC(usbfsIocRead, 21, 4)
	usbfsConnect            = usbfsIOC(usbfsIocNone, 23, 0)
	usbfsSubmitURB          = usbfsIOC(usbfsIocRead, 10, unsafe.Sizeof(usbfsURB{}))
	usbfsDiscardURB         = usbfsIOC(usbfsIocNone, 11, 0)
	usbfsReapURBNDelay      = usbfsIOC(usbfsIocWrite, 13, unsafe.Sizeof(uintptr(0)))
	usbfsClaimInterface     = usbfsIOC(usbfsIocRead, 15, unsafe.Sizeof(uint32(0)))
	usbfsReleaseInterface   = usbfsIOC(usbfsIocRead, 16, unsafe.Sizeof(uint32(0)))
	usbfsDisconnectAndClaim = usbfsIOC(usbfsIocRead, 27, unsafe.Sizeof(usbfsDisconnectClaim{}))
)

func usbfsIoctl(fd int, request uintptr, arg unsafe.Pointer) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}

// Interface numbers in a configuration need not be consecutive.
func (e *usbfsEngine) claimInterfaces() error {
	entries, err := os.ReadDir(e.path)
	if err != nil {
		return err
	}
	prefix := filepath.Base(e.path) + ":"
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		number, err := readHexU8(filepath.Join(e.path, entry.Name()), "bInterfaceNumber")
		if err != nil {
			return err
		}
		iface := uint32(number)
		var driver usbfsDriver
		if e.capture {
			driver.Interface = iface
			err = usbfsIoctl(e.fd, usbfsGetDriver, unsafe.Pointer(&driver))
			if err != nil && err != unix.ENODATA {
				return E.Cause(err, "get driver of interface ", iface)
			}
		}
		if driver.Driver[0] != 0 {
			if unix.ByteSliceToString(driver.Driver[:]) == "usbfs" {
				return E.New("interface ", iface, " is in use by usbfs")
			}
			// Disconnect only the driver we observed. A different usbfs
			// client may have claimed the interface since GETDRIVER.
			request := usbfsDisconnectClaim{Interface: iface, Flags: 1, Driver: driver.Driver}
			err = usbfsIoctl(e.fd, usbfsDisconnectAndClaim, unsafe.Pointer(&request))
			if err == nil {
				e.detached[iface] = true
			}
		} else {
			err = usbfsIoctl(e.fd, usbfsClaimInterface, unsafe.Pointer(&iface))
		}
		if err != nil {
			return E.Cause(err, "claim interface ", iface)
		}
		e.claimed = append(e.claimed, iface)
	}
	return nil
}

func (e *usbfsEngine) releaseInterfaces() {
	for _, iface := range e.claimed {
		_ = usbfsIoctl(e.fd, usbfsReleaseInterface, unsafe.Pointer(&iface))
	}
	e.claimed = nil
}

func (e *usbfsEngine) restoreDrivers() {
	e.releaseInterfaces()
	if e.config != e.originalConfig {
		_ = usbfsIoctl(e.fd, usbfsSetConfiguration, unsafe.Pointer(&e.originalConfig))
		return
	}
	// Release every interface first. A single driver can bind several.
	for iface := range e.detached {
		cmd := usbfsDriverCommand{Interface: int32(iface), Code: int32(usbfsConnect)}
		_ = usbfsIoctl(e.fd, usbfsDriverIOCTL, unsafe.Pointer(&cmd))
	}
}

type usbfsTransfer struct {
	urb         usbfsURB
	buffer      []byte
	control     bool
	directionIn bool
	discarded   bool
	done        chan URBResponse
	pinner      runtime.Pinner
}

// usbfsEngine drives a locally-opened device via the usbfs async URB interface
// (SUBMITURB/REAPURBNDELAY/DISCARDURB) so AbortEndpoint can cancel in-flight IN
// transfers, which the userspace session relies on for unlink. A single reaper
// goroutine poll()s the device fd only while transfers are outstanding — the
// kernel reports POLLERR while no URB is queued, so polling an idle fd would
// busy-loop. Isochronous transfers are not implemented and fail with EIO.
type usbfsEngine struct {
	fd             int
	path           string
	capture        bool
	config         uint32
	originalConfig uint32
	claimed        []uint32
	detached       map[uint32]bool

	access  sync.Mutex
	closed  bool
	pending map[uintptr]*usbfsTransfer

	wake   chan struct{}
	stop   chan struct{}
	reaped chan struct{}
}

func newUsbfsEngine(fd int, device sysfsDevice, capture bool) (*usbfsEngine, error) {
	engine := &usbfsEngine{
		fd:   fd,
		path: device.Path, capture: capture,
		config: uint32(device.ConfigValue), originalConfig: uint32(device.ConfigValue),
		detached: make(map[uint32]bool),
		pending:  make(map[uintptr]*usbfsTransfer),
		wake:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
		reaped:   make(chan struct{}),
	}
	if err := engine.claimInterfaces(); err != nil {
		engine.restoreDrivers()
		return nil, err
	}
	go engine.reap()
	return engine, nil
}

// Keep the host controller's endpoint state in sync with the device.
func (e *usbfsEngine) standardControl(setup [8]byte) (URBResponse, bool) {
	value := uint32(binary.LittleEndian.Uint16(setup[2:4]))
	index := uint32(binary.LittleEndian.Uint16(setup[4:6]))
	e.access.Lock()
	defer e.access.Unlock()
	if e.closed {
		return URBResponse{Status: usbipStatusECONNRESET}, true
	}
	var err error
	switch {
	case setup[0] == 0 && setup[1] == 9:
		// usbfs refuses SETCONFIGURATION while any interface is claimed.
		e.releaseInterfaces()
		err = usbfsIoctl(e.fd, usbfsSetConfiguration, unsafe.Pointer(&value))
		if err == nil && value != e.config {
			e.config = value
			clear(e.detached)
		}
		if claimErr := e.claimInterfaces(); claimErr != nil {
			e.restoreDrivers()
			return URBResponse{Error: claimErr}, true
		}
	case setup[0] == 1 && setup[1] == 11:
		arg := [2]uint32{index, value}
		err = usbfsIoctl(e.fd, usbfsSetInterface, unsafe.Pointer(&arg))
	case setup[0] == 2 && setup[1] == 1 && value == 0 && index&0x7f != 0:
		err = usbfsIoctl(e.fd, usbfsClearHalt, unsafe.Pointer(&index))
	default:
		return URBResponse{}, false
	}
	if err != nil {
		return URBResponse{Status: -int32(err.(unix.Errno))}, true
	}
	return URBResponse{}, true
}

func (e *usbfsEngine) Submit(request URBRequest) URBResponse {
	command := request.Command
	if command.NumberOfPackets > 0 {
		return URBResponse{Status: usbipStatusEIO, Error: E.New("isochronous transfers are not supported on linux usbfs")}
	}
	transfer := &usbfsTransfer{done: make(chan URBResponse, 1)}
	if command.Header.Endpoint == 0 {
		if response, handled := e.standardControl(command.Setup); handled {
			return response
		}
		transfer.control = true
		transfer.directionIn = command.Setup[0]&0x80 != 0
		transfer.buffer = make([]byte, 8+len(request.Buffer))
		copy(transfer.buffer[:8], command.Setup[:])
		copy(transfer.buffer[8:], request.Buffer)
		transfer.urb.Type = usbfsURBTypeControl
		transfer.urb.Endpoint = 0
	} else {
		transfer.directionIn = request.Endpoint&0x80 != 0
		transfer.urb.Endpoint = request.Endpoint
		transfer.urb.Type = usbfsURBTypeBulk
		if command.Interval > 0 {
			transfer.urb.Type = usbfsURBTypeInterrupt
		}
		transfer.buffer = request.Buffer
		if transfer.directionIn {
			transfer.urb.Flags = uint32(command.TransferFlags & usbipTransferFlagShortNotOK)
		} else if transfer.urb.Type == usbfsURBTypeBulk {
			transfer.urb.Flags = uint32(command.TransferFlags & usbipTransferFlagZeroPacket)
		}
	}

	transfer.pinner.Pin(&transfer.urb)
	if len(transfer.buffer) > 0 {
		transfer.pinner.Pin(&transfer.buffer[0])
		transfer.urb.Buffer = uintptr(unsafe.Pointer(&transfer.buffer[0]))
	}
	transfer.urb.BufferLength = int32(len(transfer.buffer))
	key := uintptr(unsafe.Pointer(&transfer.urb))

	e.access.Lock()
	if e.closed {
		e.access.Unlock()
		transfer.pinner.Unpin()
		return URBResponse{Status: usbipStatusECONNRESET, Error: E.New("device closed")}
	}
	err := usbfsIoctl(e.fd, usbfsSubmitURB, unsafe.Pointer(&transfer.urb))
	if err != nil {
		e.access.Unlock()
		transfer.pinner.Unpin()
		return URBResponse{Status: -int32(err.(unix.Errno))}
	}
	e.pending[key] = transfer
	e.access.Unlock()
	select {
	case e.wake <- struct{}{}:
	default:
	}
	response := <-transfer.done
	transfer.pinner.Unpin()
	return response
}

func (e *usbfsEngine) AbortEndpoint(endpoint uint8) error {
	e.access.Lock()
	defer e.access.Unlock()
	for _, transfer := range e.pending {
		if transfer.urb.Endpoint != endpoint {
			continue
		}
		if usbfsIoctl(e.fd, usbfsDiscardURB, unsafe.Pointer(&transfer.urb)) == nil {
			transfer.discarded = true
		}
	}
	return nil
}

func (e *usbfsEngine) Close() error {
	e.access.Lock()
	if !e.closed {
		e.closed = true
		close(e.stop)
	}
	e.access.Unlock()
	<-e.reaped
	return nil
}

func (e *usbfsEngine) reap() {
	defer close(e.reaped)
	defer func() {
		e.access.Lock()
		defer e.access.Unlock()
		e.closed = true
		for _, transfer := range e.pending {
			_ = usbfsIoctl(e.fd, usbfsDiscardURB, unsafe.Pointer(&transfer.urb))
		}
		e.restoreDrivers()
		_ = unix.Close(e.fd)
		// The kernel no longer owns any pinned transfer buffers.
		for key, transfer := range e.pending {
			delete(e.pending, key)
			transfer.done <- URBResponse{Status: usbipStatusECONNRESET, Error: E.New("device disconnected")}
		}
	}()
	pollFds := []unix.PollFd{{Fd: int32(e.fd), Events: unix.POLLOUT}}
	for {
		e.access.Lock()
		closed := e.closed
		idle := len(e.pending) == 0
		e.access.Unlock()
		if closed {
			return
		}
		if idle {
			select {
			case <-e.wake:
			case <-e.stop:
				return
			}
			continue
		}
		pollFds[0].Revents = 0
		count, err := unix.Poll(pollFds, 250)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			return
		}
		if count == 0 {
			continue
		}
		e.drainCompleted()
		if pollFds[0].Revents&(unix.POLLHUP|unix.POLLNVAL|unix.POLLERR) != 0 {
			return
		}
	}
}

func (e *usbfsEngine) drainCompleted() {
	for {
		var key uintptr
		err := usbfsIoctl(e.fd, usbfsReapURBNDelay, unsafe.Pointer(&key))
		if err != nil {
			return
		}
		e.access.Lock()
		transfer := e.pending[key]
		if transfer != nil {
			delete(e.pending, key)
		}
		e.access.Unlock()
		if transfer != nil {
			transfer.done <- e.buildResponse(transfer)
		}
	}
}

func (e *usbfsEngine) buildResponse(transfer *usbfsTransfer) URBResponse {
	response := URBResponse{
		Status:       transfer.urb.Status,
		ActualLength: transfer.urb.ActualLength,
	}
	// usbfs completes an active URB killed by DISCARDURB with -ENOENT.
	if transfer.discarded && response.Status == usbipStatusENOENT {
		response.Status = usbipStatusECONNRESET
	}
	if !transfer.directionIn || transfer.urb.ActualLength <= 0 {
		return response
	}
	actual := int(transfer.urb.ActualLength)
	offset := 0
	if transfer.control {
		offset = 8
	}
	if offset+actual <= len(transfer.buffer) {
		response.Buffer = slices.Clone(transfer.buffer[offset : offset+actual])
	}
	return response
}
