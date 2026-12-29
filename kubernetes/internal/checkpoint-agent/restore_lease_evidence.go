// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package checkpointagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// MeasuredDMIdentity reads the kernel DM UUID for a device major/minor pair.
// It intentionally does not infer ownership from a device name or checkpoint
// slot; the lease is bound separately to the measured snapshot key.
func MeasuredDMIdentity(ctx context.Context, major, minor uint32, _ string) (RestoreDeviceIdentity, error) {
	if err := contextError(ctx); err != nil {
		return RestoreDeviceIdentity{}, err
	}
	raw, err := os.ReadFile(filepath.Join("/sys/dev/block", fmt.Sprintf("%d:%d", major, minor), "dm", "uuid"))
	if err != nil {
		return RestoreDeviceIdentity{}, fmt.Errorf("read dm_uuid: %w", err)
	}
	dmUUID := strings.TrimSpace(string(raw))
	if dmUUID == "" {
		return RestoreDeviceIdentity{}, fmt.Errorf("dm_uuid is empty")
	}
	return RestoreDeviceIdentity{DMUUID: dmUUID}, nil
}

// RestoreLeaseEvidenceWriter records the node-measured relationship between a
// checkpoint disk, its exact containerd snapshot key, and the durable lease
// created for that key. The writer is deliberately invoked by the agent after
// the runtime checkpoint succeeds; callers cannot provide a manifest-side map.
type RestoreLeaseEvidenceWriter struct {
	StateRoot      string
	LeaseRoot      string
	DeviceIdentity DeviceIdentityReader
	SnapshotKey    SnapshotKeyReader
	BindLease      func(context.Context, string, string) (string, error)
	Runtime        *ContainerdSnapshotLeaseBinder
}

// Prepare measures every checkpoint drive and atomically writes one lease ID
// file per snapshot UID and DM UUID. Existing evidence for the same snapshot
// is accepted only when it is identical.
func (w RestoreLeaseEvidenceWriter) Prepare(ctx context.Context, checkpointDir, snapshotUID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if strings.TrimSpace(checkpointDir) == "" || strings.TrimSpace(snapshotUID) == "" || !restoreIDRE.MatchString(snapshotUID) {
		return capabilityError("restore lease evidence input is invalid")
	}
	if strings.TrimSpace(w.StateRoot) == "" || strings.TrimSpace(w.LeaseRoot) == "" {
		return capabilityError("restore lease evidence roots are unavailable")
	}
	bindLease := w.BindLease
	if w.Runtime != nil {
		bindLease = w.Runtime.Ensure
	}
	if w.DeviceIdentity == nil || w.SnapshotKey == nil || bindLease == nil {
		return capabilityError("restore lease evidence readers are unavailable")
	}
	dump, err := loadRestoreConfigDump(filepath.Join(checkpointDir, "config.dump"))
	if err != nil {
		return err
	}
	statePath := filepath.Join(w.StateRoot, dump.Source.SandboxID, "persist.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		return capabilityError("read persist.json: %v", err)
	}
	var state restorePersistState
	if err := json.Unmarshal(raw, &state); err != nil {
		return capabilityError("decode persist.json: %v", err)
	}
	if state.SandboxContainer != dump.Source.SandboxID || len(state.Devices) != len(dump.BlockDrives) {
		return capabilityError("persist.json and config.dump device identity does not match")
	}
	snapshotRoot := filepath.Join(w.LeaseRoot, snapshotUID)
	if err := os.MkdirAll(snapshotRoot, 0o750); err != nil {
		return capabilityError("create lease evidence root: %v", err)
	}
	seenDM := map[string]bool{}
	seenKeys := map[string]bool{}
	seenLeases := map[string]bool{}
	for _, drive := range dump.BlockDrives {
		index, err := driveIndex(drive.Slot)
		if err != nil {
			return capabilityError("invalid checkpoint drive slot %q", drive.Slot)
		}
		var device *restorePersistDevice
		for i := range state.Devices {
			if state.Devices[i].BlockDrive.Index == index {
				device = &state.Devices[i]
				break
			}
		}
		if device == nil {
			return capabilityError("persist.json is missing device slot %q", drive.Slot)
		}
		identity, err := w.DeviceIdentity(ctx, device.Major, device.Minor, device.BlockDrive.File)
		if err != nil || !restoreIDRE.MatchString(strings.TrimSpace(identity.DMUUID)) {
			return capabilityError("device %d:%d dm_uuid evidence is unavailable: %v", device.Major, device.Minor, err)
		}
		key, err := w.SnapshotKey(ctx, drive.GuestID)
		if err != nil || !restoreIDRE.MatchString(strings.TrimSpace(key)) {
			return capabilityError("source %s snapshot key evidence is unavailable: %v", drive.GuestID, err)
		}
		lease, err := bindLease(ctx, snapshotUID, key)
		if err != nil || !restoreIDRE.MatchString(strings.TrimSpace(lease)) {
			return capabilityError("source %s snapshot lease evidence is unavailable: %v", drive.GuestID, err)
		}
		dmUUID := strings.TrimSpace(identity.DMUUID)
		key, lease = strings.TrimSpace(key), strings.TrimSpace(lease)
		if seenDM[dmUUID] || seenKeys[key] || seenLeases[lease] {
			return capabilityError("checkpoint device, snapshot key, or lease evidence is duplicated")
		}
		seenDM[dmUUID], seenKeys[key], seenLeases[lease] = true, true, true
		if err := writeLeaseEvidence(snapshotRoot, dmUUID, lease); err != nil {
			return err
		}
	}
	return nil
}

