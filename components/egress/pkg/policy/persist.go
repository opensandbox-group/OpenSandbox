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

package policy

import (
	"encoding/json"
	"io/fs"
	"os"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/log"
)

type PolicyInitialSource string

const (
	PolicyFromFile    PolicyInitialSource = "policy_file"
	PolicyFromEnv     PolicyInitialSource = "env"
	PolicyFromDefault PolicyInitialSource = "default"
	// PolicyFromInvalidFile reports a policy file that exists but cannot be
	// read as a policy (empty or unparsable). This is an unknown policy state,
	// not a missing one, so the loader fails closed instead of using the
	// bootstrap env policy.
	PolicyFromInvalidFile PolicyInitialSource = "invalid_policy_file"
)

func loadPolicyFromEnvVar(envName string) (*NetworkPolicy, error) {
	raw := config.EnvRaw(envName)
	if raw == "" {
		return DefaultDenyPolicy(), nil
	}
	return ParsePolicy(raw)
}

func loadPolicyFromEnvWithSource(envName string) (*NetworkPolicy, PolicyInitialSource, error) {
	p, err := loadPolicyFromEnvVar(envName)
	if err != nil {
		return nil, "", err
	}
	raw := config.EnvGet(envName)
	if raw == "" {
		return p, PolicyFromDefault, nil
	}
	log.Infof("loaded egress policy from env %s: %s", envName, raw)
	return p, PolicyFromEnv, nil
}

func LoadInitialPolicy(policyFile, envName string) (*NetworkPolicy, error) {
	p, _, err := LoadInitialPolicyDetailed(policyFile, envName)
	return p, err
}

func LoadInitialPolicyDetailed(policyFile, envName string) (*NetworkPolicy, PolicyInitialSource, error) {
	policyFile = strings.TrimSpace(policyFile)
	if policyFile == "" {
		return loadPolicyFromEnvWithSource(envName)
	}

	data, err := os.ReadFile(policyFile)
	if err != nil {
		if os.IsNotExist(err) {
			return loadPolicyFromEnvWithSource(envName)
		}
		return nil, "", err
	}

	raw := strings.TrimSpace(string(data))
	if raw == "" {
		// The file exists, so it is the authoritative policy state; an
		// interrupted in-place write (SavePolicyFile truncates before
		// writing) leaves it empty. The bootstrap env policy predates every
		// runtime change, so falling back to it would re-allow destinations
		// the operator removed.
		log.Errorf("egress policy file %s is empty; denying egress until a valid policy is restored (not falling back to %s)", policyFile, envName)
		return DefaultDenyPolicy(), PolicyFromInvalidFile, nil
	}

	pol, err := ParsePolicy(raw)
	if err != nil {
		log.Errorf("egress policy file %s is invalid: %v; denying egress until a valid policy is restored (not falling back to %s)", policyFile, err, envName)
		return DefaultDenyPolicy(), PolicyFromInvalidFile, nil
	}

	log.Infof("loaded egress policy from %s: %s", policyFile, raw)
	return pol, PolicyFromFile, nil
}

// SavePolicyFile retains legacy in-place persistence (JSON indent, fsync).
// Experimental revision owners use AtomicPolicyFile instead.
func SavePolicyFile(path string, p *NetworkPolicy) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if p == nil {
		p = DefaultDenyPolicy()
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	mode := fs.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode() & fs.ModePerm
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
