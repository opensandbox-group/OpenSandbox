// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package fastsandbox

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/alibaba/opensandbox/egress/internal/scan"
	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/mitmproxy"
	"gopkg.in/yaml.v3"
)

type InterceptionMode struct {
	installReceiver bool
	credentialBound bool
	deprecatedAlias bool
	explicit        bool
}

func (m InterceptionMode) DeprecatedAlias() bool { return m.deprecatedAlias }
func (m InterceptionMode) CredentialBound() bool { return m.credentialBound }
func (m InterceptionMode) InstallReceiver() bool { return m.installReceiver }
func (m InterceptionMode) Explicit() bool        { return m.explicit }

type fastSandboxInterceptionMode = InterceptionMode

var startupFSBInterceptionMode *InterceptionMode

// SetStartupInterceptionMode publishes the startup-resolved interception mode.
func SetStartupInterceptionMode(mode *InterceptionMode) {
	startupFSBInterceptionMode = mode
}

// SetMitmproxyHomeLookup overrides the mitmproxy home lookup for startup tests
// and returns a restore callback.
func SetMitmproxyHomeLookup(fn func() (string, error)) func() {
	old := fsbMitmproxyHome
	fsbMitmproxyHome = fn
	return func() { fsbMitmproxyHome = old }
}

func ResolveInterceptionMode(profile string) (InterceptionMode, error) {
	return resolveFastSandboxInterceptionMode(profile)
}

func ValidateInterception(mode InterceptionMode) error {
	return validateFastSandboxInterception(mode)
}

// All-mode interception has no Subject lifecycle receiver to confirm transport
// revocation. Disabled MITM needs no receiver; retain its existing validation.
func ValidateSubjectScanInterception(profile string, c scan.Config, mode InterceptionMode, transparent bool) error {
	if profile == constants.ProfileFastSandbox && c.Mode == "quarantine" && transparent && !mode.installReceiver {
		return fmt.Errorf("Fast Sandbox quarantine with transparent MITM requires credential-bound interception; use detect with all interception")
	}
	return nil
}

// ValidateRevisionRuntimeStartup runs startup validation before profile
// dispatch or network setup.
func ValidateRevisionRuntimeStartup(profile string) error {
	_, err := RevisionRuntimeStartup(profile)
	return err
}

// RevisionRuntimeStartup resolves and validates live-revision / Fast Sandbox
// interception startup gates before profile dispatch.
func RevisionRuntimeStartup(profile string) (mode InterceptionMode, err error) {
	defer func() {
		if err != nil && profile == constants.ProfileFastSandbox {
			err = fmt.Errorf("%w; correct the configuration or set %s=all and remove both legacy experimental gates", err, constants.EnvFSBInterceptionMode)
		}
	}()
	mode, err = ResolveInterceptionMode(profile)
	if err != nil {
		return mode, err
	}
	if profile == constants.ProfileFastSandbox {
		return mode, ValidateInterception(mode)
	}
	if !config.EnvBool(constants.EnvExperimentalRevisionRuntime) {
		return mode, nil
	}
	ports, err := config.BuildMitmproxyPortList(config.EnvRaw(constants.EnvMitmproxyExtraPorts))
	if err != nil {
		return mode, fmt.Errorf("invalid %s for live revision runtime", constants.EnvMitmproxyExtraPorts)
	}
	if ports != constants.MitmproxyBasePorts {
		return mode, fmt.Errorf("%s is not supported with %s", constants.EnvMitmproxyExtraPorts, constants.EnvExperimentalRevisionRuntime)
	}
	return mode, nil
}