func driveIndex(slot string) (int, error) {
	if !strings.HasPrefix(slot, "drive_") {
		return 0, fmt.Errorf("invalid slot")
	}
	index, err := strconv.Atoi(strings.TrimPrefix(slot, "drive_"))
	if err != nil || index < 0 || index > 7 {
		return 0, fmt.Errorf("invalid slot")
	}
	return index, nil
}

// VerifyPublishedLeaseEvidence proves that the source publisher recorded a
// containerd content lease for one checkpoint disk under a shared, verified
// root. It never contacts the source node's local containerd, so a warm target
// on another node can validate source disk ownership from the sealed evidence.
func VerifyPublishedLeaseEvidence(root, snapshotUID, dmUUID, leaseID string) error {
	if strings.TrimSpace(root) != root || !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return errors.New("shared lease evidence root is unavailable")
	}
	for _, value := range []string{snapshotUID, dmUUID, leaseID} {
		if !restoreIDRE.MatchString(value) {
			return errors.New("shared lease evidence identity is invalid")
		}
	}
	dir := filepath.Join(root, snapshotUID)
	if err := validateRealDirectoryAncestors(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, dmUUID)
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect shared lease evidence: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return errors.New("shared lease evidence is not a regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read shared lease evidence: %w", err)
	}
	if strings.TrimSpace(string(raw)) != leaseID {
		return errors.New("shared lease evidence differs from the sealed manifest")
	}
	return nil
}

func writeLeaseEvidence(root, dmUUID, leaseID string) error {
	path := filepath.Join(root, dmUUID)
	if filepath.Base(path) != dmUUID || !restoreIDRE.MatchString(dmUUID) {
		return capabilityError("invalid dm_uuid evidence")
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return capabilityError("lease evidence path is not a regular file")
		}
		existing, readErr := os.ReadFile(path)
		if readErr != nil || strings.TrimSpace(string(existing)) != leaseID {
			return capabilityError("lease evidence changed for dm_uuid %q", dmUUID)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return capabilityError("inspect lease evidence: %v", err)
	}
	tmp, err := os.CreateTemp(root, ".lease-*")
	if err != nil {
		return capabilityError("create lease evidence: %v", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o640); err != nil {
		_ = tmp.Close()
		return capabilityError("chmod lease evidence: %v", err)
	}
	if _, err := tmp.WriteString(leaseID + "\n"); err != nil {
		_ = tmp.Close()
		return capabilityError("write lease evidence: %v", err)
	}
	if err := tmp.Close(); err != nil {
		return capabilityError("close lease evidence: %v", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		if existing, readErr := os.ReadFile(path); readErr == nil && strings.TrimSpace(string(existing)) == leaseID {
			return nil
		}
		return capabilityError("publish lease evidence: %v", err)
	}
	return nil
}
