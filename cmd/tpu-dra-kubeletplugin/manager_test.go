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
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	resourceapi "k8s.io/api/resource/v1"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

// fakeDevDir creates a directory containing the given fake TPU device files.
func fakeDevDir(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func enumerate(t *testing.T, nodeName, tpuGen string, devNames ...string) AllocatableDevices {
	t.Helper()
	t.Setenv("NODE_NAME", nodeName)
	tm := &tpuManager{
		tpuGen:       tpuGen,
		DevDirectory: fakeDevDir(t, devNames...),
		tpuChipCount: len(devNames),
	}
	devs, err := tm.enumerateAllPossibleTpuDevices()
	if err != nil {
		t.Fatalf("enumerateAllPossibleTpuDevices: %v", err)
	}
	if len(devs) != len(devNames) {
		t.Fatalf("got %d devices, want %d", len(devs), len(devNames))
	}
	return devs
}

func TestDeviceUUIDsUniquePerChip(t *testing.T) {
	// Enumeration recognizes the accel<n> devices outside the fixed vfio path, so
	// the fake node exposes four accel-named chips.
	devs := enumerate(t, "node-a", "v4", "accel0", "accel1", "accel2", "accel3")
	seen := map[string]string{}
	for name, d := range devs {
		if !strings.HasPrefix(d.UUID, "tpu-") || len(d.UUID) != len("tpu-")+36 {
			t.Errorf("device %s: malformed uuid %q", name, d.UUID)
		}
		if prev, dup := seen[d.UUID]; dup {
			t.Errorf("devices %s and %s share uuid %s", prev, name, d.UUID)
		}
		seen[d.UUID] = name
	}
}

func TestDeviceUUIDsStableAcrossRestarts(t *testing.T) {
	names := []string{"accel0", "accel1", "accel2", "accel3"}
	first := enumerate(t, "node-a", "v4", names...)
	second := enumerate(t, "node-a", "v4", names...)
	for name, d := range first {
		if got := second[name].UUID; got != d.UUID {
			t.Errorf("device %s: uuid changed across enumerations: %s -> %s", name, d.UUID, got)
		}
	}
}

func TestDeviceUUIDsDifferAcrossNodes(t *testing.T) {
	names := []string{"accel0", "accel1"}
	a := enumerate(t, "node-a", "v4", names...)
	b := enumerate(t, "node-b", "v4", names...)
	for name, d := range a {
		if b[name].UUID == d.UUID {
			t.Errorf("device %s: same uuid %s on different nodes", name, d.UUID)
		}
	}
}

func TestHashDeterministic(t *testing.T) {
	if got1, got2 := hash("node-a"), hash("node-a"); got1 != got2 {
		t.Error("hash is not deterministic for the same input")
	}
	if hash("node-a") == hash("node-b") {
		t.Error("hash collided for distinct inputs")
	}
}

func TestGenerateUUIDsDeterministic(t *testing.T) {
	tm := &tpuManager{}
	a := tm.generateUUIDs("seed")
	b := tm.generateUUIDs("seed")
	if a != b {
		t.Errorf("generateUUIDs not deterministic: %q != %q", a, b)
	}
	if !strings.HasPrefix(a, "tpu-") {
		t.Errorf("expected tpu- prefix, got %q", a)
	}
	if tm.generateUUIDs("other") == a {
		t.Error("expected distinct seeds to produce distinct UUIDs")
	}
}

func TestGetDeviceTopologyOptional(t *testing.T) {
	with := (&AllocatableDevice{name: "d0", topology: "2x2"}).GetDevice()
	if _, ok := with.Attributes["topology"]; !ok {
		t.Error("expected topology attribute when topology is set")
	}

	without := (&AllocatableDevice{name: "d0"}).GetDevice()
	if _, ok := without.Attributes["topology"]; ok {
		t.Error("expected no topology attribute when topology is empty")
	}
	// Core attributes always present.
	for _, k := range []resourceapi.QualifiedName{"index", "uuid", "tpuGen", "brand", "accelerator", "chipCount"} {
		if _, ok := without.Attributes[k]; !ok {
			t.Errorf("missing expected attribute %q", k)
		}
	}
}

func TestDeviceNodeContainerEdits(t *testing.T) {
	node := func(p string) *cdispec.DeviceNode {
		return &cdispec.DeviceNode{Path: p, HostPath: p, Permissions: "mrw"}
	}
	tests := []struct {
		name   string
		tm     *tpuManager
		device *AllocatableDevice
		want   []*cdispec.DeviceNode
	}{
		{
			name:   "v4 accel device",
			tm:     &tpuManager{DevDirectory: "/dev"},
			device: &AllocatableDevice{name: "accel0"},
			want:   []*cdispec.DeviceNode{node("/dev/accel0")},
		},
		{
			name:   "v6e single-VF device includes vfio control node",
			tm:     &tpuManager{DevDirectory: devDirectoryVfio},
			device: &AllocatableDevice{name: "0"},
			want:   []*cdispec.DeviceNode{node("/dev/vfio/0"), node("/dev/vfio/vfio")},
		},
		{
			name: "tpu7x dual-VF chip mounts both VFIO groups and control node",
			tm:   &tpuManager{DevDirectory: devDirectoryVfio},
			device: &AllocatableDevice{
				name:        "0000-00-07",
				deviceFiles: []string{"12", "13"},
			},
			want: []*cdispec.DeviceNode{node("/dev/vfio/12"), node("/dev/vfio/13"), node("/dev/vfio/vfio")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.tm.DeviceNodeContainerEdits(tt.device)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("DeviceNodeContainerEdits(%q) = %+v, want %+v", tt.device.name, got, tt.want)
			}
		})
	}
}

