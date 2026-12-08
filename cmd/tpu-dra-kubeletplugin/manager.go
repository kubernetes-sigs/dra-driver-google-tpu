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
	"fmt"
	"math/rand"
	"os"
	"path"
	"regexp"
	"slices"

	"github.com/google/uuid"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

const (
	tpuV4DeviceRegex        = `^accel[0-9]*$`
	tpuDeviceNumericalRegex = `^\d+$`
	defaultDeviceID         = "vfio"
	// libtpuLogDir is the host path that libtpu writes its logs to. It is shared by
	// every claim on the node and tailed by the log collector sidecar.
	libtpuLogDir = "/tmp/tpu_logs"
)

type AllocatableDevices map[string]*AllocatableDevice

type AllocatableDevice struct {
	UUID        string `json:"uuid"`
	name        string
	index       int
	tpuGen      string
	brand       string
	allocatable bool
	// deviceFiles lists the character device file name(s) inside DevDirectory
	// belonging to this chip (e.g. ["accel0"], ["12"], or ["12", "13"] for
	// dual-chiplet tpu7x). Empty falls back to []string{name}.
	deviceFiles []string
	// Properties of the TPU the chip belongs to, what a claim selects on.
	accelerator string
	chipCount   int
	topology    string
}

func (d *AllocatableDevice) files() []string {
	if len(d.deviceFiles) > 0 {
		return d.deviceFiles
	}
	return []string{d.name}
}

// tpuManager manages google tpu devices.
type tpuManager struct {
	DevDirectory string
	tpuGen       string
	tpuChipCount int
	probedChips  []tpuChip
	nodeLabels   map[string]string
	envs         map[string]string
	commonMounts []*cdispec.Mount
	tpuLogDir    string
}

func NewTPUManager(nodeLabels map[string]string, hardware *tpuHardware) (*tpuManager, error) {
	accelerator := nodeLabels[AcceleratorLabel]
	acceleratorCount := nodeLabels[AcceleratorCountLabel]
	topology := nodeLabels[TopologyLabel]
	enableICIResiliency := nodeLabels[ICIResiliency]

	// Get TPU generation (v4, v5, etc.) and chips per node count from node labels.
	tpuGen, err := AcceleratorGen(nodeLabels[AcceleratorLabel])
	if err != nil {
		return nil, err
	}

	klog.Infof("Accelerator count from node labels: %s", acceleratorCount)
	chipCount, err := ChipCount(acceleratorCount)
	if err != nil {
		return nil, fmt.Errorf("cannot determine the number of TPU chips of the node, set --tpu-chip-count or the %s label: %w", AcceleratorCountLabel, err)
	}

	// Initialize environment variables that will be set in containers requesting TPU resources.
	// Currently all TPU chips on a node are allocated together to one container.
	envs, err := InitEnvs(InitEnvOptions{
		Accelerator:         accelerator,
		Topology:            topology,
		ChipCount:           chipCount,
		RequestedChipCount:  chipCount,
		EnableICIResiliency: enableICIResiliency,
	})
	if err != nil {
		return nil, fmt.Errorf("error initializing environment variables: %w", err)
	}

	commonMounts := []*cdispec.Mount{{
		HostPath:      libtpuLogDir,
		ContainerPath: libtpuLogDir,
		Options:       []string{"rw", "nosuid", "nodev", "bind"},
	},
	}

	var devDirectory string
	var probedChips []tpuChip
	if hardware != nil {
		devDirectory = hardware.devDirectory
		probedChips = hardware.chips
	}

	return &tpuManager{
		tpuGen:       tpuGen,
		DevDirectory: devDirectory,
		tpuChipCount: chipCount,
		probedChips:  probedChips,
		nodeLabels:   nodeLabels,
		envs:         envs,
		commonMounts: commonMounts,
		tpuLogDir:    libtpuLogDir,
	}, nil
}

func (d *AllocatableDevice) GetDevice() resourceapi.Device {
	device := resourceapi.Device{
		Name: d.name,
		Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			"index": {
				IntValue: ptr.To(int64(d.index)),
			},
			"uuid": {
				StringValue: ptr.To(d.UUID),
			},
			"tpuGen": {
				StringValue: ptr.To(d.tpuGen),
			},
			"brand": {
				StringValue: ptr.To(d.brand),
			},
			"accelerator": {
				StringValue: ptr.To(d.accelerator),
			},
			"chipCount": {
				IntValue: ptr.To(int64(d.chipCount)),
			},
		},
	}
	// A node of a multi host slice cannot always tell its topology.
	if d.topology != "" {
		device.Attributes["topology"] = resourceapi.DeviceAttribute{
			StringValue: ptr.To(d.topology),
		}
	}
	return device
}

