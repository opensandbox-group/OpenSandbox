package checkpointagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// checkpointProcessArgs reads the workload command line recorded in the
// checkpoint's spec.dump.
//
// A restored container runs the already checkpointed process, and the published
// checkpoint image carries no OCI image config, so containerd cannot derive a
// command from the image the way it does for a normally pulled image. Publishing
// the recorded arguments lets the controller replay them on the restore Pod so
// the rebuilt container spec matches the checkpointed workload instead of
// failing with "no command specified".
//
// The value is optional restore metadata: a missing or unparsable spec.dump
// leaves it empty and does not fail the checkpoint.
func checkpointProcessArgs(checkpointDir string) []string {
	for _, candidate := range []string{
		filepath.Join(checkpointDir, "spec.dump"),
		filepath.Join(checkpointDir, "checkpoint", "spec.dump"),
	} {
		raw, err := os.ReadFile(candidate)
		if err != nil {
			continue
		}
		var spec struct {
			Process *struct {
				Args []string `json:"args"`
			} `json:"process"`
		}
		if err := json.Unmarshal(raw, &spec); err != nil || spec.Process == nil {
			return nil
		}
		args := make([]string, 0, len(spec.Process.Args))
		for _, arg := range spec.Process.Args {
			if strings.TrimSpace(arg) == "" && len(args) == 0 {
				return nil
			}
			args = append(args, arg)
		}
		if len(args) == 0 {
			return nil
		}
		return args
	}
	return nil
}
