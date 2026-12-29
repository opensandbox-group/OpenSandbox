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
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const restoreManifestMaxBytes = 64 * 1024

var restoreDigestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
var restoreIDRE = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]{0,127}$`)

type RestoreBOM struct {
	Firecracker string `json:"firecracker"`
	Jailer      string `json:"jailer"`
	Kernel      string `json:"kernel"`
	Rootfs      string `json:"rootfs"`
	Shim        string `json:"shim"`
	Agent       string `json:"agent"`
}

type RestoreResources struct {
	VCPUs     uint32 `json:"vcpus"`
	MemoryMiB uint64 `json:"memory_mib"`
}

type RestoreObject struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
	Size   uint64 `json:"size"`
}

type RestoreGuest struct {
	GuestID       string `json:"guest_id"`
	InitExecToken string `json:"init_exec_token"`
}

type RestoreSource struct {
	SandboxID string       `json:"sandbox_id"`
	Infra     RestoreGuest `json:"infra"`
	Workload  RestoreGuest `json:"workload"`
}

type RestoreDeviceDeclaration struct {
	Major  uint32 `json:"major"`
	Minor  uint32 `json:"minor"`
	DMUUID string `json:"dm_uuid"`
}

type RestoreDisk struct {
	Role        string                   `json:"role"`
	Slot        string                   `json:"slot"`
	SnapshotKey string                   `json:"snapshot_key"`
	LeaseID     string                   `json:"lease_id"`
	OwnerID     string                   `json:"owner_id"`
	Device      RestoreDeviceDeclaration `json:"device"`
}

type RestoreManifest struct {
	SchemaVersion   int              `json:"schema_version"`
	LogicalTemplate string           `json:"logical_template"`
	ProfileID       string           `json:"profile_id"`
	Architecture    string           `json:"architecture"`
	CPUTemplate     string           `json:"cpu_template"`
	ProfileStatus   string           `json:"status"`
	ProfileEvidence string           `json:"evidence"`
	BOM             RestoreBOM       `json:"bom"`
	Resources       RestoreResources `json:"resources"`
	Memory          RestoreObject    `json:"memory"`
	State           RestoreObject    `json:"state"`
	Source          RestoreSource    `json:"source"`
	Disks           []RestoreDisk    `json:"disks"`
}

type RestoreManifestInput struct {
	LogicalTemplate string
	ProfileID       string
	Architecture    string
	CPUTemplate     string
	ProfileStatus   string
	ProfileEvidence string
	BOM             RestoreBOM
	Resources       RestoreResources
	Source          RestoreSource
	Disks           []RestoreDisk
	MemoryPath      string
	StatePath       string
	ConfigDumpPath  string
}

type restoreConfigDump struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Source      RestoreSource `json:"source"`
	BlockDrives []struct {
		GuestID string `json:"guest_id"`
		DriveID string `json:"block_drive_id"`
		Slot    string `json:"slot"`
		File    string `json:"file"`
		Format  string `json:"format"`
	} `json:"block_drives"`
}

// LoadRestoreSourceFromConfigDump extracts the immutable source identity from
// Kata's config.dump. Disk lease/device declarations remain separate because
// they require node-side ownership evidence and must never be guessed here.
func LoadRestoreSourceFromConfigDump(path string) (RestoreSource, error) {
	if err := regularFile(path); err != nil {
		return RestoreSource{}, fmt.Errorf("config.dump: %w", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return RestoreSource{}, err
	}
	var dump restoreConfigDump
	if err := json.Unmarshal(raw, &dump); err != nil {
		return RestoreSource{}, fmt.Errorf("decode config.dump: %w", err)
	}
	if dump.ID == "" || dump.Name == "" || dump.ID != dump.Name {
		return RestoreSource{}, errors.New("config.dump source identity is incomplete")
	}
	if dump.Source.SandboxID == "" {
		dump.Source.SandboxID = dump.ID
	}
	if err := validateRestoreSource(dump.Source); err != nil {
		return RestoreSource{}, err
	}
	return dump.Source, nil
}

func BuildRestoreManifest(ctx context.Context, in RestoreManifestInput) (RestoreManifest, []byte, string, error) {
	return buildRestoreManifest(ctx, in, nil)
}

func buildRestoreManifest(ctx context.Context, in RestoreManifestInput, beginStage func(string) func(error)) (RestoreManifest, []byte, string, error) {
	if err := contextError(ctx); err != nil {
		return RestoreManifest{}, nil, "", err
	}
	memory, err := manifestRestoreObject(ctx, "memory", in.MemoryPath, beginStage)
	if err != nil {
		return RestoreManifest{}, nil, "", err
	}
	state, err := manifestRestoreObject(ctx, "state", in.StatePath, beginStage)
	if err != nil {
		return RestoreManifest{}, nil, "", err
	}
	if err := regularFile(in.ConfigDumpPath); err != nil {
		return RestoreManifest{}, nil, "", fmt.Errorf("config.dump: %w", err)
	}
	if in.Source.SandboxID == "" {
		in.Source, err = LoadRestoreSourceFromConfigDump(in.ConfigDumpPath)
		if err != nil {
			return RestoreManifest{}, nil, "", err
		}
	}
	m := RestoreManifest{SchemaVersion: 1, LogicalTemplate: in.LogicalTemplate, ProfileID: in.ProfileID, Architecture: in.Architecture, CPUTemplate: in.CPUTemplate, ProfileStatus: in.ProfileStatus, ProfileEvidence: in.ProfileEvidence, BOM: in.BOM, Resources: in.Resources, Memory: memory, State: state, Source: in.Source, Disks: in.Disks}
	if err := validateRestoreManifest(m); err != nil {
		return RestoreManifest{}, nil, "", err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return RestoreManifest{}, nil, "", fmt.Errorf("marshal restore manifest: %w", err)
	}
	if len(raw) > restoreManifestMaxBytes {
		return RestoreManifest{}, nil, "", fmt.Errorf("restore manifest exceeds %d bytes", restoreManifestMaxBytes)
	}
	sum := sha256.Sum256(raw)
	return m, raw, "sha256:" + hex.EncodeToString(sum[:]), nil
}

func StageRestoreArtifacts(ctx context.Context, root, sourceDir string, in RestoreManifestInput) (string, []byte, error) {
	return stageRestoreArtifacts(ctx, root, sourceDir, in, nil)
}

func stageRestoreArtifacts(ctx context.Context, root, sourceDir string, in RestoreManifestInput, publication *PublicationRecord) (string, []byte, error) {
	if strings.TrimSpace(root) == "" {
		return "", nil, errors.New("restore artifact root is required")
	}
	manifest, raw, digest, err := BuildRestoreManifest(ctx, in)
	if err != nil {
		return "", nil, err
	}
	return stagePreparedRestoreArtifacts(ctx, root, sourceDir, in, manifest, raw, digest, publication)
}

// The caller has already built the manifest and, for a journaled publication,
// persisted its digest. Still revalidate the complete source inventory and
// verify each copied object before exposing the digest-addressed files.
func stagePreparedRestoreArtifacts(ctx context.Context, root, sourceDir string, in RestoreManifestInput, manifest RestoreManifest, raw []byte, digest string, publication *PublicationRecord) (string, []byte, error) {
	if strings.TrimSpace(root) == "" {
		return "", nil, errors.New("restore artifact root is required")
	}
	if publication != nil {
		if publication.ManifestDigest != digest || len(publication.Files) == 0 {
			return "", nil, errors.New("restore manifest differs from publication journal")
		}
		if err := VerifyCheckpointInventory(ctx, sourceDir, publication.Files); err != nil {
			return "", nil, err
		}
	}
	if err := ensureWithin(sourceDir, in.MemoryPath, in.StatePath, in.ConfigDumpPath); err != nil {
		return "", nil, err
	}
	driveFiles, err := restoreDriveFiles(in.ConfigDumpPath, manifest)
	if err != nil {
		return "", nil, err
	}
	files := []struct{ name, path string }{{"memory", in.MemoryPath}, {"state", in.StatePath}, {"config.dump", in.ConfigDumpPath}}
	for _, name := range driveFiles {
		path := filepath.Join(filepath.Dir(in.ConfigDumpPath), name)
		if err := regularFile(path); err != nil {
			return "", nil, fmt.Errorf("restore drive %s: %w", name, err)
		}
		files = append(files, struct{ name, path string }{name, path})
	}
	if err := contextError(ctx); err != nil {
		return "", nil, err
	}
	hexDigest := strings.TrimPrefix(digest, "sha256:")
	manifestDir := filepath.Join(root, "restore-manifests")
	artifactDir := filepath.Join(root, "artifacts", hexDigest)
	if err := os.MkdirAll(manifestDir, 0o750); err != nil {
		return "", nil, fmt.Errorf("create restore manifest root: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(artifactDir), 0o750); err != nil {
		return "", nil, fmt.Errorf("create restore artifact root: %w", err)
	}
	stagingRoot := filepath.Dir(artifactDir)
	if publication != nil {
		stagingRoot = publication.Owner.Staging.Resolver
		if stagingRoot == "" {
			return "", nil, errors.New("owned resolver staging directory is required")
		}
	}
	if err := validateRealDirectoryAncestors(stagingRoot); err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(stagingRoot, 0o750); err != nil {
		return "", nil, err
	}
	tmp, err := os.MkdirTemp(stagingRoot, ".restore-artifact-*")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(tmp)
	objects := make([]RestoreObject, 0, len(files)+1)
	for _, pair := range files {
		object, err := copyRestoreObject(ctx, pair.name, pair.path, filepath.Join(tmp, pair.name))
		if err != nil {
			return "", nil, err
		}
		if pair.name == "memory" && object != manifest.Memory || pair.name == "state" && object != manifest.State {
			return "", nil, fmt.Errorf("restore %s changed during staging", pair.name)
		}
		if publication != nil {
			matched := false
			for _, expected := range publication.Files {
				if expected == object {
					matched = true
					break
				}
			}
			if !matched {
				return "", nil, fmt.Errorf("restore file %s differs from publication inventory", pair.name)
			}
		}
		objects = append(objects, object)
	}
	// Validate the copy consumed by Kata as well, rather than trusting an earlier
	// read of a checkpoint directory that might have changed during the copy.
	if _, err := restoreDriveFiles(filepath.Join(tmp, "config.dump"), manifest); err != nil {
		return "", nil, err
	}
	if err := os.WriteFile(filepath.Join(tmp, ".manifest"), raw, 0o640); err != nil {
		return "", nil, err
	}
	objects = append(objects, RestoreObject{Name: ".manifest", Digest: digest, Size: uint64(len(raw))})
	if err := contextError(ctx); err != nil {
		return "", nil, err
	}
	if _, err := os.Lstat(artifactDir); os.IsNotExist(err) {
		if err := os.Rename(tmp, artifactDir); err != nil {
			// A concurrent publisher may have won. Reuse only its identical,
			// complete directory; do not overwrite existing resolver artifacts.
			if verifyErr := verifyRestoreObjects(ctx, artifactDir, objects); verifyErr != nil {
				return "", nil, fmt.Errorf("publish restore artifacts: %w: %v", err, verifyErr)
			}
		}
	} else if err != nil {
		return "", nil, err
	} else if err := verifyRestoreObjects(ctx, artifactDir, objects); err != nil {
		return "", nil, err
	}
	if err := contextError(ctx); err != nil {
		return "", nil, err
	}
	manifestPath := filepath.Join(manifestDir, hexDigest)
	if existing, err := os.ReadFile(manifestPath); err == nil {
		if string(existing) != string(raw) {
			return "", nil, errors.New("existing restore manifest digest collision")
		}
	} else if os.IsNotExist(err) {
		tmpManifest, err := os.CreateTemp(stagingRoot, ".restore-manifest-*")
		if err != nil {
			return "", nil, err
		}
		defer os.Remove(tmpManifest.Name())
		_, writeErr := tmpManifest.Write(raw)
		closeErr := tmpManifest.Close()
		if writeErr != nil {
			return "", nil, writeErr
		}
		if closeErr != nil {
			return "", nil, closeErr
		}
		// Link publishes the complete file without replacing a concurrent winner.
		// Both names are in manifestDir, on the same filesystem.
		if err := os.Link(tmpManifest.Name(), manifestPath); err != nil {
			if existing, readErr := os.ReadFile(manifestPath); readErr != nil || string(existing) != string(raw) {
				return "", nil, fmt.Errorf("publish restore manifest: %w", err)
			}
		}
	} else {
		return "", nil, err
	}
	return digest, raw, nil
}

func restoreDriveFiles(configPath string, manifest RestoreManifest) ([]string, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	var dump restoreConfigDump
	if err := json.Unmarshal(raw, &dump); err != nil {
		return nil, fmt.Errorf("decode restore config.dump: %w", err)
	}
	if dump.Source != manifest.Source || dump.ID != manifest.Source.Workload.GuestID || dump.Name != dump.ID {
		return nil, errors.New("restore config.dump does not match manifest source")
	}
	if len(dump.BlockDrives) != 2 {
		return nil, errors.New("restore config.dump requires infra and workload raw drives")
	}
	owners, slots := map[string]bool{}, map[string]bool{}
	var files []string
	for _, drive := range dump.BlockDrives {
		// Firecracker's deployed drive pool has exactly drive_0 .. drive_7.
		if owners[drive.GuestID] || slots[drive.Slot] || len(drive.Slot) != len("drive_0") || !strings.HasPrefix(drive.Slot, "drive_") || drive.Slot[6] < '0' || drive.Slot[6] > '7' || drive.DriveID != drive.Slot || drive.File != "rootfs-diff."+drive.Slot || drive.Format != "raw" {
			return nil, errors.New("invalid restore raw drive declaration")
		}
		matched := false
		for _, disk := range manifest.Disks {
			if disk.OwnerID == drive.GuestID && disk.Slot == drive.Slot {
				matched = true
			}
		}
		if !matched {
			return nil, errors.New("restore raw drive does not match manifest owner and slot")
		}
		owners[drive.GuestID], slots[drive.Slot] = true, true
		files = append(files, drive.File)
	}
	return files, nil
}

func verifyRestoreObjects(ctx context.Context, directory string, objects []RestoreObject) error {
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("existing restore artifacts must be a directory")
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	if len(entries) != len(objects) {
		return errors.New("existing restore artifacts have an incomplete or conflicting file set")
	}
	for _, expected := range objects {
		actual, err := restoreObject(ctx, expected.Name, filepath.Join(directory, expected.Name))
		if err != nil {
			return err
		}
		if actual != expected {
			return fmt.Errorf("existing restore artifact %s differs from checkpoint", expected.Name)
		}
	}
	return nil
}

func manifestRestoreObject(ctx context.Context, name, path string, beginStage func(string) func(error)) (RestoreObject, error) {
	if beginStage == nil {
		return restoreObject(ctx, name, path)
	}
	finish := beginStage("manifest_" + name + "_hash")
	object, err := restoreObject(ctx, name, path)
	finish(err)
	return object, err
}

func restoreObject(ctx context.Context, name, path string) (RestoreObject, error) {
	if err := contextError(ctx); err != nil {
		return RestoreObject{}, err
	}
	if err := regularFile(path); err != nil {
		return RestoreObject{}, fmt.Errorf("%s: %w", name, err)
	}
	f, err := os.Open(path)
	if err != nil {
		return RestoreObject{}, err
	}
	defer f.Close()
	h := sha256.New()
	stat, err := f.Stat()
	if err != nil {
		return RestoreObject{}, err
	}
	if _, err := io.Copy(h, &contextReader{ctx: ctx, reader: warmPublicationReader(ctx, f)}); err != nil {
		return RestoreObject{}, err
	}
	return RestoreObject{Name: name, Digest: "sha256:" + hex.EncodeToString(h.Sum(nil)), Size: uint64(stat.Size())}, nil
}

func validateRestoreManifest(m RestoreManifest) error {
	if m.SchemaVersion != 1 || m.LogicalTemplate == "" || m.ProfileID == "" || m.Architecture == "" || m.CPUTemplate == "" || m.ProfileStatus != "verified" || m.ProfileEvidence == "" {
		return errors.New("incomplete or unverified restore profile")
	}
	if m.Resources.VCPUs == 0 || m.Resources.MemoryMiB == 0 {
		return errors.New("restore resources must be positive")
	}
	for _, d := range []string{m.BOM.Firecracker, m.BOM.Jailer, m.BOM.Kernel, m.BOM.Rootfs, m.BOM.Shim, m.BOM.Agent} {
		if !restoreDigestRE.MatchString(d) {
			return errors.New("restore BOM contains invalid digest")
		}
	}
	for name, obj := range map[string]RestoreObject{"memory": m.Memory, "state": m.State} {
		if obj.Name != name || obj.Size == 0 || !restoreDigestRE.MatchString(obj.Digest) {
			return fmt.Errorf("invalid %s object declaration", name)
		}
	}
	if err := validateRestoreSource(m.Source); err != nil {
		return err
	}
	if len(m.Disks) != 2 {
		return errors.New("exactly infra and workload disks are required")
	}
	roles, slots, keys, leases, owners, devices, uuids := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}, map[[2]uint32]bool{}, map[string]bool{}
	for _, d := range m.Disks {
		device := [2]uint32{d.Device.Major, d.Device.Minor}
		if d.Role != "infra" && d.Role != "workload" || roles[d.Role] || slots[d.Slot] || keys[d.SnapshotKey] || leases[d.LeaseID] || owners[d.OwnerID] || devices[device] || uuids[d.Device.DMUUID] || !restoreIDRE.MatchString(d.Slot) || !restoreIDRE.MatchString(d.SnapshotKey) || !restoreIDRE.MatchString(d.LeaseID) || !restoreIDRE.MatchString(d.OwnerID) || !restoreIDRE.MatchString(d.Device.DMUUID) || d.Device.Major == 0 {
			return errors.New("invalid disk declaration")
		}
		wantOwner := m.Source.Infra.GuestID
		if d.Role == "workload" {
			wantOwner = m.Source.Workload.GuestID
		}
		if d.OwnerID != wantOwner {
			return errors.New("disk owner does not match source guest")
		}
		roles[d.Role], slots[d.Slot], keys[d.SnapshotKey], leases[d.LeaseID], owners[d.OwnerID], devices[device], uuids[d.Device.DMUUID] = true, true, true, true, true, true, true
	}
	return nil
}

func validateRestoreSource(source RestoreSource) error {
	if !restoreIDRE.MatchString(source.SandboxID) || !restoreIDRE.MatchString(source.Infra.GuestID) || !restoreIDRE.MatchString(source.Workload.GuestID) || !restoreIDRE.MatchString(source.Infra.InitExecToken) || !restoreIDRE.MatchString(source.Workload.InitExecToken) || source.Infra.GuestID == source.Workload.GuestID || source.Infra.InitExecToken == source.Workload.InitExecToken {
		return errors.New("invalid source identity declaration")
	}
	return nil
}

func regularFile(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("path is required")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return errors.New("path must be a regular file")
	}
	if info.Size() <= 0 {
		return errors.New("file must be non-empty")
	}
	return nil
}

func ensureWithin(root string, paths ...string) error {
	base, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	for _, path := range paths {
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, abs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("restore object %q is outside checkpoint directory", path)
		}
	}
	return nil
}

func copyRestoreObject(ctx context.Context, name, source, destination string) (RestoreObject, error) {
	if err := regularFile(source); err != nil {
		return RestoreObject{}, fmt.Errorf("copy %s: %w", source, err)
	}
	in, err := os.Open(source)
	if err != nil {
		return RestoreObject{}, err
	}
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		return RestoreObject{}, err
	}
	hash := sha256.New()
	sparse := &sparsePayloadWriter{file: out}
	size, copyErr := io.Copy(io.MultiWriter(sparse, hash), &contextReader{ctx: ctx, reader: in})
	if copyErr == nil {
		// Seeking over trailing zeros does not grow the file. Preserve the full
		// logical length while hashing every input byte, including those zeros.
		copyErr = out.Truncate(size)
	}
	closeErr := out.Close()
	if copyErr != nil {
		return RestoreObject{}, copyErr
	}
	if closeErr != nil {
		return RestoreObject{}, closeErr
	}
	return RestoreObject{Name: name, Size: uint64(size), Digest: "sha256:" + hex.EncodeToString(hash.Sum(nil))}, nil
}
