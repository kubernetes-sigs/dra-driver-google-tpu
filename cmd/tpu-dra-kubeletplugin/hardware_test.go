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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeFiles creates every path relative to root with the given content.
func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatalf("cannot create %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatalf("cannot create %s: %v", path, err)
		}
	}
}

// tpu7xFourChipFiles returns a fake /dev and /sys tree modeling a 4-chip
// tpu7x-standard-4t host (8 VFIO IOMMU groups across 4 PCI slots, including
// groups 9 and 10 to exercise numeric ordering) plus an unrelated Google gVNIC
// VFIO device that must be ignored.
func tpu7xFourChipFiles() map[string]string {
	files := map[string]string{
		"dev/vfio/vfio": "",
		"dev/vfio/20":   "", // gVNIC bound to vfio-pci, must be ignored
		"sys/kernel/iommu_groups/20/devices/0000:00:04.0/vendor": googlePCIVendorID + "\n",
		"sys/kernel/iommu_groups/20/devices/0000:00:04.0/device": "0x0042\n",
	}
	slots := []struct {
		slot   string
		group0 string
		group1 string
	}{
		{"0000:00:07", "9", "10"},
		{"0000:00:08", "12", "13"},
		{"0000:00:09", "14", "15"},
		{"0000:00:0a", "16", "17"},
	}
	for i, s := range slots {
		files["dev/vfio/"+s.group0] = ""
		files["dev/vfio/"+s.group1] = ""
		files["sys/kernel/iommu_groups/"+s.group0+"/devices/"+s.slot+".0/vendor"] = googlePCIVendorID + "\n"
		files["sys/kernel/iommu_groups/"+s.group0+"/devices/"+s.slot+".0/device"] = "0x0076\n"
		files["sys/kernel/iommu_groups/"+s.group1+"/devices/"+s.slot+".1/vendor"] = googlePCIVendorID + "\n"
		files["sys/kernel/iommu_groups/"+s.group1+"/devices/"+s.slot+".1/device"] = "0x0076\n"
		if i == 0 {
			// Also cover optional subsystem_device present on real tpu7x VFs.
			files["sys/kernel/iommu_groups/"+s.group0+"/devices/"+s.slot+".0/subsystem_device"] = "0x00f2\n"
			files["sys/kernel/iommu_groups/"+s.group1+"/devices/"+s.slot+".1/subsystem_device"] = "0x00f2\n"
		}
	}
	return files
}

