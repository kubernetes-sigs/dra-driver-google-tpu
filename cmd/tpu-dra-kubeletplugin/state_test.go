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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	"sigs.k8s.io/yaml"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

const foreignDriverName = "example.com/nic"

func tpuDeviceState(chipCount int, deviceNames ...string) *DeviceState {
	allocatable := AllocatableDevices{}
	for i, name := range deviceNames {
		allocatable[name] = &AllocatableDevice{
			UUID:        name,
			name:        name,
			index:       i,
			allocatable: true,
		}
	}
	return &DeviceState{
		cdi:         &CDIHandler{},
		allocatable: allocatable,
		tm: &tpuManager{
			DevDirectory: "/dev",
			tpuChipCount: chipCount,
		},
	}
}

func claimWithResults(results ...resourceapi.DeviceRequestAllocationResult) *resourceapi.ResourceClaim {
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "claim-uid"},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: results},
			},
		},
	}
}

func result(driver, pool, device, request string) resourceapi.DeviceRequestAllocationResult {
	return resourceapi.DeviceRequestAllocationResult{
		Driver:  driver,
		Pool:    pool,
		Device:  device,
		Request: request,
	}
}

// A ResourceClaim can be satisfied by more than one driver. The TPU plugin must
// apply its full-chip count, its allocatable lookup and its CDI edits to the
// results it owns, and leave the rest alone.
func TestPrepareDevicesIgnoresForeignAllocationResults(t *testing.T) {
	tests := []struct {
		name        string
		state       *DeviceState
		results     []resourceapi.DeviceRequestAllocationResult
		wantErr     bool
		wantDevices []string
	}{
		{
			name:  "all results owned by this driver",
			state: tpuDeviceState(2, "tpu0", "tpu1"),
			results: []resourceapi.DeviceRequestAllocationResult{
				result(DriverName, "tpu-pool", "tpu0", "tpus"),
				result(DriverName, "tpu-pool", "tpu1", "tpus"),
			},
			wantDevices: []string{"tpu0", "tpu1"},
		},
		{
			// Without the ownership filter the foreign entry pushes the result
			// count past tpuChipCount, so a complete TPU allocation is rejected
			// because the workload also asked for a NIC.
			name:  "full chip set alongside a device owned by another driver",
			state: tpuDeviceState(2, "tpu0", "tpu1"),
			results: []resourceapi.DeviceRequestAllocationResult{
				result(DriverName, "tpu-pool", "tpu0", "tpus"),
				result(DriverName, "tpu-pool", "tpu1", "tpus"),
				result(foreignDriverName, "nic-pool", "nic0", "nics"),
			},
			wantDevices: []string{"tpu0", "tpu1"},
		},
		{
			// Device names are only unique within a driver's pools. A foreign
			// device that happens to be called "tpu0" must not be resolved
			// against this driver's allocatable map or prepared as a TPU.
			name:  "another driver uses a device name that also exists here",
			state: tpuDeviceState(2, "tpu0", "tpu1"),
			results: []resourceapi.DeviceRequestAllocationResult{
				result(DriverName, "tpu-pool", "tpu0", "tpus"),
				result(DriverName, "tpu-pool", "tpu1", "tpus"),
				result(foreignDriverName, "nic-pool", "tpu0", "nics"),
			},
			wantDevices: []string{"tpu0", "tpu1"},
		},
		{
			// The partial-allocation error still has to fire. A foreign result
			// must not stand in for a missing TPU and make the count add up.
			name:  "partial TPU allocation padded by a foreign result",
			state: tpuDeviceState(2, "tpu0", "tpu1"),
			results: []resourceapi.DeviceRequestAllocationResult{
				result(DriverName, "tpu-pool", "tpu0", "tpus"),
				result(foreignDriverName, "nic-pool", "nic0", "nics"),
			},
			wantErr: true,
		},
		{
			name:  "only foreign results",
			state: tpuDeviceState(2, "tpu0", "tpu1"),
			results: []resourceapi.DeviceRequestAllocationResult{
				result(foreignDriverName, "nic-pool", "nic0", "nics"),
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prepared, err := tt.state.prepareDevices(claimWithResults(tt.results...))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("prepareDevices() = %d devices, want an error", len(prepared))
				}
				return
			}
			if err != nil {
				t.Fatalf("prepareDevices() error = %v, want nil", err)
			}
			if len(prepared) != len(tt.wantDevices) {
				t.Fatalf("prepareDevices() prepared %d devices, want %d", len(prepared), len(tt.wantDevices))
			}
			got := make(map[string]bool, len(prepared))
			for _, device := range prepared {
				got[device.DeviceName] = true
			}
			for _, want := range tt.wantDevices {
				if !got[want] {
					t.Errorf("prepareDevices() did not prepare %q; prepared %v", want, got)
				}
			}
		})
	}
}

