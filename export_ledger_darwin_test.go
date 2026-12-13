//go:build darwin && !ios && cgo

package usbip

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDarwinStaleExportBroadcastsUnavailableUpdate(t *testing.T) {
	t.Parallel()

	ledger := newExportLedger(nil)
	entry := darwinFakeDeviceEntry()
	export := &darwinExport{
		busid:      entry.Info.BusIDString(),
		registryID: 0x1234,
		entry:      entry,
	}

	ledger.ApplyHostSnapshot(ExportInventory{Exports: map[string]Export{export.busid: export}})
	ledger.SeedBroadcastState()

	sub := ledger.Subscribe(nil, &ServerListener{all: true})
	select {
	case <-sub.send:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial snapshot")
	}

	export.stale = true

	if !ledger.BroadcastIfChanged() {
		t.Fatal("expected stale darwin export to broadcast an update")
	}

	select {
	case message := <-sub.send:
		require.Equal(t, controlFrameDeviceSnapshot, message.Frame.Type)

		var snapshot controlDeviceSnapshot
		require.NoError(t, unmarshalControlPayload(message.Payload, &snapshot))
		require.Len(t, snapshot.Devices, 1)
		require.Equal(t, export.busid, snapshot.Devices[0].BusID)
		require.Equal(t, DeviceStateUnavailable, snapshot.Devices[0].State)
		require.Equal(t, "device removed", snapshot.Devices[0].StatusReason)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for unavailable update")
	}
}
