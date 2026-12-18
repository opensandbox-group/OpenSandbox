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

package fastsandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// The policy volume is administrator-owned. Markers are independent of policy
// fencing: a new attachment must never clear a sandbox's isolation decision.
type subjectQuarantineStore struct {
	dir  string
	file func(string) (vaultFileStore, error)
}
type subjectQuarantineRecord struct {
	Version  int        `json:"version"`
	Address  netip.Addr `json:"address,omitzero"`
	Detached bool       `json:"detached,omitempty"`
}

func (q *subjectQuarantineStore) path(s subject.Subject) (string, error) {
	uid := strings.TrimPrefix(string(s), "s-")
	if !strings.HasPrefix(string(s), "s-") || !validVaultSubjectID(uid) {
		return "", fmt.Errorf("invalid quarantine subject")
	}
	return filepath.Join(q.dir, uid+".quarantine"), nil
}
func (q *subjectQuarantineStore) save(s subject.Subject, ip netip.Addr) error {
	return q.write(s, subjectQuarantineRecord{Version: 1, Address: ip.Unmap()})
}
func (q *subjectQuarantineStore) detach(s subject.Subject) error {
	// Older readers must reject an addressless decision rather than ignore it.
	return q.write(s, subjectQuarantineRecord{Version: 2, Detached: true})
}
func (q *subjectQuarantineStore) write(s subject.Subject, record subjectQuarantineRecord) error {
	path, err := q.path(s)
	if err != nil {
		return err
	}
	fs, err := q.file(path)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	state, err := fs.SaveRaw(raw)
	if err != nil {
		return err
	}
	if state != policy.FileCommitted {
		return fmt.Errorf("quarantine publication unconfirmed")
	}
	return nil
}
func (q *subjectQuarantineStore) remove(s subject.Subject) error {
	path, err := q.path(s)
	if err != nil {
		return err
	}
	fs, err := q.file(path)
	if err != nil {
		return err
	}
	state, err := fs.Delete()
	if err != nil {
		return err
	}
	if state == policy.FileUnknown {
		return fmt.Errorf("quarantine deletion unconfirmed")
	}
	return nil
}
func newSubjectQuarantineStore(dir string, siblingDirs ...string) (*subjectQuarantineStore, map[subject.Subject]netip.Addr, error) {
	for _, sibling := range siblingDirs {
		if strings.TrimSpace(sibling) != "" && sameStateDir(dir, sibling) {
			return nil, nil, fmt.Errorf("quarantine policy directory must differ from vault directory")
		}
	}
	registerStateDirName(dir)
	for _, sibling := range siblingDirs {
		if strings.TrimSpace(sibling) != "" {
			registerStateDirName(sibling)
		}
	}
	if err := prepareStateDir(dir, "quarantine"); err != nil {
		return nil, nil, err
	}
	q := &subjectQuarantineStore{dir: dir, file: func(path string) (vaultFileStore, error) { return policy.NewAtomicPolicyFile(path) }}
	records, err := q.load()
	return q, records, err
}
func (q *subjectQuarantineStore) load() (map[subject.Subject]netip.Addr, error) {
	dir, err := os.Open(q.dir)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	records := make(map[subject.Subject]netip.Addr)
	owners := make(map[netip.Addr]subject.Subject)
	for {
		entries, err := dir.ReadDir(128)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".quarantine") {
				continue
			}
			if len(records) >= fastSandboxRevisionMaxSubjects {
				return nil, fmt.Errorf("quarantine state capacity exceeded")
			}
			s := subject.FromSandboxUID(strings.TrimSuffix(e.Name(), ".quarantine"))
			path, err := q.path(s)
			if err != nil {
				return nil, err
			}
			info, err := os.Lstat(path)
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() || info.Size() > 512 {
				return nil, fmt.Errorf("invalid quarantine marker")
			}
			fs, err := q.file(path)
			if err != nil {
				return nil, err
			}
			snap, err := fs.Snapshot()
			if err != nil {
				return nil, err
			}
			var r subjectQuarantineRecord
			if !snap.Exists() || json.Unmarshal(snap.Data(), &r) != nil {
				return nil, fmt.Errorf("invalid quarantine record")
			}
			if r.Version == 2 && r.Detached && !r.Address.IsValid() {
				records[s] = netip.Addr{}
				continue
			}
			if r.Version != 1 || r.Detached || !r.Address.IsValid() || r.Address.Zone() != "" || r.Address.IsUnspecified() || r.Address.IsMulticast() || r.Address.IsLoopback() {
				return nil, fmt.Errorf("invalid quarantine record")
			}
			ip := r.Address.Unmap()
			if _, duplicate := owners[ip]; duplicate {
				return nil, fmt.Errorf("ambiguous quarantine address")
			}
			records[s], owners[ip] = ip, s
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return records, nil
}
