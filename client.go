package usbip

import (
	"context"
	"slices"
	"sync"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
)

type ClientService struct {
	ctx    context.Context
	cancel context.CancelFunc
	logger logger.ContextLogger
	remote *RemoteClient
	host   ImportHost

	matches      []DeviceMatch
	workerAccess sync.Mutex
	workers      map[string]struct{}
	workerGroup  sync.WaitGroup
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
		ctx:     ctx,
		cancel:  cancel,
		logger:  serviceLogger,
		remote:  remote,
		host:    host,
		matches: options.Devices,
		workers: make(map[string]struct{}),
	}, nil
}

func (c *ClientService) Start() error {
	err := c.host.Start()
	if err != nil {
		return err
	}
	err = c.remote.Start()
	if err != nil {
		_ = c.host.Close()
		return err
	}
	c.workerGroup.Go(func() {
		c.remote.SubscribeDevices(c.ctx, c.updateDevices)
	})
	return nil
}

func (c *ClientService) Close() error {
	c.cancel()
	_ = c.remote.Close()
	c.workerGroup.Wait()
	return c.host.Close()
}

func (c *ClientService) wants(device ControlDeviceInfo) bool {
	if device.BusID == "" || device.State != DeviceStateIdle {
		return false
	}
	return len(c.matches) == 0 || slices.ContainsFunc(c.matches, func(pattern DeviceMatch) bool {
		return matches(pattern, device.deviceKey())
	})
}

// A standard DEVLIST omits devices in use, including our own imports.
// Let the data session signal detach instead of cancelling on omission.
func (c *ClientService) updateDevices(snapshot RemoteSnapshot) {
	if !snapshot.Connected {
		return
	}
	c.workerAccess.Lock()
	defer c.workerAccess.Unlock()
	for _, device := range snapshot.Devices {
		busid := device.BusID
		if _, started := c.workers[busid]; started || !c.wants(device) {
			continue
		}
		c.workers[busid] = struct{}{}
		c.workerGroup.Go(func() { c.runBusIDLoop(busid) })
	}
}

func (c *ClientService) runBusIDLoop(busid string) {
	for c.ctx.Err() == nil {
		c.workerAccess.Lock()
		snapshot := c.remote.Snapshot()
		index := slices.IndexFunc(snapshot.Devices, func(device ControlDeviceInfo) bool { return device.BusID == busid })
		if !snapshot.Connected || index < 0 || !c.wants(snapshot.Devices[index]) {
			delete(c.workers, busid)
			c.workerAccess.Unlock()
			return
		}
		c.workerAccess.Unlock()

		session, err := c.attemptAttach(snapshot.Devices[index])
		if err != nil {
			if c.ctx.Err() != nil {
				return
			}
			c.logger.Error("attach ", busid, ": ", err)
		} else {
			c.logger.Info("attached ", busid, " through ", session.Description())
			select {
			case <-session.Done():
				c.logger.Debug("import session for ", busid, " ended (", session.Description(), ")")
			case <-c.ctx.Done():
			}
			_ = session.Close()
		}
		if !sleepCtx(c.ctx, clientReconnectDelay) {
			return
		}
	}
}

func (c *ClientService) attemptAttach(device ControlDeviceInfo) (AttachedSession, error) {
	conn, info, err := c.remote.Import(c.ctx, device.BusID)
	if err != nil {
		return nil, err
	}
	// The standard import reply contains no serial. Validate the device
	// instance against the same snapshot that matched the user's rules.
	if info.IDVendor != device.VendorID || info.IDProduct != device.ProductID ||
		info.BusNum != device.BusNum || info.DevNum != device.DevNum {
		_ = conn.Close()
		return nil, E.New("device at ", device.BusID, " changed during import")
	}
	session, err := c.host.Attach(c.ctx, info, conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return session, nil
}