func checkpointWithClaims(claimUIDs ...string) *Checkpoint {
	cp := newCheckpoint()
	for _, uid := range claimUIDs {
		cp.V1.PreparedClaims[uid] = PreparedDevices{}
	}
	return cp
}

func TestHasOtherPreparedClaims(t *testing.T) {
	for _, tc := range []struct {
		name       string
		checkpoint *Checkpoint
		claimUID   string
		want       bool
	}{
		{"nil checkpoint", nil, "claim-a", false},
		{"nil V1", &Checkpoint{}, "claim-a", false},
		{"empty checkpoint", checkpointWithClaims(), "claim-a", false},
		{
			// Unprepare removes the claim from the checkpoint only after teardown
			// succeeds, so the claim being unprepared is still present here.
			name:       "only the claim being unprepared",
			checkpoint: checkpointWithClaims("claim-a"),
			claimUID:   "claim-a",
			want:       false,
		},
		{
			name:       "one co-tenant",
			checkpoint: checkpointWithClaims("claim-a", "claim-b"),
			claimUID:   "claim-a",
			want:       true,
		},
		{
			name:       "several co-tenants",
			checkpoint: checkpointWithClaims("claim-a", "claim-b", "claim-c"),
			claimUID:   "claim-a",
			want:       true,
		},
		{
			name:       "claim not in checkpoint but others are",
			checkpoint: checkpointWithClaims("claim-b"),
			claimUID:   "claim-a",
			want:       true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasOtherPreparedClaims(tc.checkpoint, tc.claimUID); got != tc.want {
				t.Errorf("hasOtherPreparedClaims(%v) = %v, want %v", tc.claimUID, got, tc.want)
			}
		})
	}
}

// TestUnprepareDevicesLogTeardown covers the behavior change that makes sharing
// safe: the libtpu log directory is a single host path shared by every claim on
// the node and tailed by the log collector sidecar, so one claim exiting must
// not delete a co-tenant's live logs.
func TestUnprepareDevicesLogTeardown(t *testing.T) {
	for _, tc := range []struct {
		name       string
		policy     consumableSharesPolicy
		checkpoint *Checkpoint
		wantKept   bool
	}{
		{
			// Without sharing a claim holds the node exclusively, so the
			// unconditional teardown that predates this feature is correct and
			// must be preserved.
			name:       "sharing disabled wipes even with other claims checkpointed",
			policy:     consumableSharesPolicy{},
			checkpoint: checkpointWithClaims("claim-a", "claim-b"),
			wantKept:   false,
		},
		{
			name:       "sharing enabled keeps logs while a co-tenant holds the chips",
			policy:     consumableSharesPolicy{enabled: true, shares: 4},
			checkpoint: checkpointWithClaims("claim-a", "claim-b"),
			wantKept:   true,
		},
		{
			name:       "sharing enabled wipes when the last claim leaves",
			policy:     consumableSharesPolicy{enabled: true, shares: 4},
			checkpoint: checkpointWithClaims("claim-a"),
			wantKept:   false,
		},
		{
			name:       "unlimited sharing keeps logs while a co-tenant holds the chips",
			policy:     consumableSharesPolicy{enabled: true, unlimited: true},
			checkpoint: checkpointWithClaims("claim-a", "claim-b"),
			wantKept:   true,
		},
		{
			name:       "unlimited sharing wipes when the last claim leaves",
			policy:     consumableSharesPolicy{enabled: true, unlimited: true},
			checkpoint: checkpointWithClaims("claim-a"),
			wantKept:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logDir := t.TempDir()
			marker := filepath.Join(logDir, "tpu_driver.INFO")
			if err := os.WriteFile(marker, []byte("live log from a co-tenant"), 0o600); err != nil {
				t.Fatalf("seeding log dir: %v", err)
			}

			state := &DeviceState{sharesPolicy: tc.policy, tpuLogDir: logDir}
			if err := state.unprepareDevices("claim-a", tc.checkpoint); err != nil {
				t.Fatalf("unprepareDevices: %v", err)
			}

			_, err := os.Stat(marker)
			switch {
			case tc.wantKept && os.IsNotExist(err):
				t.Error("log file was deleted while another claim still held the chips")
			case tc.wantKept && err != nil:
				t.Errorf("unexpected error stating log file: %v", err)
			case !tc.wantKept && err == nil:
				t.Error("log file should have been removed once no other claim held the chips")
			case !tc.wantKept && !os.IsNotExist(err):
				t.Errorf("unexpected error stating log file: %v", err)
			}
		})
	}
}

