package usbip

import "slices"

type DeviceKey struct {
	BusID     string
	VendorID  uint16
	ProductID uint16
	Serial    string
}

func (d DeviceKey) identity() DeviceKey {
	if d.Serial != "" {
		d.BusID = ""
	}
	return d
}

func matches(m DeviceMatch, d DeviceKey) bool {
	if m.IsZero() {
		return false
	}
	if m.BusID != "" && m.BusID != d.BusID {
		return false
	}
	if m.VendorID != 0 && uint16(m.VendorID) != d.VendorID {
		return false
	}
	if m.ProductID != 0 && uint16(m.ProductID) != d.ProductID {
		return false
	}
	if m.Serial != "" && m.Serial != d.Serial {
		return false
	}
	return true
}

func SelectMatches(patterns []DeviceMatch, keys []DeviceKey) []int {
	if len(patterns) == 0 || len(keys) == 0 {
		return nil
	}
	hit := make(map[int]struct{})
	for _, pattern := range patterns {
		for i := range keys {
			if matches(pattern, keys[i]) {
				hit[i] = struct{}{}
			}
		}
	}
	out := make([]int, 0, len(hit))
	for i := range hit {
		out = append(out, i)
	}
	slices.Sort(out)
	return out
}

func selectExportDevices(matches []DeviceMatch, keys []DeviceKey) []int {
	if matches == nil {
		indices := make([]int, len(keys))
		for i := range indices {
			indices[i] = i
		}
		return indices
	}
	return SelectMatches(matches, keys)
}
