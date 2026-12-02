// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
)

// VerifyDeny reads the kernel after a teardown apply. The base chain must
// default to drop and all destination allow sets must be empty. Infrastructure
// exemptions (loopback, DNS proxy, and sidecar traffic) are intentionally kept.
func (m *Manager) VerifyDeny(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	output, err := exec.CommandContext(ctx, "nft", "-j", "list", "table", "inet", tableName).Output()
	if err != nil {
		return fmt.Errorf("read teardown nft table: %w", err)
	}
	return inspectDenyReadback(output)
}

func inspectDenyReadback(output []byte) error {
	var document struct {
		Nftables []struct {
			Chain *struct {
				Family string `json:"family"`
				Table  string `json:"table"`
				Name   string `json:"name"`
				Type   string `json:"type"`
				Hook   string `json:"hook"`
				Policy string `json:"policy"`
			} `json:"chain"`
			Set *struct {
				Family   string `json:"family"`
				Table    string `json:"table"`
				Name     string `json:"name"`
				Elements []any  `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(output, &document); err != nil {
		return fmt.Errorf("decode teardown nft table: %w", err)
	}
	wanted := map[string]bool{allowV4Set: false, allowV6Set: false, dynAllowV4Set: false, dynAllowV6Set: false}
	chainSeen := false
	for _, entry := range document.Nftables {
		if chain := entry.Chain; chain != nil && chain.Name == chainName {
			if chainSeen || chain.Family != "inet" || chain.Table != tableName || chain.Type != "filter" || chain.Hook != "output" || chain.Policy != "drop" {
				return errors.New("teardown nft base chain does not default to drop")
			}
			chainSeen = true
		}
		if set := entry.Set; set != nil {
			if seen, required := wanted[set.Name]; required {
				if seen || set.Family != "inet" || set.Table != tableName || len(set.Elements) != 0 {
					return fmt.Errorf("teardown nft allow set %q is not empty", set.Name)
				}
				wanted[set.Name] = true
			}
		}
	}
	if !chainSeen {
		return errors.New("teardown nft base chain is missing")
	}
	for name, seen := range wanted {
		if !seen {
			return fmt.Errorf("teardown nft allow set %q is missing", name)
		}
	}
	return nil
}