// TestUnprepareDevicesOnMultiHostNode pins the interaction between the
// multi-host guard and teardown. resolveConsumableShares returns a disabled
// policy for a multi-host node, so such a node keeps the unconditional wipe
// even when the operator asked for sharing.
func TestUnprepareDevicesOnMultiHostNode(t *testing.T) {
	withConsumableSharesGate(t, true)

	multiHostLabels := map[string]string{
		AcceleratorLabel:      "tpu-v4-podslice",
		TopologyLabel:         "4x4x4",
		AcceleratorCountLabel: "4",
	}
	policy := resolveConsumableShares("4", multiHostLabels)
	if policy.enabled {
		t.Fatal("a multi-host node must not resolve to an enabled sharing policy")
	}

	logDir := t.TempDir()
	marker := filepath.Join(logDir, "tpu_driver.INFO")
	if err := os.WriteFile(marker, []byte("log"), 0o600); err != nil {
		t.Fatalf("seeding log dir: %v", err)
	}

	state := &DeviceState{sharesPolicy: policy, tpuLogDir: logDir}
	if err := state.unprepareDevices("claim-a", checkpointWithClaims("claim-a", "claim-b")); err != nil {
		t.Fatalf("unprepareDevices: %v", err)
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("a multi-host node should keep the pre-feature teardown behavior and wipe the log dir")
	}
}

func claimSpecPath(cdiDir, claimUID string) string {
	specName := cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, claimUID)
	return filepath.Join(cdiDir, specName+".yaml")
}

func newTestDeviceStateWithDirs(t *testing.T, pluginDir, cdiDir string, chipCount int, deviceNames ...string) *DeviceState {
	t.Helper()
	state := tpuDeviceState(chipCount, deviceNames...)

	cdi, err := NewCDIHandler(&Config{flags: &Flags{cdiRoot: cdiDir}})
	if err != nil {
		t.Fatalf("NewCDIHandler: %v", err)
	}
	state.cdi = cdi

	cpm, err := checkpointmanager.NewCheckpointManager(pluginDir)
	if err != nil {
		t.Fatalf("NewCheckpointManager: %v", err)
	}
	state.checkpointManager = cpm

	checkpoints, err := cpm.ListCheckpoints()
	if err != nil {
		t.Fatalf("ListCheckpoints: %v", err)
	}
	if !slices.Contains(checkpoints, DriverPluginCheckpointFile) {
		if err := cpm.CreateCheckpoint(DriverPluginCheckpointFile, newCheckpoint()); err != nil {
			t.Fatalf("CreateCheckpoint: %v", err)
		}
	}

	return state
}

