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

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	vm_snapshot "github.com/alibaba/OpenSandbox/sandbox-k8s/test/vm_snapshot"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("acceptance-report", flag.ContinueOnError)
	flags.SetOutput(stderr)
	evidencePath := flags.String("evidence", "", "path to a JSON FullAcceptanceEvidence document")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *evidencePath == "" {
		fmt.Fprintln(stderr, "usage: acceptance-report --evidence PATH")
		return 2
	}

	file, err := os.Open(*evidencePath)
	if err != nil {
		fmt.Fprintf(stderr, "read evidence: %v\n", err)
		return 2
	}
	defer file.Close()

	var evidence *vm_snapshot.FullAcceptanceEvidence
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&evidence); err != nil || evidence == nil {
		if err == nil {
			err = errors.New("evidence must be a JSON object")
		}
		fmt.Fprintf(stderr, "decode evidence: %v\n", err)
		return 2
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values are not allowed")
		}
		fmt.Fprintf(stderr, "decode evidence: %v\n", err)
		return 2
	}

	report := vm_snapshot.SummarizeAcceptance(*evidence)
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		fmt.Fprintf(stderr, "write report: %v\n", err)
		return 2
	}
	if report.Status == "PASS" {
		return 0
	}
	return 1
}