func TestProbeTPUHardware(t *testing.T) {
	tests := []struct {
		name           string
		files          map[string]string
		wantDevDir     string
		wantChipList   []tpuChip
		wantGeneration string
		wantNoTPUErr   bool
		wantErrSubstr  string
	}{
		{
			name: "accel devices",
			files: map[string]string{
				"dev/accel0": "",
				"dev/accel1": "",
				"dev/accel2": "",
				"dev/accel3": "",
				"dev/null":   "",
			},
			wantDevDir: devDirectory,
			wantChipList: []tpuChip{
				{name: "accel0", deviceFiles: []string{"accel0"}},
				{name: "accel1", deviceFiles: []string{"accel1"}},
				{name: "accel2", deviceFiles: []string{"accel2"}},
				{name: "accel3", deviceFiles: []string{"accel3"}},
			},
		},
		{
			name: "vfio devices of a recognized tpu generation",
			files: map[string]string{
				"dev/vfio/vfio": "",
				"dev/vfio/12":   "",
				"dev/vfio/13":   "",
				"sys/kernel/iommu_groups/12/devices/0000:00:05.0/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:05.0/device": "0x006f\n", // v6e
				"sys/kernel/iommu_groups/13/devices/0000:00:06.0/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/13/devices/0000:00:06.0/device": "0x006f\n", // v6e
			},
			wantDevDir:     devDirectoryVfio,
			wantGeneration: "v6e",
			wantChipList: []tpuChip{
				{name: "12", deviceFiles: []string{"12"}},
				{name: "13", deviceFiles: []string{"13"}},
			},
		},
		{
			name:           "tpu7x groups two VFs per PCI slot into one chip and ignores non-TPU vfio devices",
			files:          tpu7xFourChipFiles(),
			wantDevDir:     devDirectoryVfio,
			wantGeneration: "tpu7x",
			wantChipList: []tpuChip{
				{name: "0000-00-07", deviceFiles: []string{"9", "10"}},
				{name: "0000-00-08", deviceFiles: []string{"12", "13"}},
				{name: "0000-00-09", deviceFiles: []string{"14", "15"}},
				{name: "0000-00-0a", deviceFiles: []string{"16", "17"}},
			},
		},
		{
			name: "tpu7x incomplete slot alongside a complete slot returns an error",
			files: map[string]string{
				"dev/vfio/vfio": "",
				"dev/vfio/10":   "",
				"dev/vfio/11":   "",
				"dev/vfio/12":   "",
				"sys/kernel/iommu_groups/10/devices/0000:00:07.0/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/10/devices/0000:00:07.0/device": "0x0076\n",
				"sys/kernel/iommu_groups/11/devices/0000:00:07.1/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/11/devices/0000:00:07.1/device": "0x0076\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:08.0/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:08.0/device": "0x0076\n",
			},
			wantErrSubstr: "has 1 PCIe function(s)",
		},
		{
			name: "tpu7x slot with excess VFs returns an error",
			files: map[string]string{
				"dev/vfio/vfio": "",
				"dev/vfio/10":   "",
				"dev/vfio/11":   "",
				"dev/vfio/12":   "",
				"sys/kernel/iommu_groups/10/devices/0000:00:07.0/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/10/devices/0000:00:07.0/device": "0x0076\n",
				"sys/kernel/iommu_groups/11/devices/0000:00:07.1/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/11/devices/0000:00:07.1/device": "0x0076\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:07.2/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:07.2/device": "0x0076\n",
			},
			wantErrSubstr: "has 3 PCIe function(s)",
		},
		{
			name: "tpu7x dual-VF chip sharing one IOMMU group with uppercase PCI id",
			files: map[string]string{
				"dev/vfio/vfio": "",
				"dev/vfio/12":   "",
				"sys/kernel/iommu_groups/12/devices/0000:00:07.0/vendor": "0X1AE0\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:07.0/device": "0X0076\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:07.1/vendor": "0X1AE0\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:07.1/device": "0X0076\n",
			},
			wantDevDir:     devDirectoryVfio,
			wantGeneration: "tpu7x",
			wantChipList: []tpuChip{
				{name: "0000-00-07", deviceFiles: []string{"12"}},
			},
		},
		{
			name: "mixed tpu generations across slots clear generation",
			files: map[string]string{
				"dev/vfio/vfio": "",
				"dev/vfio/12":   "",
				"dev/vfio/13":   "",
				"sys/kernel/iommu_groups/12/devices/0000:00:05.0/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:05.0/device": "0x006f\n", // v6e
				"sys/kernel/iommu_groups/13/devices/0000:00:06.0/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/13/devices/0000:00:06.0/device": "0x0063\n", // v5e
			},
			wantDevDir:     devDirectoryVfio,
			wantGeneration: "",
			wantChipList: []tpuChip{
				{name: "12", deviceFiles: []string{"12"}},
				{name: "13", deviceFiles: []string{"13"}},
			},
		},
		{
			name: "two single-VF slots sharing an IOMMU group use distinct PCI slot names",
			files: map[string]string{
				"dev/vfio/vfio": "",
				"dev/vfio/12":   "",
				"sys/kernel/iommu_groups/12/devices/0000:00:05.0/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:05.0/device": "0x006f\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:06.0/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:06.0/device": "0x006f\n",
			},
			wantDevDir:     devDirectoryVfio,
			wantGeneration: "v6e",
			wantChipList: []tpuChip{
				{name: "0000-00-05", deviceFiles: []string{"12"}},
				{name: "0000-00-06", deviceFiles: []string{"12"}},
			},
		},
		{
			name: "vfio device of an unrecognized generation is still counted",
			files: map[string]string{
				"dev/vfio/12": "",
				"sys/kernel/iommu_groups/12/devices/0000:00:05.0/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:05.0/device": "0x00ff\n", // not in tpuFamilyFromPCIIDs yet
			},
			wantDevDir: devDirectoryVfio,
			wantChipList: []tpuChip{
				{name: "12", deviceFiles: []string{"12"}},
			},
		},
		{
			name: "known non-tpu google device is ignored",
			files: map[string]string{
				"dev/vfio/12": "",
				"sys/kernel/iommu_groups/12/devices/0000:00:05.0/vendor": googlePCIVendorID + "\n",
				"sys/kernel/iommu_groups/12/devices/0000:00:05.0/device": "0x0042\n", // gVNIC
			},
			wantNoTPUErr: true,
		},
		{
			name: "vfio devices of another vendor are ignored",
			files: map[string]string{
				"dev/vfio/12": "",
				"sys/kernel/iommu_groups/12/devices/0000:00:05.0/vendor": "0x10de\n",
			},
			wantNoTPUErr: true,
		},
		{
			name:         "no device",
			files:        map[string]string{"dev/null": ""},
			wantNoTPUErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeFiles(t, root, tt.files)

			got, err := probeTPUHardware(root)
			if tt.wantNoTPUErr {
				if !errors.Is(err, errNoTPUDetected) {
					t.Fatalf("probeTPUHardware() error = %v, want %v", err, errNoTPUDetected)
				}
				return
			}
			if tt.wantErrSubstr != "" {
				if err == nil {
					t.Fatalf("probeTPUHardware() = %+v, want error containing %q", got, tt.wantErrSubstr)
				}
				if errors.Is(err, errNoTPUDetected) {
					t.Fatalf("probeTPUHardware() error = %v, want non-errNoTPUDetected error", err)
				}
				if !strings.Contains(err.Error(), tt.wantErrSubstr) {
					t.Fatalf("probeTPUHardware() error = %q, want substring %q", err.Error(), tt.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.devDirectory != tt.wantDevDir {
				t.Errorf("probeTPUHardware() devDirectory = %s, want %s", got.devDirectory, tt.wantDevDir)
			}
			if got.chipCount != len(tt.wantChipList) {
				t.Errorf("probeTPUHardware() chipCount = %d, want %d", got.chipCount, len(tt.wantChipList))
			}
			if got.generation != tt.wantGeneration {
				t.Errorf("probeTPUHardware() generation = %q, want %q", got.generation, tt.wantGeneration)
			}
			if !reflect.DeepEqual(got.chips, tt.wantChipList) {
				t.Errorf("probeTPUHardware() chips = %+v, want %+v", got.chips, tt.wantChipList)
			}
		})
	}
}

func TestTpuFamilyFromPCIIDs(t *testing.T) {
	tests := []struct {
		name      string
		device    string
		subsystem string
		wantGen   string
		wantVFs   int
		wantOK    bool
	}{
		{name: "v3", device: "0x0027", subsystem: "0x004f", wantGen: "v3", wantVFs: 1, wantOK: true},
		{name: "v2 is not supported by this driver", device: "0x0027", subsystem: "0x004e", wantOK: false},
		{name: "v4", device: "0x005e", wantGen: "v4", wantVFs: 1, wantOK: true},
		{name: "v5e", device: "0x0063", wantGen: "v5lite", wantVFs: 1, wantOK: true},
		{name: "v5p", device: "0x0062", wantGen: "v5p", wantVFs: 1, wantOK: true},
		{name: "v6e", device: "0x006f", wantGen: "v6e", wantVFs: 1, wantOK: true},
		{name: "tpu7x", device: "0x0076", wantGen: "tpu7x", wantVFs: 2, wantOK: true},
		{name: "unrecognized device id", device: "0xffff", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := tpuFamilyFromPCIIDs(tt.device, tt.subsystem)
			if ok != tt.wantOK {
				t.Fatalf("tpuFamilyFromPCIIDs(%q, %q) ok = %v, want %v", tt.device, tt.subsystem, ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if got.generations[0] != tt.wantGen {
				t.Errorf("tpuFamilyFromPCIIDs(%q, %q) generation = %q, want %q", tt.device, tt.subsystem, got.generations[0], tt.wantGen)
			}
			if got.expectedVFsPerChip() != tt.wantVFs {
				t.Errorf("tpuFamilyFromPCIIDs(%q, %q) expectedVFsPerChip() = %d, want %d", tt.device, tt.subsystem, got.expectedVFsPerChip(), tt.wantVFs)
			}
		})
	}
}

func TestSingleHostTopology(t *testing.T) {
	tests := []struct {
		tpuGen    string
		chipCount int
		want      string
	}{
		{tpuGen: "v6e", chipCount: 1, want: "1x1"},
		{tpuGen: "v6e", chipCount: 2, want: "1x2"},
		{tpuGen: "v6e", chipCount: 4, want: "2x2"},
		{tpuGen: "v6e", chipCount: 8, want: "2x4"},
		{tpuGen: "v6e", chipCount: 16, want: ""},
		{tpuGen: "tpu7x", chipCount: 1, want: "1x1x1"},
		{tpuGen: "tpu7x", chipCount: 4, want: "2x2x1"},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/%d", tt.tpuGen, tt.chipCount), func(t *testing.T) {
			if got := singleHostTopology(tt.tpuGen, tt.chipCount); got != tt.want {
				t.Errorf("singleHostTopology(%q, %d) = %q, want %q", tt.tpuGen, tt.chipCount, got, tt.want)
			}
		})
	}
}

func TestCompleteLabelsFromHardware(t *testing.T) {
	tests := []struct {
		name     string
		labels   map[string]string
		hardware *tpuHardware
		want     map[string]string
	}{
		{
			name:     "unlabeled node",
			labels:   map[string]string{AcceleratorLabel: "tpu-v6e-slice"},
			hardware: &tpuHardware{devDirectory: devDirectoryVfio, chipCount: 8},
			want: map[string]string{
				AcceleratorLabel:      "tpu-v6e-slice",
				AcceleratorCountLabel: "8",
				TopologyLabel:         "2x4",
			},
		},
		{
			name:     "unlabeled tpu7x node gets 3D topology",
			labels:   map[string]string{AcceleratorLabel: "tpu7x"},
			hardware: &tpuHardware{devDirectory: devDirectoryVfio, chipCount: 4, generation: "tpu7x"},
			want: map[string]string{
				AcceleratorLabel:      "tpu7x",
				AcceleratorCountLabel: "4",
				TopologyLabel:         "2x2x1",
			},
		},
		{
			name: "labels win over the derived topology",
			labels: map[string]string{
				AcceleratorLabel:      "tpu-v6e-slice",
				AcceleratorCountLabel: "4",
				TopologyLabel:         "4x8",
			},
			hardware: &tpuHardware{devDirectory: devDirectoryVfio, chipCount: 4},
			want: map[string]string{
				AcceleratorLabel:      "tpu-v6e-slice",
				AcceleratorCountLabel: "4",
				TopologyLabel:         "4x8",
			},
		},
		{
			name:     "unknown chip count keeps the topology unset",
			labels:   map[string]string{AcceleratorLabel: "tpu-v4-podslice"},
			hardware: &tpuHardware{devDirectory: devDirectory, chipCount: 3},
			want: map[string]string{
				AcceleratorLabel:      "tpu-v4-podslice",
				AcceleratorCountLabel: "3",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			completeLabelsFromHardware(tt.labels, tt.hardware)
			if !reflect.DeepEqual(tt.labels, tt.want) {
				t.Errorf("completeLabelsFromHardware() got = %v, want %v", tt.labels, tt.want)
			}
		})
	}
}
