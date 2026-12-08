/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"k8s.io/klog/v2"
)

const (
	// googlePCIVendorID is the PCI vendor identifier of Google. Vendor alone
	// does not mean TPU: Google also ships other devices under it, e.g. the
	// gVNIC network device (0x0042) or its NVMe controller (0x001f), see the
	// registry at https://admin.pci-ids.ucw.cz/read/PC/1ae0. Those are excluded
	// by knownNonTPUGoogleDeviceIDs below; the device id otherwise only decides
	// the generation (tpuFamilyFromPCIIDs), not whether it is a TPU, so an
	// unlisted future chip is still counted, just with an unknown generation.
	googlePCIVendorID = "0x1ae0"

	iommuGroupsPath = "sys/kernel/iommu_groups"
)

var (
	accelDeviceRegex = regexp.MustCompile(`^accel[0-9]+$`)
	vfioGroupRegex   = regexp.MustCompile(`^[0-9]+$`)
	pciSlotRegex     = regexp.MustCompile(`^(.+)\.\d+$`)

	// knownNonTPUGoogleDeviceIDs lists the PCI device ids Google ships under
	// its vendor id for devices that are not TPU chips, so that one of them
	// bound to vfio-pci is not mistaken for a TPU. Sourced from
	// https://admin.pci-ids.ucw.cz/read/PC/1ae0; add to this list if Google
	// registers a new non-TPU device there.
	knownNonTPUGoogleDeviceIDs = map[string]bool{
		"0x001f": true, // NVMe device
		"0x0042": true, // Compute Engine Virtual Ethernet (gVNIC)
		"0xabcd": true, // Airbrush Combined Paintbox IPU/Oscar Edge TPU (Pixel Neural Core)
	}
)

// errNoTPUDetected is returned when the node the driver runs on does not expose
// any TPU hardware. It is not a fatal condition: the driver is expected to be
// deployed on heterogeneous clusters where only a subset of nodes has TPUs.
var errNoTPUDetected = errors.New("no TPU hardware detected on this node")

// tpuChip describes a single physical TPU chip discovered on the local host
// and the character device file(s) inside tpuHardware.devDirectory that expose
// it. Generations up to v6e expose one device file per chip (e.g. "accel0" or
// "12"); dual-chiplet generations like tpu7x expose two PCIe functions sharing
// a PCI slot, each in its own IOMMU group (e.g. ["12", "13"]).
type tpuChip struct {
	// name is the stable DRA ResourceSlice device name for this chip (a valid
	// DNS-1123 label, e.g. "accel0", "12", or "0000-00-07" for multi-VF chips).
	name string
	// deviceFiles lists the file name(s) inside tpuHardware.devDirectory that
	// belong to this chip.
	deviceFiles []string
}

// tpuHardware describes the TPU chips found on the local host.
type tpuHardware struct {
	// devDirectory holds the character device of every chip.
	devDirectory string
	chipCount    int
	// chips lists the discovered physical chips and their backing device files.
	chips []tpuChip
	// generation is the TPU generation read from the PCI ids of the vfio
	// devices, in the vocabulary AcceleratorGen (see topology.go) uses. Empty when
	// the devices are not bound to vfio-pci (generations up to v4 use
	// /dev/accel instead) or their generation is not one
	// tpuFamilyFromPCIIDs recognizes yet.
	generation string
}

// tpuGenerationFamily is a TPU generation family this driver supports: every
// chip of a family shares one PCI device id (and, when that id is reused
// across families as v2 and v3 do, a subsystem id too).
type tpuGenerationFamily struct {
	pciDeviceID string
	// pciSubsystemID disambiguates a pciDeviceID reused by more than one
	// family. Leave empty when the device id alone is enough.
	pciSubsystemID string
	// generations lists every string AcceleratorGen (see topology.go) can return
	// for a chip of this family. More than one when the same silicon takes
	// more than one form factor the PCI id cannot tell apart, e.g. v4 and
	// v4lite, or v5lite (v5e) and v5litepod: tpuFamilyFromPCIIDs then
	// resolves to the first, which completeLabelsFromHardware (labels.go) only
	// uses to double check a label another source already provided, never to
	// pick between the two on its own.
	generations []string
	// vfsPerChip is the number of PCIe functions exposed per physical chip.
	// Zero defaults to 1.
	vfsPerChip int
}

