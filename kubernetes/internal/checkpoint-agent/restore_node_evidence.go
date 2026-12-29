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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	corev1 "k8s.io/api/core/v1"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// RestoreDeviceIdentity is node-owned identity for one source block device.
// DMUUID identifies the device-mapper device; LeaseID identifies the durable
// ownership lease. Neither value may be derived from a checkpoint filename.
type RestoreDeviceIdentity struct {
	DMUUID  string
	LeaseID string
}

// RestoreCapabilityError means that the node cannot safely produce a trusted
// restore manifest. Callers should classify it as CAPABILITY_NOT_SUPPORTED,
// because retrying the same checkpoint does not create the missing evidence.
type RestoreCapabilityError struct {
	Message string
}

func (e *RestoreCapabilityError) Error() string { return e.Message }

func capabilityError(format string, args ...any) error {
	return &RestoreCapabilityError{Message: fmt.Sprintf(format, args...)}
}

// DeviceIdentityReader measures device ownership from the node. The path is
// the device path recorded by Kata, while major/minor are the kernel identity.
type DeviceIdentityReader func(context.Context, uint32, uint32, string) (RestoreDeviceIdentity, error)

// SnapshotKeyReader reads the source container's actual snapshot key. A
// Firecracker drive slot is not a containerd snapshot identifier.
type SnapshotKeyReader func(context.Context, string) (string, error)

// SnapshotLeaseReader verifies and returns the lease protecting one source
// snapshot key. The lease must reference the exact key in the configured
// containerd namespace; a lease ID alone is not evidence.
type SnapshotLeaseReader func(context.Context, string, string) (string, error)

// NodeRestoreManifestInputProvider derives restore manifest inputs from the
// checkpoint emitted by Kata and the node-local persist.json. It never trusts
// a user supplied evidence file and fails closed when device ownership or
// runtime assets cannot be measured.
type NodeRestoreManifestInputProvider struct {
	KataStateRoot       string
	LogicalTemplate     string
	ProfileID           string
	CPUProfile          string
	Architecture        string
	FirecrackerPath     string
	JailerPath          string
	KernelPath          string
	RootfsPath          string
	ShimPath            string
	AgentPath           string
	DMLeaseRoot         string
	DeviceIdentity      DeviceIdentityReader
	SnapshotKey         SnapshotKeyReader
	SnapshotLease       SnapshotLeaseReader
	ContainerdSocket    string
	ContainerdNamespace string
}

type restorePersistState struct {
	Devices          []restorePersistDevice `json:"Devices"`
	SandboxContainer string                 `json:"SandboxContainer"`
	CPUTemplate      string                 `json:"CPUTemplate"`
	CPUProfile       string                 `json:"CPUProfile"`
	Config           struct {
		HypervisorType   string                   `json:"HypervisorType"`
		HypervisorConfig restorePersistHypervisor `json:"HypervisorConfig"`
	} `json:"Config"`
}

type restorePersistDevice struct {
	BlockDrive struct {
		File  string `json:"File"`
		ID    string `json:"ID"`
		Index int    `json:"Index"`
	} `json:"BlockDrive"`
	Index uint32 `json:"Index"`
	Major uint32 `json:"Major"`
	Minor uint32 `json:"Minor"`
}

type restorePersistHypervisor struct {
	KernelPath       string `json:"KernelPath"`
	ImagePath        string `json:"ImagePath"`
	CPUTemplate      string `json:"CPUTemplate"`
	HypervisorPath   string `json:"HypervisorPath"`
	JailerPath       string `json:"JailerPath"`
	MemorySize       uint64 `json:"MemorySize"`
	DefaultMaxVCPUs  uint32 `json:"DefaultMaxVCPUs"`
	InitrdPath       string `json:"InitrdPath"`
	SharedFS         string `json:"SharedFS"`
	VsockFSDaemon    string `json:"VsockFSDaemon"`
	VirtioFSDaemon   string `json:"VirtioFSDaemon"`
	BootFromTemplate bool   `json:"BootFromTemplate"`
	BootToBeTemplate bool   `json:"BootToBeTemplate"`
}