func TestEnumerateAllPossibleTpuDevices(t *testing.T) {
	t.Run("fallback directory scan matches accel devices", func(t *testing.T) {
		dir := fakeDevDir(t, "accel0", "accel1", "not-a-device")
		tm := &tpuManager{DevDirectory: dir, tpuChipCount: 2, tpuGen: "v4"}

		devices, err := tm.enumerateAllPossibleTpuDevices()
		if err != nil {
			t.Fatalf("enumerateAllPossibleTpuDevices: %v", err)
		}
		if len(devices) != 2 {
			t.Errorf("expected 2 matched devices, got %d", len(devices))
		}
	})

	t.Run("probed multi-VF chips are used directly", func(t *testing.T) {
		t.Setenv("NODE_NAME", "tpu7x-node")
		tm := &tpuManager{
			DevDirectory: devDirectoryVfio,
			tpuGen:       "tpu7x",
			tpuChipCount: 2,
			probedChips: []tpuChip{
				{name: "0000-00-07", deviceFiles: []string{"12", "13"}},
				{name: "0000-00-08", deviceFiles: []string{"14", "15"}},
			},
			nodeLabels: map[string]string{
				AcceleratorLabel:      "tpu7x",
				AcceleratorCountLabel: "2",
				TopologyLabel:         "1x2x1",
			},
		}

		devices, err := tm.enumerateAllPossibleTpuDevices()
		if err != nil {
			t.Fatalf("enumerateAllPossibleTpuDevices: %v", err)
		}
		if len(devices) != 2 {
			t.Fatalf("got %d devices, want 2", len(devices))
		}
		if !slices.Equal(devices["0000-00-07"].files(), []string{"12", "13"}) {
			t.Errorf("chip 0000-00-07 files = %v, want [12 13]", devices["0000-00-07"].files())
		}
		if !slices.Equal(devices["0000-00-08"].files(), []string{"14", "15"}) {
			t.Errorf("chip 0000-00-08 files = %v, want [14 15]", devices["0000-00-08"].files())
		}
	})

	t.Run("count mismatch errors", func(t *testing.T) {
		dir := fakeDevDir(t, "accel0", "accel1")
		tmBad := &tpuManager{DevDirectory: dir, tpuChipCount: 3, tpuGen: "v4"}
		if _, err := tmBad.enumerateAllPossibleTpuDevices(); err == nil {
			t.Error("expected error when discovered count != expected chip count")
		}
	})
}