func (f tpuGenerationFamily) expectedVFsPerChip() int {
	if f.vfsPerChip > 0 {
		return f.vfsPerChip
	}
	return 1
}

// tpuGenerationFamilies is the single source of truth for the TPU generations
// this driver knows: it both tells hardware detection how to recognize a
// generation from its PCI ids (tpuFamilyFromPCIIDs) and tells
// AcceleratorGen (topology.go) which generation strings are valid
// (isValidTPUGeneration), so a new generation only has to be added here.
//
// To add one: find its PCI device id under
// /sys/bus/pci/devices/<addr>/device on a host with the chip, or in Google's
// own tpu-info tool, the closest thing to an authoritative source for these
// ids: https://github.com/AI-Hypercomputer/cloud-accelerator-diagnostics/blob/main/tpu_info/tpu_info/device.py
var tpuGenerationFamilies = []tpuGenerationFamily{
	// v2 shares this device id (subsystem 0x004e) but is not supported.
	{pciDeviceID: "0x0027", pciSubsystemID: "0x004f", generations: []string{"v3"}},
	{pciDeviceID: "0x005e", generations: []string{"v4", "v4lite"}},
	{pciDeviceID: "0x0063", generations: []string{"v5lite", "v5litepod"}}, // v5e
	{pciDeviceID: "0x0062", generations: []string{"v5p"}},
	{pciDeviceID: "0x006f", generations: []string{"v6e"}},
	{pciDeviceID: "0x0076", generations: []string{"tpu7x"}, vfsPerChip: 2}, // Ironwood
}

// isValidTPUGeneration reports whether v is a generation AcceleratorGen (see
// topology.go) can return, i.e. one listed in tpuGenerationFamilies.
func isValidTPUGeneration(v string) bool {
	for _, family := range tpuGenerationFamilies {
		for _, generation := range family.generations {
			if generation == v {
				return true
			}
		}
	}
	return false
}

// tpuFamilyFromPCIIDs returns the TPU generation family matching the PCI device
// id and subsystem id of a Google TPU chip, or false if this driver does not
// recognize the ids yet. A false here does not mean the device is not a TPU,
// see knownNonTPUGoogleDeviceIDs for the devices this driver knows are not.
func tpuFamilyFromPCIIDs(device, subsystem string) (tpuGenerationFamily, bool) {
	for _, family := range tpuGenerationFamilies {
		if family.pciDeviceID != device {
			continue
		}
		if family.pciSubsystemID != "" && family.pciSubsystemID != subsystem {
			continue
		}
		return family, true
	}
	return tpuGenerationFamily{}, false
}

// probeTPUHardware looks for TPU chips on the local host so that the driver
// does not have to trust the node labels. TPU generations up to v4 expose one
// /dev/accel<n> device per chip, later ones are bound to vfio-pci and expose
// one or more /dev/vfio/<iommu group> devices per chip (grouped by PCI slot
// for multi-function generations such as tpu7x). root is the host root, it is
// only meant to be overridden by tests.
func probeTPUHardware(root string) (*tpuHardware, error) {
	if chips := discoverAccelChips(filepath.Join(root, devDirectory)); len(chips) > 0 {
		return &tpuHardware{
			devDirectory: devDirectory,
			chipCount:    len(chips),
			chips:        chips,
		}, nil
	}

	chips, generation, err := discoverVfioTPUChips(root)
	if err != nil {
		return nil, err
	}
	if len(chips) > 0 {
		return &tpuHardware{
			devDirectory: devDirectoryVfio,
			chipCount:    len(chips),
			chips:        chips,
			generation:   generation,
		}, nil
	}

	return nil, fmt.Errorf("no TPU device found in %s or %s: %w", devDirectory, devDirectoryVfio, errNoTPUDetected)
}

