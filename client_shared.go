package usbip

import (
	"context"
	"slices"
)

type clientAssignedWorker struct {
	target  clientTarget
	updates chan string
}

func (c *ClientService) initializeWorkers() {
	if !c.assignment.Matched() {
		return
	}
	targets := c.assignment.targets
	workers := make([]*clientAssignedWorker, len(targets))
	for i, target := range targets {
		workers[i] = &clientAssignedWorker{
			target:  target,
			updates: make(chan string, 1),
		}
	}
	c.workerAccess.Lock()
	c.assignedWorkers = workers
	c.workerAccess.Unlock()

	for _, worker := range workers {
		c.workerGroup.Add(1)
		go func(assigned *clientAssignedWorker) {
			defer c.workerGroup.Done()
			c.runAssignedWorker(assigned)
		}(worker)
	}
}

func (c *ClientService) syncRemoteStateContext(ctx context.Context) error {
	entries, err := fetchDevList(ctx, c.remote.dialer, c.remote.serverAddr)
	if err != nil {
		return err
	}
	if !c.assignment.Matched() {
		c.applyRemoteExports(entries)
		return nil
	}
	c.applyMatchedExportsWithRetained(entries, nil)
	return nil
}

func (c *ClientService) applyRemoteDeviceState(devices []ControlDeviceInfo) {
	availableEntries := controlDeviceInfoToEntries(devices, true)
	if !c.assignment.Matched() {
		c.applyRemoteExports(availableEntries)
		return
	}
	knownKeys := make(map[string]DeviceKey, len(devices))
	for _, device := range devices {
		if device.BusID == "" {
			continue
		}
		knownKeys[device.BusID] = device.deviceKey()
	}
	c.applyMatchedExportsWithRetained(availableEntries, knownKeys)
}

func (c *ClientService) applyRemoteExports(entries []DeviceEntry) {
	desired := make(map[string]struct{}, len(entries))
	for i := range entries {
		busid := entries[i].Info.BusIDString()
		if busid == "" {
			continue
		}
		desired[busid] = struct{}{}
	}

	c.workerAccess.Lock()
	c.assignment.SetAllDesired(desired)
	var stopCancels []context.CancelFunc
	for busid, worker := range c.allWorkers {
		if _, wanted := desired[busid]; wanted {
			continue
		}
		// A busy device is omitted from devlists; never stop the worker
		// that is the reason it is busy.
		if c.assignment.IsActive(busid) {
			continue
		}
		stopCancels = append(stopCancels, worker.cancel)
		delete(c.allWorkers, busid)
	}
	var start []string
	for busid := range desired {
		if _, exists := c.allWorkers[busid]; exists {
			continue
		}
		start = append(start, busid)
	}
	slices.Sort(start)
	for _, busid := range start {
		c.startRemoteBusIDWorkerLocked(busid)
	}
	c.workerAccess.Unlock()

	for _, cancel := range stopCancels {
		cancel()
	}
}

func (c *ClientService) applyMatchedExportsWithRetained(entries []DeviceEntry, knownKeys map[string]DeviceKey) {
	next, previous := c.assignment.ApplyMatched(entries, knownKeys)
	if next == nil {
		return
	}
	c.workerAccess.Lock()
	workers := append([]*clientAssignedWorker(nil), c.assignedWorkers...)
	c.workerAccess.Unlock()
	for i, worker := range workers {
		if previous[i] == next[i] {
			continue
		}
		worker.setDesiredBusID(next[i])
	}
}

func (c *ClientService) runAssignedWorker(worker *clientAssignedWorker) {
	var current string
	var runnerCancel context.CancelFunc
	var runnerDone chan struct{}

	stopRunner := func() {
		if runnerCancel == nil {
			return
		}
		runnerCancel()
		<-runnerDone
		runnerCancel = nil
		runnerDone = nil
	}

	for {
		select {
		case <-c.ctx.Done():
			return
		case desired := <-worker.updates:
			if desired == current {
				continue
			}
			stopRunner()
			current = desired
			if desired == "" {
				continue
			}

			runCtx, cancel := context.WithCancel(c.ctx)
			done := make(chan struct{})
			runnerCancel = cancel
			runnerDone = done

			match := worker.target.match
			if worker.target.fixedBusID != "" {
				match = DeviceMatch{BusID: worker.target.fixedBusID}
			}
			c.workerGroup.Add(1)
			go func(busid, description string, expected DeviceMatch) {
				defer c.workerGroup.Done()
				defer close(done)
				c.runBusIDLoop(runCtx, busid, description, expected)
			}(desired, describeMatch(match), match)
		}
	}
}

func (w *clientAssignedWorker) setDesiredBusID(busid string) {
	select {
	case w.updates <- busid:
		return
	default:
	}
	select {
	case <-w.updates:
	default:
	}
	w.updates <- busid
}

func (c *ClientService) startRemoteBusIDWorkerLocked(busid string) {
	runCtx, cancel := context.WithCancel(c.ctx)
	worker := &clientRemoteWorker{cancel: cancel}
	c.allWorkers[busid] = worker
	c.workerGroup.Add(1)
	go func() {
		defer c.workerGroup.Done()
		c.runBusIDLoop(runCtx, busid, busid, DeviceMatch{BusID: busid})
		cancel()
		c.workerAccess.Lock()
		if c.allWorkers[busid] == worker {
			delete(c.allWorkers, busid)
			if c.ctx.Err() == nil && c.assignment.IsRetryDesired(busid) {
				c.startRemoteBusIDWorkerLocked(busid)
			}
		}
		c.workerAccess.Unlock()
	}()
}

func (c *ClientService) stopAllWorkers() {
	c.workerAccess.Lock()
	cancels := make([]context.CancelFunc, 0, len(c.allWorkers))
	for _, worker := range c.allWorkers {
		cancels = append(cancels, worker.cancel)
	}
	c.allWorkers = make(map[string]*clientRemoteWorker)
	c.workerAccess.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
}
