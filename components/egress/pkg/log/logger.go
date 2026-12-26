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

package log

import (
	"context"
	"os"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/internal/supervisor"
)

// EnvTerminationLog optionally overrides the termination message file path
// written by Fatalf and ConfigFatalf (default /dev/termination-log; empty value disables writes).
const EnvTerminationLog = "OPENSANDBOX_EGRESS_TERMINATION_LOG"

// ExitCodeConfig is sysexits.h EX_CONFIG, returned on deterministic startup
// configuration or policy validation failures that supervisor must not retry.
const ExitCodeConfig = 78

// Logger is the package-global sink used by egress; WithLogger is called from main after OTel/fields setup.
var Logger slogger.Logger = slogger.MustNew(slogger.Config{Level: "info"}).Named("opensandbox.egress")

// WithLogger installs the process-wide logger for the egress binary.
func WithLogger(ctx context.Context, logger slogger.Logger) context.Context {
	if logger != nil {
		Logger = logger
	}
	return ctx
}

func Debugf(template string, args ...any) {
	Logger.Debugf(template, args...)
}

func Infof(template string, args ...any) {
	Logger.Infof(template, args...)
}

func Warnf(template string, args ...any) {
	Logger.Warnf(template, args...)
}

func Errorf(template string, args ...any) {
	Logger.Errorf(template, args...)
}

func Fatalf(template string, args ...any) {
	Logger.Errorf(template, args...)
	_ = Logger.Sync()
	writeFatalTerminationLog(template, args...)
	os.Exit(1)
}

// ConfigFatalf logs a deterministic startup configuration error, records both
// the termination log and the shared bootstrap failure marker on a best-effort
// basis, and exits with ExitCodeConfig.
func ConfigFatalf(template string, args ...any) {
	Logger.Errorf(template, args...)
	_ = Logger.Sync()
	msg := slogger.FormatMessage(template, args...)
	slogger.WriteTerminationLog(terminationLogPath(), msg)
	WriteFailureMarker(msg)
	os.Exit(ExitCodeConfig)
}

func terminationLogPath() string {
	if v, ok := os.LookupEnv(EnvTerminationLog); ok {
		return strings.TrimSpace(v)
	}
	return slogger.DefaultTerminationLogPath
}

func writeFatalTerminationLog(template string, args ...any) {
	slogger.WriteTerminationLog(terminationLogPath(), slogger.FormatMessage(template, args...))
}

var failureMarkerFile = constants.DefaultEgressFailureMarkerPath

// PurgeStaleFailureMarker removes any previous failure marker from the shared
// bootstrap volume so a new egress generation starts clean.
func PurgeStaleFailureMarker() {
	_ = supervisor.RemoveFailureMarker(failureMarkerFile)
}

// WriteFailureMarker records a concise terminal failure reason on the shared
// bootstrap volume on a best-effort basis.
func WriteFailureMarker(reason string) {
	_ = supervisor.WriteFailureMarker(failureMarkerFile, reason)
}