func (tm *tpuManager) getTpuInfo(i int, chip tpuChip) *AllocatableDevice {
	uuid := tm.generateUUIDs(deviceUUIDSeed(os.Getenv("NODE_NAME"), chip.name))
	allocatableDevice := &AllocatableDevice{
		UUID:  uuid,
		name:  chip.name,
		index: i,
		// memoryBytes:   memory.Total, Question?
		tpuGen:      tm.tpuGen,
		brand:       "Google",
		allocatable: true,
		deviceFiles: slices.Clone(chip.deviceFiles),
		accelerator: tm.nodeLabels[AcceleratorLabel],
		chipCount:   tm.tpuChipCount,
		topology:    tm.nodeLabels[TopologyLabel],
	}
	return allocatableDevice
}

// Discovers all TPU devices available on the local node. When probeTPUHardware
// already resolved the physical chips (including PCI-slot grouping for multi-VF
// generations like tpu7x and filtering of non-TPU VFIO devices), those chips
// are used directly; otherwise it falls back to scanning DevDirectory.
func (tm *tpuManager) enumerateAllPossibleTpuDevices() (AllocatableDevices, error) {
	klog.Info("Enumerating all possible Tpu Devices")

	chips := tm.probedChips
	if len(chips) == 0 {
		// The device naming depends on the kernel interface the chips are bound to,
		// not on the TPU generation, which may be unknown to this driver.
		reg := regexp.MustCompile(tpuV4DeviceRegex)
		if tm.DevDirectory == devDirectoryVfio {
			reg = regexp.MustCompile(tpuDeviceNumericalRegex)
		}
		files, err := os.ReadDir(tm.DevDirectory)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			if reg.MatchString(f.Name()) {
				chips = append(chips, tpuChip{
					name:        f.Name(),
					deviceFiles: []string{f.Name()},
				})
			}
		}
	}

	allocatableDevices := make(AllocatableDevices, len(chips))
	for i, chip := range chips {
		device := tm.getTpuInfo(i, chip)
		klog.Infof("Found Google TPU %q (device files: %v)", device.name, device.files())
		allocatableDevices[device.name] = device
	}
	// how to handle this gracefully?
	if len(allocatableDevices) != tm.tpuChipCount {
		return nil, fmt.Errorf("found %d TPU devices in %s, the node is expected to have %d chips", len(allocatableDevices), tm.DevDirectory, tm.tpuChipCount)
	}
	klog.Info("Number of devices discovered", len(allocatableDevices))
	return allocatableDevices, nil
}

// deviceUUIDSeed returns the seed used to derive a chip's UUID. TPUs expose no
// hardware UUID, so the UUID is derived deterministically from the node name and
// the chip's device name (e.g. "accel0", "0", or PCI slot "0000-00-07" for
// multi-VF chips), which identifies the chip on the host and is also its
// ResourceSlice device name. This makes the UUID unique per chip on a node and
// stable across plugin restarts.
func deviceUUIDSeed(nodeName, deviceName string) string {
	return nodeName + "/" + deviceName
}

// generateUUIDs derives a deterministic "tpu-<uuid>" string from seed.
func (tm *tpuManager) generateUUIDs(seed string) string {
	rand := rand.New(rand.NewSource(hash(seed)))

	charset := make([]byte, 16)
	rand.Read(charset)
	uuid, _ := uuid.FromBytes(charset)
	return "tpu-" + uuid.String()
}

func hash(s string) int64 {
	h := int64(0)
	for _, c := range s {
		h = 31*h + int64(c)
	}
	return h
}

// DeviceNodeContainerEdits returns the CDI device nodes to mount for device.
func (tm *tpuManager) DeviceNodeContainerEdits(device *AllocatableDevice) []*cdispec.DeviceNode {
	files := device.files()
	deviceNodes := make([]*cdispec.DeviceNode, 0, len(files)+1)
	for _, file := range files {
		deviceNodes = append(deviceNodes, &cdispec.DeviceNode{
			Path:        path.Join(tm.DevDirectory, file),
			HostPath:    path.Join(tm.DevDirectory, file),
			Permissions: "mrw",
		})
	}
	// VFIO devices (v5, v6e, tpu7x, etc.) require /dev/vfio/vfio to be mounted into the container.
	if tm.DevDirectory == devDirectoryVfio {
		deviceNodes = append(deviceNodes, &cdispec.DeviceNode{
			Path:        path.Join(tm.DevDirectory, defaultDeviceID),
			HostPath:    path.Join(tm.DevDirectory, defaultDeviceID),
			Permissions: "mrw",
		})
	}
	return deviceNodes
}