// Provide measures the checkpoint and source runtime into a manifest input.
func (p NodeRestoreManifestInputProvider) Provide(ctx context.Context, checkpointDir string, snapshot *sandboxv1alpha1.SandboxSnapshot, pod *corev1.Pod, fp *sandboxv1alpha1.RuntimeFingerprint) (RestoreManifestInput, error) {
	if err := contextError(ctx); err != nil {
		return RestoreManifestInput{}, err
	}
	if err := regularFile(filepath.Join(checkpointDir, "memory")); err != nil {
		return RestoreManifestInput{}, fmt.Errorf("checkpoint memory: %w", err)
	}
	if err := regularFile(filepath.Join(checkpointDir, "state")); err != nil {
		return RestoreManifestInput{}, fmt.Errorf("checkpoint state: %w", err)
	}
	configPath := filepath.Join(checkpointDir, "config.dump")
	source, err := LoadRestoreSourceFromConfigDump(configPath)
	if err != nil {
		return RestoreManifestInput{}, err
	}
	stateRoot := strings.TrimSpace(p.KataStateRoot)
	if stateRoot == "" {
		stateRoot = strings.TrimSpace(os.Getenv("KATA_STATE_DIR"))
	}
	if stateRoot == "" {
		stateRoot = "/run/vc/sbs"
	}
	if !filepath.IsAbs(stateRoot) || !artifactKeyPattern.MatchString(source.SandboxID) {
		return RestoreManifestInput{}, capabilityError("Kata state root or sandbox identity is invalid")
	}
	statePath := filepath.Join(stateRoot, source.SandboxID, "persist.json")
	if err := rejectSourceSymlinks(statePath); err != nil {
		return RestoreManifestInput{}, capabilityError("read persist.json: %v", err)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		return RestoreManifestInput{}, capabilityError("read persist.json: %v", err)
	}
	var state restorePersistState
	if err := json.Unmarshal(raw, &state); err != nil {
		return RestoreManifestInput{}, capabilityError("decode persist.json: %v", err)
	}
	hv := state.Config.HypervisorConfig
	if state.SandboxContainer != source.SandboxID || strings.ToLower(state.Config.HypervisorType) != "firecracker" {
		return RestoreManifestInput{}, capabilityError("persist.json does not identify the claimed Firecracker sandbox")
	}
	if hv.SharedFS != "" || hv.VsockFSDaemon != "" || hv.VirtioFSDaemon != "" || hv.InitrdPath != "" || hv.BootFromTemplate || hv.BootToBeTemplate {
		return RestoreManifestInput{}, capabilityError("source VM uses shared filesystem or template boot mode")
	}
	if hv.MemorySize == 0 || hv.DefaultMaxVCPUs == 0 {
		return RestoreManifestInput{}, capabilityError("persist.json is missing positive VM resources")
	}
	if len(state.Devices) != 2 {
		return RestoreManifestInput{}, capabilityError("persist.json must contain exactly two block devices")
	}

	devices := make(map[string]restorePersistDevice, len(state.Devices))
	for _, device := range state.Devices {
		if device.Major == 0 || device.Minor == 0 || device.BlockDrive.Index < 0 || device.BlockDrive.File == "" {
			return RestoreManifestInput{}, capabilityError("persist.json contains incomplete device identity")
		}
		slot := fmt.Sprintf("drive_%d", device.BlockDrive.Index)
		if _, exists := devices[slot]; exists {
			return RestoreManifestInput{}, capabilityError("persist.json contains duplicate device index %d", device.BlockDrive.Index)
		}
		devices[slot] = device
	}

	dump, err := loadRestoreConfigDump(configPath)
	if err != nil {
		return RestoreManifestInput{}, err
	}
	if len(dump.BlockDrives) != 2 {
		return RestoreManifestInput{}, capabilityError("config.dump must contain exactly two block drives")
	}
	disks := make([]RestoreDisk, 0, 2)
	for _, drive := range dump.BlockDrives {
		device, ok := devices[drive.Slot]
		if !ok {
			return RestoreManifestInput{}, capabilityError("persist.json is missing device slot %q", drive.Slot)
		}
		role := "workload"
		if drive.GuestID == source.Infra.GuestID {
			role = "infra"
		} else if drive.GuestID != source.Workload.GuestID {
			return RestoreManifestInput{}, capabilityError("config.dump drive owner %q is not a source guest", drive.GuestID)
		}
		identityReader := p.DeviceIdentity
		if identityReader == nil {
			if snapshot == nil || !restoreIDRE.MatchString(string(snapshot.UID)) {
				return RestoreManifestInput{}, capabilityError("snapshot UID is required for device lease evidence")
			}
			leaseRoot := strings.TrimSpace(p.DMLeaseRoot)
			if leaseRoot == "" {
				leaseRoot = strings.TrimSpace(os.Getenv("DM_LEASE_ROOT"))
			}
			if !filepath.IsAbs(leaseRoot) {
				return RestoreManifestInput{}, capabilityError("absolute lease evidence root is required")
			}
			identityReader = defaultRestoreDeviceIdentity(filepath.Join(leaseRoot, string(snapshot.UID)))
		}
		identity, err := identityReader(ctx, device.Major, device.Minor, device.BlockDrive.File)
		if err != nil {
			return RestoreManifestInput{}, capabilityError("device %d:%d identity: %v", device.Major, device.Minor, err)
		}
		if strings.TrimSpace(identity.DMUUID) == "" {
			return RestoreManifestInput{}, capabilityError("device %d:%d dm_uuid evidence is empty", device.Major, device.Minor)
		}
		if strings.TrimSpace(identity.LeaseID) == "" {
			return RestoreManifestInput{}, capabilityError("device %d:%d lease_id evidence is empty", device.Major, device.Minor)
		}
		namespace, snapshotter := p.ContainerdNamespace, "devmapper"
		if fp != nil {
			if namespace == "" {
				namespace = fp.ContainerdNamespace
			}
			if fp.RuntimeSnapshotter != "" {
				snapshotter = fp.RuntimeSnapshotter
			}
		}
		keyReader := p.SnapshotKey
		if keyReader == nil {
			reader := ContainerdSnapshotKeyReader{Address: p.ContainerdSocket, Namespace: namespace, Snapshotter: snapshotter}
			keyReader = reader.Read
		}
		snapshotKey, keyErr := keyReader(ctx, drive.GuestID)
		if keyErr != nil || !restoreIDRE.MatchString(snapshotKey) {
			return RestoreManifestInput{}, capabilityError("source %s snapshot key evidence is unavailable: %v", drive.GuestID, keyErr)
		}
		if snapshot == nil || !restoreIDRE.MatchString(string(snapshot.UID)) {
			return RestoreManifestInput{}, capabilityError("snapshot UID is required for containerd lease evidence")
		}
		leaseID := snapshotLeaseID(string(snapshot.UID), snapshotKey)
		if identity.LeaseID != leaseID {
			return RestoreManifestInput{}, capabilityError("source %s device lease evidence does not match snapshot UID/key", drive.GuestID)
		}
		leaseReader := p.SnapshotLease
		if leaseReader == nil && strings.TrimSpace(p.ContainerdSocket) != "" {
			reader := ContainerdSnapshotLeaseReader{Address: p.ContainerdSocket, Namespace: namespace, Snapshotter: snapshotter}
			leaseReader = func(ctx context.Context, uid, key string) (string, error) {
				if err := reader.VerifyOwned(ctx, uid, key); err != nil {
					return "", err
				}
				return leaseID, nil
			}
		}
		if leaseReader == nil {
			return RestoreManifestInput{}, capabilityError("source %s snapshot lease verifier is unavailable", drive.GuestID)
		}
		verifiedLeaseID, leaseErr := leaseReader(ctx, string(snapshot.UID), snapshotKey)
		if leaseErr != nil || verifiedLeaseID != leaseID {
			return RestoreManifestInput{}, capabilityError("source %s snapshot lease evidence is unavailable or mismatched: %v", drive.GuestID, leaseErr)
		}
		disks = append(disks, RestoreDisk{
			Role: role, Slot: drive.Slot, SnapshotKey: snapshotKey,
			LeaseID: identity.LeaseID, OwnerID: drive.GuestID,
			Device: RestoreDeviceDeclaration{Major: device.Major, Minor: device.Minor, DMUUID: identity.DMUUID},
		})
	}

	architecture := strings.TrimSpace(p.Architecture)
	if architecture == "" {
		architecture = runtime.GOARCH
	}
	cpuProfile := strings.TrimSpace(p.CPUProfile)
	if cpuProfile == "" {
		cpuProfile = strings.TrimSpace(hv.CPUTemplate)
	}
	if cpuProfile == "" {
		cpuProfile = strings.TrimSpace(state.CPUProfile)
	}
	if cpuProfile == "" {
		cpuProfile = strings.TrimSpace(state.CPUTemplate)
	}
	if cpuProfile == "" {
		return RestoreManifestInput{}, capabilityError("CPU profile evidence is unavailable")
	}
	profileID := strings.TrimSpace(p.ProfileID)
	if profileID == "" && fp != nil {
		profileID = strings.TrimSpace(fp.RuntimeClassName)
	}
	if profileID == "" {
		return RestoreManifestInput{}, capabilityError("restore profile ID is unavailable")
	}
	logicalTemplate := strings.TrimSpace(p.LogicalTemplate)
	if logicalTemplate == "" && fp != nil {
		logicalTemplate = strings.TrimSpace(fp.RuntimeClassName)
	}
	if logicalTemplate == "" {
		logicalTemplate = profileID
	}
	bom, err := p.measureBOM(ctx, fp, hv)
	if err != nil {
		return RestoreManifestInput{}, err
	}
	profileEvidence, err := profileEvidenceDigest(cpuProfile, profileID, architecture, bom, fp)
	if err != nil {
		return RestoreManifestInput{}, err
	}
	return RestoreManifestInput{
		LogicalTemplate: logicalTemplate, ProfileID: profileID, Architecture: architecture,
		CPUTemplate: cpuProfile, ProfileStatus: "verified", ProfileEvidence: profileEvidence,
		BOM: bom, Resources: RestoreResources{VCPUs: hv.DefaultMaxVCPUs, MemoryMiB: hv.MemorySize},
		Source: source, Disks: disks, MemoryPath: filepath.Join(checkpointDir, "memory"),
		StatePath: filepath.Join(checkpointDir, "state"), ConfigDumpPath: configPath,
	}, nil
}

