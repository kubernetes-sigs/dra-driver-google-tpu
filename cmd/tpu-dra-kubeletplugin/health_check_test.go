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
	"testing"
)

func TestNewTPUHealthCheckerClonesDevices(t *testing.T) {
	src := AllocatableDevices{
		"dev0": &AllocatableDevice{
			UUID:        "dev0",
			deviceFiles: []string{"12", "13"},
			allocatable: true,
		},
	}
	hc := NewTPUHealthChecker(src, nil, "/dev", "tpu7x", nil)

	// Mutating the checker's copy (including deviceFiles) must not affect the source map.
	d := hc.devices["dev0"]
	d.allocatable = false
	d.deviceFiles[0] = "99"
	hc.devices["dev0"] = d

	if !src["dev0"].allocatable {
		t.Error("expected source device allocatable to be unchanged after mutating checker copy")
	}
	if src["dev0"].deviceFiles[0] != "12" {
		t.Errorf("expected source deviceFiles to be cloned, got %v", src["dev0"].deviceFiles)
	}
}

func TestDeviceExists(t *testing.T) {
	t.Run("single-file device", func(t *testing.T) {
		dir := fakeDevDir(t, "vfio0")
		src := AllocatableDevices{
			// Empty deviceFiles and name verify the fallback checks deviceId
			// rather than stat'ing dir itself.
			"vfio0":   &AllocatableDevice{UUID: "tpu-0", allocatable: true},
			"missing": &AllocatableDevice{UUID: "tpu-missing", allocatable: true},
		}
		hc := NewTPUHealthChecker(src, nil, dir, "v6e", nil)

		if !hc.deviceExists("vfio0") {
			t.Error("expected existing device to report present")
		}
		if hc.deviceExists("missing") {
			t.Error("expected missing device to report absent")
		}
	})

	t.Run("multi-VF device requires all backing files", func(t *testing.T) {
		dir := fakeDevDir(t, "12", "13")
		src := AllocatableDevices{
			"0000-00-07": &AllocatableDevice{
				UUID:        "tpu-0",
				name:        "0000-00-07",
				deviceFiles: []string{"12", "13"},
				allocatable: true,
			},
		}
		hc := NewTPUHealthChecker(src, nil, dir, "tpu7x", nil)

		if !hc.deviceExists("0000-00-07") {
			t.Fatal("expected dual-VF chip to be healthy when both VFIO files exist")
		}
		if err := os.Remove(filepath.Join(dir, "13")); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if hc.deviceExists("0000-00-07") {
			t.Error("expected dual-VF chip to report unhealthy when one of its VFIO files disappears")
		}
	})
}
