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

package config

import (
	"os"
	"strconv"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
)

// LookupFunc abstracts environment variable lookup (default: os.LookupEnv).
type LookupFunc func(key string) (string, bool)

func defaultLookup(lookup LookupFunc) LookupFunc {
	if lookup != nil {
		return lookup
	}
	return os.LookupEnv
}

// Get returns the trimmed value of key from lookup, or "" when absent.
func Get(lookup LookupFunc, key string) string {
	v, _ := defaultLookup(lookup)(key)
	return strings.TrimSpace(v)
}

// Raw returns the untrimmed value of key from lookup, or "" when absent.
func Raw(lookup LookupFunc, key string) string {
	v, _ := defaultLookup(lookup)(key)
	return v
}

// Lookup returns the raw value and presence flag from lookup.
func Lookup(lookup LookupFunc, key string) (string, bool) {
	return defaultLookup(lookup)(key)
}

// String returns the trimmed env value or defaultVal when empty/unset.
func String(lookup LookupFunc, key, defaultVal string) string {
	if v := Get(lookup, key); v != "" {
		return v
	}
	return defaultVal
}

// Bool parses a truthy env string (1, true, yes, y, on; case-insensitive).
func Bool(lookup LookupFunc, key string) bool {
	return IsTruthy(Raw(lookup, key))
}

// Int returns the parsed int env value, or defaultVal when unset/invalid.
func Int(lookup LookupFunc, key string, defaultVal int) int {
	s := Get(lookup, key)
	if s == "" {
		return defaultVal
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return defaultVal
	}
	return v
}

// IntRange returns the parsed int env value only when it lies within [minValue, maxValue];
// otherwise it returns defaultVal.
func IntRange(lookup LookupFunc, key string, defaultVal, minValue, maxValue int) int {
	s := Get(lookup, key)
	if s == "" {
		return defaultVal
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < minValue || v > maxValue {
		return defaultVal
	}
	return v
}

// CSV splits a comma-separated env value into trimmed non-empty items.
func CSV(lookup LookupFunc, key string) []string {
	raw := Get(lookup, key)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// MaxEgressRules parses OPENSANDBOX_EGRESS_MAX_RULES (0 disables the cap).
func MaxEgressRules(lookup LookupFunc) int {
	s := Get(lookup, constants.EnvMaxEgressRules)
	if s == "" {
		return constants.DefaultMaxEgressRules
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return constants.DefaultMaxEgressRules
	}
	return n
}

// IsTruthy reports whether v represents an enabled boolean flag.
func IsTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

// Convenience helpers reading directly from os.LookupEnv.

func EnvGet(key string) string                       { return Get(os.LookupEnv, key) }
func EnvRaw(key string) string                       { return Raw(os.LookupEnv, key) }
func EnvLookup(key string) (string, bool)            { return os.LookupEnv(key) }
func EnvString(key, defaultVal string) string        { return String(os.LookupEnv, key, defaultVal) }
func EnvBool(key string) bool                        { return Bool(os.LookupEnv, key) }
func EnvIntOrDefault(key string, defaultVal int) int { return Int(os.LookupEnv, key, defaultVal) }
func EnvIntRange(key string, def, minV, maxV int) int {
	return IntRange(os.LookupEnv, key, def, minV, maxV)
}
func EnvCSV(key string) []string { return CSV(os.LookupEnv, key) }
func MaxEgressRulesFromEnv() int { return MaxEgressRules(os.LookupEnv) }