func loadRestoreConfigDump(path string) (restoreConfigDump, error) {
	if err := regularFile(path); err != nil {
		return restoreConfigDump{}, fmt.Errorf("config.dump: %w", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return restoreConfigDump{}, err
	}
	var dump restoreConfigDump
	if err := json.Unmarshal(raw, &dump); err != nil {
		return restoreConfigDump{}, fmt.Errorf("decode config.dump: %w", err)
	}
	return dump, nil
}

func (p NodeRestoreManifestInputProvider) measureBOM(ctx context.Context, fp *sandboxv1alpha1.RuntimeFingerprint, hv restorePersistHypervisor) (RestoreBOM, error) {
	paths := map[string]string{
		"firecracker": p.FirecrackerPath,
		"jailer":      p.JailerPath,
		"kernel":      p.KernelPath,
		"rootfs":      p.RootfsPath,
		"shim":        p.ShimPath,
		"agent":       p.AgentPath,
	}
	if paths["firecracker"] == "" {
		paths["firecracker"] = hv.HypervisorPath
	}
	if paths["jailer"] == "" {
		paths["jailer"] = hv.JailerPath
	}
	if paths["kernel"] == "" {
		paths["kernel"] = hv.KernelPath
	}
	if paths["rootfs"] == "" {
		paths["rootfs"] = hv.ImagePath
	}
	if fp != nil {
		if paths["shim"] == "" {
			paths["shim"] = fp.RuntimePath
		}
	}
	for name, path := range paths {
		if strings.TrimSpace(path) == "" {
			return RestoreBOM{}, capabilityError("%s BOM path is unavailable", name)
		}
		if err := trustedRegularFile(path); err != nil {
			return RestoreBOM{}, capabilityError("%s BOM: %v", name, err)
		}
	}
	var bom RestoreBOM
	for name, path := range paths {
		digest, err := fileDigest(ctx, path)
		if err != nil {
			return RestoreBOM{}, capabilityError("%s BOM digest: %v", name, err)
		}
		switch name {
		case "firecracker":
			bom.Firecracker = digest
		case "jailer":
			bom.Jailer = digest
		case "kernel":
			bom.Kernel = digest
		case "rootfs":
			bom.Rootfs = digest
		case "shim":
			bom.Shim = digest
		case "agent":
			bom.Agent = digest
		}
	}
	return bom, nil
}

func trustedRegularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() <= 0 {
		return errors.New("must be a non-empty regular file without symlinks")
	}
	return nil
}