func resolveFastSandboxInterceptionMode(profile string) (fastSandboxInterceptionMode, error) {
	var mode fastSandboxInterceptionMode
	normalizedProfile, err := config.ParseEgressProfile(profile)
	if err != nil {
		return mode, err
	}
	profile = normalizedProfile
	raw, explicit := config.EnvLookup(constants.EnvFSBInterceptionMode)
	mode.explicit = explicit
	revision, revisionSet := config.EnvLookup(constants.EnvExperimentalRevisionRuntime)
	admission, admissionSet := config.EnvLookup(constants.EnvExperimentalFSBTLSAdmission)
	revisionOn, admissionOn := config.IsTruthy(revision), config.IsTruthy(admission)
	if !explicit && profile == constants.ProfileFastSandbox {
		raw = "credential-bound"
		mode.deprecatedAlias = revisionOn && admissionOn
	}
	if explicit || profile == constants.ProfileFastSandbox {
		if profile != constants.ProfileFastSandbox {
			return mode, fmt.Errorf("%s requires fast-sandbox profile", constants.EnvFSBInterceptionMode)
		}
		switch raw {
		case "all":
			for _, gate := range []struct {
				name    string
				enabled bool
			}{
				{constants.EnvExperimentalRevisionRuntime, revisionOn},
				{constants.EnvExperimentalFSBTLSAdmission, admissionOn},
			} {
				if gate.enabled {
					return mode, fmt.Errorf("%s=all conflicts with %s", constants.EnvFSBInterceptionMode, gate.name)
				}
			}
		case "credential-bound":
			for _, gate := range []struct {
				name             string
				present, enabled bool
			}{
				{constants.EnvExperimentalRevisionRuntime, revisionSet, revisionOn},
				{constants.EnvExperimentalFSBTLSAdmission, admissionSet, admissionOn},
			} {
				if gate.present && !gate.enabled {
					return mode, fmt.Errorf("%s=credential-bound conflicts with %s", constants.EnvFSBInterceptionMode, gate.name)
				}
			}
			mode.installReceiver, mode.credentialBound = true, true
		default:
			return mode, fmt.Errorf("%s must be all or credential-bound", constants.EnvFSBInterceptionMode)
		}
		return mode, nil
	}
	if admissionOn {
		if !revisionOn {
			return mode, fmt.Errorf("%s requires %s=true", constants.EnvExperimentalFSBTLSAdmission, constants.EnvExperimentalRevisionRuntime)
		}
		return mode, fmt.Errorf("%s requires fast-sandbox profile", constants.EnvExperimentalFSBTLSAdmission)
	}
	return mode, nil
}

// Lookup uses the same runtime user and HOME as mitmproxy.Launch. Kept as a
// narrow test seam: startup validation never starts a proxy or touches networking.
var fsbMitmproxyHome = func() (string, error) {
	_, _, home, err := mitmproxy.LookupUser(mitmproxy.RunAsUser)
	return home, err
}

func validateFastSandboxInterception(mode fastSandboxInterceptionMode) error {
	if !mode.credentialBound {
		return nil
	}
	ports, err := config.BuildMitmproxyPortList(config.EnvRaw(constants.EnvMitmproxyExtraPorts))
	if err != nil || ports != constants.MitmproxyBasePorts {
		return fmt.Errorf("%s is not supported with Fast Sandbox credential-bound", constants.EnvMitmproxyExtraPorts)
	}
	if config.EnvBool(constants.EnvMitmproxySslInsecure) {
		return fmt.Errorf("%s is not supported with Fast Sandbox credential-bound", constants.EnvMitmproxySslInsecure)
	}
	if config.EnvGet(constants.EnvUpstreamProxy) != "" {
		return fmt.Errorf("%s is not supported with Fast Sandbox credential-bound", constants.EnvUpstreamProxy)
	}
	if !config.EnvBool(constants.EnvMitmproxyTransparent) {
		return fmt.Errorf("%s must be true for Fast Sandbox credential-bound", constants.EnvMitmproxyTransparent)
	}
	enforcement, err := config.ParseEgressMode(config.EnvRaw(constants.EnvEgressMode))
	if err != nil || enforcement != constants.PolicyDnsNft {
		return fmt.Errorf("%s must be dns+nft for Fast Sandbox credential-bound", constants.EnvEgressMode)
	}
	home, err := fsbMitmproxyHome()
	if err != nil {
		return fmt.Errorf("Fast Sandbox credential-bound: mitmproxy configuration unavailable")
	}
	return validateFastSandboxMitmproxyOptions(home)
}

