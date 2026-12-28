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

package droptelemetry

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
)

const (
	EnvMode = constants.EnvDropTelemetry
	EnvRate = constants.EnvDropLogRate
	EnvPoll = constants.EnvDropCounterPoll
)

// The group is fixed because it is netns-local and the receiver filters by prefix and reason.
const nflogGroup uint16 = constants.DefaultDropTelemetryNFLOGGroup

type Mode string

const (
	Off     Mode = "off"
	Counter Mode = "counter"
	Sample  Mode = "sample"
)

type Config struct {
	Mode  Mode
	Group uint16
	Rate  string
	Burst uint32
	Poll  time.Duration
}

func DefaultConfig() Config {
	return Config{
		Mode:  Off,
		Group: nflogGroup,
		Rate:  constants.DefaultDropTelemetryRate,
		Burst: constants.DefaultDropTelemetryBurst,
		Poll:  constants.DefaultDropTelemetryPoll,
	}
}

var ratePattern = regexp.MustCompile(`^[1-9][0-9]*/(second|minute|hour|day)$`)

func Parse(getenv func(string) string) (Config, error) {
	c := DefaultConfig()
	if v := strings.TrimSpace(getenv(EnvMode)); v != "" {
		c.Mode = Mode(strings.ToLower(v))
	}
	if c.Mode != Off && c.Mode != Counter && c.Mode != Sample {
		return c, fmt.Errorf("%s must be off, counter or sample", EnvMode)
	}
	if c.Mode == Off {
		return c, nil
	}
	// Like config.EnvIntRange, malformed or out-of-range tuning keeps defaults.
	if v := strings.TrimSpace(getenv(EnvRate)); ratePattern.MatchString(v) {
		parts := strings.SplitN(v, "/", 2)
		seconds := map[string]uint64{"second": 1, "minute": 60, "hour": 3600, "day": 86400}[parts[1]]
		n, err := strconv.ParseUint(parts[0], 10, 64)
		if err == nil && n <= 1000*seconds {
			c.Rate = v
			// Twice the rate count, capped at 1000, bounds each rule's token bucket.
			c.Burst = uint32(max(1, min(2*n, 1000)))
		}
	}
	if v := strings.TrimSpace(getenv(EnvPoll)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= time.Second && d <= time.Hour {
			c.Poll = d
		}
	}
	return c, nil
}