func assertDevicesEqual(t *testing.T, a, b []kubeletplugin.Device) {
	t.Helper()
	if len(a) != len(b) {
		t.Fatalf("device count mismatch: got %d, want %d", len(a), len(b))
	}
	for i := range a {
		if !slices.Equal(a[i].Requests, b[i].Requests) {
			t.Errorf("device[%d] requests = %v, want %v", i, a[i].Requests, b[i].Requests)
		}
		if a[i].DeviceName != b[i].DeviceName {
			t.Errorf("device[%d] name = %q, want %q", i, a[i].DeviceName, b[i].DeviceName)
		}
		if a[i].PoolName != b[i].PoolName {
			t.Errorf("device[%d] pool = %q, want %q", i, a[i].PoolName, b[i].PoolName)
		}
		if !slices.Equal(a[i].CDIDeviceIDs, b[i].CDIDeviceIDs) {
			t.Errorf("device[%d] CDI IDs = %v, want %v", i, a[i].CDIDeviceIDs, b[i].CDIDeviceIDs)
		}
	}
}

func assertClaimSpecResolvesPreparedDevices(t *testing.T, cdiDir string, claimUID string, prepared []kubeletplugin.Device) {
	t.Helper()
	specPath := claimSpecPath(cdiDir, claimUID)
	specBytes, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", specPath, err)
	}

	var spec cdispec.Spec
	if err := yaml.Unmarshal(specBytes, &spec); err != nil {
		t.Fatalf("Unmarshal CDI spec: %v", err)
	}
	if spec.Kind != cdiKind {
		t.Errorf("spec.Kind = %q, want %q", spec.Kind, cdiKind)
	}

	specDevices := make(map[string]cdispec.Device)
	for _, dev := range spec.Devices {
		specDevices[dev.Name] = dev
	}

	for _, dev := range prepared {
		expectedCDIName := fmt.Sprintf("%s-%s", claimUID, dev.DeviceName)
		if _, ok := specDevices[expectedCDIName]; !ok {
			t.Errorf("expected CDI device %q not found in CDI spec %s", expectedCDIName, specPath)
		}
	}
}

func TestPrepareRestoredClaimRecreatesMissingClaimSpec(t *testing.T) {
	pluginDir := t.TempDir()
	cdiDir := t.TempDir()
	state := newTestDeviceStateWithDirs(t, pluginDir, cdiDir, 2, "tpu0", "tpu1")

	claim := claimWithResults(
		result(DriverName, "tpu-pool", "tpu0", "tpus"),
		result(DriverName, "tpu-pool", "tpu1", "tpus"),
	)

	prepared, err := state.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(prepared) != 2 {
		t.Fatalf("prepared %d devices, want 2", len(prepared))
	}
	assertClaimSpecResolvesPreparedDevices(t, cdiDir, string(claim.UID), prepared)

	// Simulate node reboot or transient directory wipe by removing the CDI spec file.
	specPath := claimSpecPath(cdiDir, string(claim.UID))
	if err := os.Remove(specPath); err != nil {
		t.Fatalf("Remove(%s): %v", specPath, err)
	}

	// Create a new DeviceState instance sharing the checkpoint directory to simulate plugin restart.
	restartedState := newTestDeviceStateWithDirs(t, pluginDir, cdiDir, 2, "tpu0", "tpu1")
	restored, err := restartedState.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatalf("Prepare on restarted state: %v", err)
	}

	assertDevicesEqual(t, prepared, restored)
	assertClaimSpecResolvesPreparedDevices(t, cdiDir, string(claim.UID), restored)
}

