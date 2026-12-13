package usbip

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
)

type ClientService struct {
	ctx    context.Context
	cancel context.CancelFunc
	logger logger.ContextLogger
	remote *RemoteClient
	host   ImportHost

	assignment      *clientAssignment
	workerAccess    sync.Mutex
	assignedWorkers []*clientAssignedWorker
	allWorkers      map[string]*clientRemoteWorker

	workerGroup sync.WaitGroup
}

type clientRemoteWorker struct {
	cancel context.CancelFunc
}

func NewClientService(ctx context.Context, options ClientOptions) (*ClientService, error) {
	for i, deviceMatch := range options.Devices {
		if deviceMatch.IsZero() {
			return nil, E.New("devices[", i, "]: at least one of busid/vendor_id/product_id/serial is required")
		}
	}
	serviceLogger := options.Logger
	if serviceLogger == nil {
		serviceLogger = logger.NOP()
	}
	ctx, cancel := context.WithCancel(ctx)
	remote, err := NewRemoteClient(ctx, RemoteClientOptions{
		Logger:        serviceLogger,
		Dialer:        options.Dialer,
		ServerAddress: options.ServerAddress,
	})
	if err != nil {
		cancel()
		return nil, err
	}
	host, err := newPlatformImportHost(serviceLogger)
	if err != nil {
		cancel()
		return nil, err
	}
	return &ClientService{
		ctx:        ctx,
		cancel:     cancel,
		logger:     serviceLogger,
		remote:     remote,
		host:       host,
		assignment: newClientAssignment(options.Devices),
		allWorkers: make(map[string]*clientRemoteWorker),
	}, nil
}

func (c *ClientService) Start() error {
	err := c.host.Start()
	if err != nil {
		return err
	}
	c.initializeWorkers()
	err = c.remote.Start()
	if err != nil {
		return err
	}
	c.workerGroup.Add(1)
	go func() {
		defer c.workerGroup.Done()
		defer c.stopAllWorkers()
		c.remote.SubscribeDevices(c.ctx, func(devices []ControlDeviceInfo, _ error) {
			c.applyRemoteDeviceState(devices)
		})
	}()
	return nil
}

func (c *ClientService) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	c.workerGroup.Wait()
	_ = c.remote.Close()
	_ = c.host.Close()
	return nil
}

func (c *ClientService) runBusIDLoop(ctx context.Context, busid, description string, expected DeviceMatch) {
	for {
		if ctx.Err() != nil {
			return
		}
		c.assignment.SetActive(busid, true)
		session, err := c.attemptAttach(ctx, busid, expected)
		if err != nil {
			c.assignment.SetActive(busid, false)
			if ctx.Err() != nil {
				return
			}
			c.logger.Error("attach ", description, " (", busid, "): ", err)
			if !errors.Is(err, errDialFailed) && !c.shouldRetryBusID(ctx, busid) {
				c.logger.Info("remote export ", busid, " disappeared; stopping import worker")
				return
			}
			if !sleepCtx(ctx, clientReconnectDelay) {
				return
			}
			continue
		}
		c.logger.Info("attached ", busid, " through ", session.Description())
		select {
		case <-session.Done():
			c.logger.Debug("import session for ", busid, " ended (", session.Description(), ")")
		case <-ctx.Done():
			_ = session.Close()
			<-session.Done()
		}
		_ = session.Close()
		c.assignment.SetActive(busid, false)
		if ctx.Err() != nil {
			return
		}
		if !c.shouldRetryBusID(ctx, busid) {
			c.logger.Info("remote export ", busid, " disappeared; stopping import worker")
			return
		}
		if !sleepCtx(ctx, clientReconnectDelay) {
			return
		}
	}
}

func (c *ClientService) shouldRetryBusID(ctx context.Context, busid string) bool {
	if c.assignment.Matched() {
		return true
	}
	err := c.syncRemoteStateContext(ctx)
	if err != nil {
		c.logger.Warn("refresh remote exports after releasing ", busid, ": ", err)
		return true
	}
	return c.assignment.IsRetryDesired(busid)
}

func (c *ClientService) attemptAttach(ctx context.Context, busid string, expected DeviceMatch) (AttachedSession, error) {
	conn, info, err := c.remote.Import(ctx, busid)
	if err != nil {
		return nil, err
	}
	err = c.verifyImportedDevice(busid, info, expected)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	session, err := c.host.Attach(ctx, info, conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return session, nil
}

func (c *ClientService) verifyImportedDevice(busid string, info DeviceInfoTruncated, expected DeviceMatch) error {
	key := DeviceKey{
		BusID:     busid,
		VendorID:  info.IDVendor,
		ProductID: info.IDProduct,
	}
	device := common.Find(c.remote.Devices(), func(device ControlDeviceInfo) bool {
		return device.BusID == busid
	})
	if device.BusID == busid && device.VendorID == key.VendorID && device.ProductID == key.ProductID {
		key.Serial = device.Serial
	}
	adjusted := expected
	if adjusted.Serial != "" && key.Serial == "" {
		adjusted.Serial = ""
	}
	if !matches(adjusted, key) {
		return E.New("imported device vid=", fmt.Sprintf("0x%04x", key.VendorID),
			" pid=", fmt.Sprintf("0x%04x", key.ProductID),
			" serial=", key.Serial, " does not match ", describeMatch(expected))
	}
	return nil
}