func profileEvidenceDigest(cpuProfile, profileID, architecture string, bom RestoreBOM, fp *sandboxv1alpha1.RuntimeFingerprint) (string, error) {
	v := struct {
		CPUProfile   string                              `json:"cpu_profile"`
		ProfileID    string                              `json:"profile_id"`
		Architecture string                              `json:"architecture"`
		BOM          RestoreBOM                          `json:"bom"`
		Fingerprint  *sandboxv1alpha1.RuntimeFingerprint `json:"fingerprint,omitempty"`
	}{cpuProfile, profileID, architecture, bom, fp}
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("marshal profile evidence: %w", err)
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func defaultRestoreDeviceIdentity(leaseRoot string) DeviceIdentityReader {
	return func(ctx context.Context, major, minor uint32, _ string) (RestoreDeviceIdentity, error) {
		if err := contextError(ctx); err != nil {
			return RestoreDeviceIdentity{}, err
		}
		base := filepath.Join("/sys/dev/block", fmt.Sprintf("%d:%d", major, minor), "dm")
		uuidRaw, err := os.ReadFile(filepath.Join(base, "uuid"))
		if err != nil {
			return RestoreDeviceIdentity{}, fmt.Errorf("read dm_uuid: %w", err)
		}
		dmUUID := strings.TrimSpace(string(uuidRaw))
		if dmUUID == "" {
			return RestoreDeviceIdentity{}, errors.New("dm_uuid is empty")
		}
		root := strings.TrimSpace(leaseRoot)
		if root == "" {
			root = strings.TrimSpace(os.Getenv("DM_LEASE_ROOT"))
		}
		if root == "" {
			return RestoreDeviceIdentity{}, errors.New("lease_id evidence is unavailable")
		}
		leaseRaw, err := os.ReadFile(filepath.Join(root, dmUUID))
		if err != nil {
			return RestoreDeviceIdentity{}, fmt.Errorf("read lease_id: %w", err)
		}
		leaseID := strings.TrimSpace(string(leaseRaw))
		if leaseID == "" {
			return RestoreDeviceIdentity{}, errors.New("lease_id is empty")
		}
		return RestoreDeviceIdentity{DMUUID: dmUUID, LeaseID: leaseID}, nil
	}
}