// The share ID is part of what identifies one allocation of a shared chip. It has
// to survive a first Prepare and a restore from the checkpoint, and has to stay
// unset for a chip that is not shared.
func TestPrepareReturnsShareID(t *testing.T) {
	pluginDir := t.TempDir()
	cdiDir := t.TempDir()

	shared := result(DriverName, "tpu-pool", "tpu0", "tpus")
	shared.ShareID = new(types.UID("share-0"))
	claim := claimWithResults(shared, result(DriverName, "tpu-pool", "tpu1", "tpus"))

	for _, step := range []string{"first prepare", "restored from checkpoint"} {
		state := newTestDeviceStateWithDirs(t, pluginDir, cdiDir, 2, "tpu0", "tpu1")
		prepared, err := state.Prepare(context.Background(), claim)
		if err != nil {
			t.Fatalf("%s: Prepare: %v", step, err)
		}
		if len(prepared) != 2 {
			t.Fatalf("%s: prepared %d devices, want 2", step, len(prepared))
		}
		if got := prepared[0].ShareID; got == nil {
			t.Errorf("%s: shared chip has no ShareID, want share-0", step)
		} else if *got != "share-0" {
			t.Errorf("%s: shared chip ShareID = %q, want share-0", step, *got)
		}
		if got := prepared[1].ShareID; got != nil {
			t.Errorf("%s: unshared chip ShareID = %q, want nil", step, *got)
		}
	}
}

func TestPrepareRestoredClaimIsIdempotentWhenClaimSpecExists(t *testing.T) {
	pluginDir := t.TempDir()
	cdiDir := t.TempDir()
	state := newTestDeviceStateWithDirs(t, pluginDir, cdiDir, 2, "tpu0", "tpu1")

	claim := claimWithResults(
		result(DriverName, "tpu-pool", "tpu0", "tpus"),
		result(DriverName, "tpu-pool", "tpu1", "tpus"),
	)

	prepared, err := state.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(prepared) != 2 {
		t.Fatalf("prepared %d devices, want 2", len(prepared))
	}
	assertClaimSpecResolvesPreparedDevices(t, cdiDir, string(claim.UID), prepared)

	// Re-prepare when the CDI spec file already exists.
	restartedState := newTestDeviceStateWithDirs(t, pluginDir, cdiDir, 2, "tpu0", "tpu1")
	restored, err := restartedState.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatalf("Prepare idempotent call: %v", err)
	}

	assertDevicesEqual(t, prepared, restored)
	assertClaimSpecResolvesPreparedDevices(t, cdiDir, string(claim.UID), restored)
}

func TestPrepareRestoredClaimFailsWhenClaimSpecCannotBeRecreated(t *testing.T) {
	pluginDir := t.TempDir()
	cdiDir := t.TempDir()
	state := newTestDeviceStateWithDirs(t, pluginDir, cdiDir, 2, "tpu0", "tpu1")

	claim := claimWithResults(
		result(DriverName, "tpu-pool", "tpu0", "tpus"),
		result(DriverName, "tpu-pool", "tpu1", "tpus"),
	)

	_, err := state.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	specPath := claimSpecPath(cdiDir, string(claim.UID))
	if err := os.Remove(specPath); err != nil {
		t.Fatalf("Remove(%s): %v", specPath, err)
	}

	// Create a directory at the spec file path so that recreating the spec file fails.
	if err := os.Mkdir(specPath, 0750); err != nil {
		t.Fatalf("Mkdir(%s): %v", specPath, err)
	}

	restartedState := newTestDeviceStateWithDirs(t, pluginDir, cdiDir, 2, "tpu0", "tpu1")
	restored, err := restartedState.Prepare(context.Background(), claim)
	if err == nil {
		t.Fatal("expected Prepare to fail when CDI spec cannot be recreated, got nil error")
	}
	if !strings.Contains(err.Error(), "unable to recreate CDI spec file for claim") {
		t.Errorf("error %q does not contain expected substring", err.Error())
	}
	if restored != nil {
		t.Errorf("expected nil restored devices, got %v", restored)
	}
}

