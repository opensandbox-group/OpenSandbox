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

package mitmproxy

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/alibaba/opensandbox/internal/safego"
)

const (
	signerCAFDEnv    = "OPENSANDBOX_EGRESS_SIGNER_CA_FD"
	maxSignerCABytes = 64 << 10
)

type signerCAReport struct {
	reader *os.File
	ready  chan struct{}
	cert   []byte
	err    error
}

func newSignerCAReport() (*signerCAReport, *os.File, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	return &signerCAReport{reader: reader, ready: make(chan struct{})}, writer, nil
}

func (report *signerCAReport) start() {
	safego.Go(func() {
		defer close(report.ready)
		defer report.reader.Close()
		var header [4]byte
		if _, report.err = io.ReadFull(report.reader, header[:]); report.err != nil {
			return
		}
		size := binary.BigEndian.Uint32(header[:])
		if size == 0 || size > maxSignerCABytes {
			report.err = fmt.Errorf("invalid mitmproxy signer CA report size")
			return
		}
		cert := make([]byte, int(size))
		if _, report.err = io.ReadFull(report.reader, cert); report.err != nil {
			return
		}
		var extra [1]byte
		if n, err := report.reader.Read(extra[:]); n != 0 || err != io.EOF {
			report.err = fmt.Errorf("invalid trailing mitmproxy signer CA report data")
			return
		}
		report.cert = cert
	})
}

func (report *signerCAReport) close() {
	if report != nil {
		_ = report.reader.Close()
	}
}

// SignerCA returns the public CA held by this exact child, never a disk reread.
// The returned snapshot is owned by Running and must not be modified.
func (r *Running) SignerCA(ctx context.Context) ([]byte, error) {
	return r.signerCAAt(ctx, time.Now)
}

func (r *Running) signerCAAt(ctx context.Context, now func() time.Time) ([]byte, error) {
	if r == nil || r.signerCA == nil {
		return nil, fmt.Errorf("mitmproxy signer CA handoff is unavailable")
	}
	if err := ctx.Err(); err != nil {
		r.signerCA.close()
		return nil, err
	}
	report := r.signerCA
	select {
	case <-ctx.Done():
		report.close()
		return nil, ctx.Err()
	case <-report.ready:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if report.err != nil {
			return nil, fmt.Errorf("mitmproxy signer CA handoff failed: %w", report.err)
		}
		if _, err := parseSignerCertificateAt(report.cert, now()); err != nil {
			return nil, err
		}
		return report.cert, nil
	}
}