// discoverAccelChips discovers the /dev/accel<n> devices exposed by the TPU driver.
func discoverAccelChips(devDir string) []tpuChip {
	entries, err := os.ReadDir(devDir)
	if err != nil {
		klog.V(3).Infof("Cannot read %s: %v", devDir, err)
		return nil
	}
	var chips []tpuChip
	for _, entry := range entries {
		if !entry.IsDir() && accelDeviceRegex.MatchString(entry.Name()) {
			chips = append(chips, tpuChip{
				name:        entry.Name(),
				deviceFiles: []string{entry.Name()},
			})
		}
	}
	return chips
}

type tpuPCIDevice struct {
	pciAddr     string
	generation  string
	expectedVFs int
}

type vfioSlot struct {
	pciAddrs    map[string]struct{}
	groups      map[string]struct{}
	generation  string
	mixed       bool
	expectedVFs int
}

// pciSlotFromAddr extracts the PCI slot (domain:bus:device) from a full PCI
// address (domain:bus:device.function), e.g. "0000:00:07.1" -> "0000:00:07".
func pciSlotFromAddr(addr string) string {
	if m := pciSlotRegex.FindStringSubmatch(addr); len(m) == 2 {
		return m[1]
	}
	return addr
}

// sanitizePCISlotName converts a PCI slot address (e.g. "0000:00:07") into a
// valid Kubernetes DNS-1123 label (e.g. "0000-00-07") suitable for use as a
// ResourceSlice device name.
func sanitizePCISlotName(slot string) string {
	var b strings.Builder
	b.Grow(len(slot))
	for _, r := range strings.ToLower(slot) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func compareDeviceFileNames(a, b string) int {
	ai, aErr := strconv.Atoi(a)
	bi, bErr := strconv.Atoi(b)
	if aErr == nil && bErr == nil {
		return cmp.Compare(ai, bi)
	}
	return strings.Compare(a, b)
}

// discoverVfioTPUChips discovers the physical TPU chips exposed under
// /dev/vfio/<iommu group>, grouping multiple PCIe functions that share a PCI
// slot (e.g. dual-chiplet tpu7x chips exposing two VFs per physical chip) into
// a single tpuChip. It also returns the generation of those chips when every
// one of them agrees on it (an empty generation is a valid agreement: it means
// none of them could be told apart, see tpuDevicesInIOMMUGroup). It returns a
// non-errNoTPUDetected error if a multi-VF slot does not expose its expected
// number of PCIe functions, so startup fails and retries instead of locking
// the node into a partial chip count. Other devices bound to vfio-pci also
// show up in /dev/vfio and are ignored.
func discoverVfioTPUChips(root string) ([]tpuChip, string, error) {
	entries, err := os.ReadDir(filepath.Join(root, devDirectoryVfio))
	if err != nil {
		klog.V(3).Infof("Cannot read %s: %v", devDirectoryVfio, err)
		return nil, "", nil
	}

	slots := make(map[string]*vfioSlot)
	for _, entry := range entries {
		if entry.IsDir() || !vfioGroupRegex.MatchString(entry.Name()) {
			continue
		}
		devs := tpuDevicesInIOMMUGroup(root, entry.Name())
		for _, dev := range devs {
			slotName := pciSlotFromAddr(dev.pciAddr)
			slot, exists := slots[slotName]
			if !exists {
				slot = &vfioSlot{
					pciAddrs:    make(map[string]struct{}),
					groups:      make(map[string]struct{}),
					generation:  dev.generation,
					expectedVFs: dev.expectedVFs,
				}
				slots[slotName] = slot
			} else if slot.generation != dev.generation {
				slot.mixed = true
			}
			slot.pciAddrs[dev.pciAddr] = struct{}{}
			slot.groups[entry.Name()] = struct{}{}
			if dev.expectedVFs > slot.expectedVFs {
				slot.expectedVFs = dev.expectedVFs
			}
		}
	}

	slotNames := make([]string, 0, len(slots))
	groupSlots := make(map[string]int, len(slots))
	for slotName, slot := range slots {
		slotNames = append(slotNames, slotName)
		for group := range slot.groups {
			groupSlots[group]++
		}
	}
	slices.Sort(slotNames)

	var generation string
	sawGeneration := false
	mixed := false

	chips := make([]tpuChip, 0, len(slotNames))
	for _, slotName := range slotNames {
		slot := slots[slotName]
		groups := make([]string, 0, len(slot.groups))
		for group := range slot.groups {
			groups = append(groups, group)
		}
		slices.SortFunc(groups, compareDeviceFileNames)

		if slot.expectedVFs > 1 && len(slot.pciAddrs) != slot.expectedVFs {
			return nil, "", fmt.Errorf("PCI slot %s (%s) has %d PCIe function(s) (IOMMU groups %v), expected %d",
				slotName, slot.generation, len(slot.pciAddrs), groups, slot.expectedVFs)
		}

		if slot.mixed {
			mixed = true
		} else {
			switch {
			case !sawGeneration:
				generation = slot.generation
				sawGeneration = true
			case generation != slot.generation:
				mixed = true
			}
		}

		chipName := groups[0]
		if slot.expectedVFs > 1 || len(groups) > 1 || groupSlots[groups[0]] > 1 {
			chipName = sanitizePCISlotName(slotName)
		}
		chips = append(chips, tpuChip{
			name:        chipName,
			deviceFiles: groups,
		})
	}

	if mixed {
		klog.Warningf("IOMMU groups in %s report more than one TPU generation, ignoring all of them", devDirectoryVfio)
		return chips, "", nil
	}
	return chips, generation, nil
}

// tpuDevicesInIOMMUGroup returns every Google TPU PCI device present in the
// given IOMMU group along with its recognized generation (empty if unknown)
// and expected number of VFs per chip. A device with Google's vendor id that
// is not in knownNonTPUGoogleDeviceIDs is assumed to be a TPU of an
// unrecognized generation rather than ignored, so that a chip this driver
// predates is still counted; completeLabelsFromHardware (see labels.go) then
// falls back to the usual sources for its accelerator string.
func tpuDevicesInIOMMUGroup(root, group string) []tpuPCIDevice {
	devices, err := os.ReadDir(filepath.Join(root, iommuGroupsPath, group, "devices"))
	if err != nil {
		klog.V(3).Infof("Cannot read the devices of IOMMU group %s: %v", group, err)
		return nil
	}
	var found []tpuPCIDevice
	for _, device := range devices {
		devicePath := filepath.Join(root, iommuGroupsPath, group, "devices", device.Name())
		vendor, err := os.ReadFile(filepath.Join(devicePath, "vendor"))
		// Sysfs always reports lowercase hex, EqualFold is just future proofing.
		if err != nil || !strings.EqualFold(strings.TrimSpace(string(vendor)), googlePCIVendorID) {
			continue
		}
		deviceIDRaw, err := os.ReadFile(filepath.Join(devicePath, "device"))
		if err != nil {
			continue
		}
		deviceID := strings.ToLower(strings.TrimSpace(string(deviceIDRaw)))
		if knownNonTPUGoogleDeviceIDs[deviceID] {
			continue
		}
		// Absent on devices that do not set a subsystem id, which is fine:
		// tpuFamilyFromPCIIDs only needs it to disambiguate a reused id.
		subsystem, _ := os.ReadFile(filepath.Join(devicePath, "subsystem_device"))
		family, ok := tpuFamilyFromPCIIDs(deviceID, strings.ToLower(strings.TrimSpace(string(subsystem))))
		gen := ""
		expectedVFs := 1
		if ok {
			gen = family.generations[0]
			expectedVFs = family.expectedVFsPerChip()
		} else {
			klog.V(3).Infof("Google PCI device %s in IOMMU group %s has an unrecognized device id %s, assuming it is a TPU of an unknown generation; add it to tpuGenerationFamilies if it is not", device.Name(), group, deviceID)
		}
		found = append(found, tpuPCIDevice{
			pciAddr:     device.Name(),
			generation:  gen,
			expectedVFs: expectedVFs,
		})
	}
	return found
}