// newDeviceStateFixture builds a devDir with two accel-style character device
// files and a Config whose DriverPluginPath exists, so NewDeviceState can
// enumerate exactly two chips and run its checkpoint manager.
func newDeviceStateFixture(t *testing.T) (*Config, map[string]string, string) {
	t.Helper()
	devDir := t.TempDir()
	for _, name := range []string{"accel0", "accel1"} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte{}, 0600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	config := &Config{flags: &Flags{
		cdiRoot:                     t.TempDir(),
		kubeletPluginsDirectoryPath: t.TempDir(),
	}}
	if err := os.MkdirAll(config.DriverPluginPath(), 0750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	labels := map[string]string{
		AcceleratorLabel:      "tpu-v6e-slice",
		AcceleratorCountLabel: "2",
		TopologyLabel:         "2x2",
	}
	return config, labels, devDir
}

func TestNewDeviceState(t *testing.T) {
	config, labels, devDir := newDeviceStateFixture(t)

	state, err := NewDeviceState(config, labels, devDir, make(chan interface{}, 1), consumableSharesPolicy{})
	if err != nil {
		t.Fatalf("NewDeviceState: %v", err)
	}
	if len(state.allocatable) != 2 {
		t.Errorf("allocatable devices = %d, want 2", len(state.allocatable))
	}

	// A checkpoint should now exist and be listable.
	cps, err := state.checkpointManager.ListCheckpoints()
	if err != nil {
		t.Fatalf("ListCheckpoints: %v", err)
	}
	found := false
	for _, c := range cps {
		if c == DriverPluginCheckpointFile {
			found = true
		}
	}
	if !found {
		t.Errorf("expected %s checkpoint to be created", DriverPluginCheckpointFile)
	}
}

// When a checkpoint already exists, NewDeviceState must reuse it and leave the
// stored PreparedClaims intact rather than overwriting with a fresh checkpoint.
func TestNewDeviceStateReusesExistingCheckpoint(t *testing.T) {
	config, labels, devDir := newDeviceStateFixture(t)

	// First call creates the checkpoint.
	state, err := NewDeviceState(config, labels, devDir, make(chan interface{}, 1), consumableSharesPolicy{})
	if err != nil {
		t.Fatalf("NewDeviceState (first): %v", err)
	}

	// Seed a prepared claim into the existing checkpoint.
	checkpoint := newCheckpoint()
	checkpoint.V1.PreparedClaims["claim-uid"] = PreparedDevices{}
	if err := state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}

	// Second call must take the reuse branch, not clobber the checkpoint.
	if _, err = NewDeviceState(config, labels, devDir, make(chan interface{}, 1), consumableSharesPolicy{}); err != nil {
		t.Fatalf("NewDeviceState (reuse): %v", err)
	}

	got := newCheckpoint()
	if err := state.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, got); err != nil {
		t.Fatalf("GetCheckpoint: %v", err)
	}
	if _, ok := got.V1.PreparedClaims["claim-uid"]; !ok {
		t.Errorf("reuse path overwrote checkpoint; seeded claim missing, got %v", got.V1.PreparedClaims)
	}
}

func TestUpdateHealth(t *testing.T) {
	tests := []struct {
		name        string
		device      string
		newHealth   bool // tpu0 starts allocatable (healthy)
		wantErr     bool
		wantSignal  bool
		wantHealthy bool
	}{
		{name: "unknown device errors", device: "missing", newHealth: false, wantErr: true},
		{name: "health unchanged sends no signal", device: "tpu0", newHealth: true, wantSignal: false, wantHealthy: true},
		{name: "health change updates state and signals", device: "tpu0", newHealth: false, wantSignal: true, wantHealthy: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tpuDeviceState(1, "tpu0")
			s.publishchan = make(chan interface{}, 1)

			err := s.UpdateHealth(tt.device, tt.newHealth)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("UpdateHealth(%q) expected error, got nil", tt.device)
				}
				return
			}
			if err != nil {
				t.Fatalf("UpdateHealth: %v", err)
			}
			if s.allocatable[tt.device].allocatable != tt.wantHealthy {
				t.Errorf("device healthy = %v, want %v", s.allocatable[tt.device].allocatable, tt.wantHealthy)
			}
			var gotSignal bool
			select {
			case <-s.publishchan:
				gotSignal = true
			default:
			}
			if gotSignal != tt.wantSignal {
				t.Errorf("publish signal = %v, want %v", gotSignal, tt.wantSignal)
			}
		})
	}
}