// loadFastSandboxMitmproxyOptions reads mitmproxy's static config files in the
// order mitmproxy 11.0.2 tools/main.py loads them. Neither selectors nor their
// parse/read errors may escape into a diagnostic.
func loadFastSandboxMitmproxyOptions(home, errPrefix string, checkHostLists bool) (map[string]any, error) {
	effective := make(map[string]any)
	for _, name := range []string{"config.yaml", "config.yml"} {
		content, err := os.ReadFile(filepath.Join(home, ".mitmproxy", name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: cannot read mitmproxy configuration", errPrefix)
		}
		var options map[string]any
		decoder := yaml.NewDecoder(bytes.NewReader(content))
		if err := decoder.Decode(&options); err != nil && err != io.EOF {
			return nil, fmt.Errorf("%s: invalid mitmproxy configuration", errPrefix)
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			return nil, fmt.Errorf("%s: invalid mitmproxy configuration", errPrefix)
		}
		if checkHostLists {
			for _, option := range []string{"ignore_hosts", "allow_hosts"} {
				if value, present := options[option]; present {
					list, ok := value.([]any)
					if !ok {
						return nil, fmt.Errorf("%s: invalid mitmproxy %s", errPrefix, option)
					}
					for _, entry := range list {
						if _, ok := entry.(string); !ok {
							return nil, fmt.Errorf("%s: invalid mitmproxy %s", errPrefix, option)
						}
					}
					effective[option] = list
				}
			}
		}
		if value, present := options["ssl_insecure"]; present {
			b, ok := value.(bool)
			if !ok {
				return nil, fmt.Errorf("%s: invalid mitmproxy ssl_insecure", errPrefix)
			}
			effective["ssl_insecure"] = b
		}
	}
	return effective, nil
}

func validateFastSandboxMitmproxyOptions(home string) error {
	effective, err := loadFastSandboxMitmproxyOptions(home, "Fast Sandbox credential-bound", true)
	if err != nil {
		return err
	}
	for _, option := range []string{"ignore_hosts", "allow_hosts"} {
		if list, ok := effective[option].([]any); ok && len(list) != 0 {
			return fmt.Errorf("mitmproxy %s is not supported with Fast Sandbox credential-bound", option)
		}
	}
	if effective["ssl_insecure"] == true {
		return fmt.Errorf("mitmproxy ssl_insecure is not supported with Fast Sandbox credential-bound")
	}
	return nil
}

// checkFastSandboxVaultMitmConfig verifies that mitmproxy's static config files
// do not disable upstream TLS verification when Credential Vault writes are used
// under FSB_INTERCEPTION_MODE=all (ignore_hosts remains validated per binding by
// credentialvault).
func checkFastSandboxVaultMitmConfig() string {
	home, err := fsbMitmproxyHome()
	if err != nil {
		return "credential vault unavailable: mitmproxy configuration unavailable"
	}
	effective, err := loadFastSandboxMitmproxyOptions(home, "credential vault unavailable", false)
	if err != nil {
		return err.Error()
	}
	if effective["ssl_insecure"] == true {
		return "credential vault rejects insecure upstream TLS mode"
	}
	return ""
}

// Emit only resolved vocabulary; operator values and selectors never enter this log.
func logFastSandboxInterception(profile string, mode fastSandboxInterceptionMode, infof func(string, ...any)) {
	if profile != constants.ProfileFastSandbox {
		return
	}
	// Only credential-bound restricts decrypted connections to HTTP/1.1.
	interception, protocols, source := "all", "unrestricted", "default"
	if mode.credentialBound {
		interception, protocols = "credential-bound", "http/1.1"
	}
	if mode.explicit {
		source = "explicit"
	} else if mode.deprecatedAlias {
		source = "legacy-alias"
	}
	infof("fast-sandbox interception resolved: mode=%s source=%s actions=v1 bound-host-protocols=%s", interception, source, protocols)
}
