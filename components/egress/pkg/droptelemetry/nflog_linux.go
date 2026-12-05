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

//go:build linux

package droptelemetry

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/florianl/go-nflog/v2"
)

func Bind(ctx context.Context, c Config, onPacket func(Packet), onError func(error)) (func(), error) {
	nf, err := nflog.Open(&nflog.Config{Group: c.Group, Copymode: nflog.CopyPacket, Bufsize: 128, QThresh: 1, Timeout: 10})
	if err != nil {
		return nil, err
	}
	receiveCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	var stoppedOnce sync.Once
	signalStopped := func() { stoppedOnce.Do(func() { close(stopped) }) }
	err = nf.RegisterWithErrorFunc(receiveCtx, func(a nflog.Attribute) int {
		signalStopped()
		if receiveCtx.Err() != nil {
			return 1
		}
		dispatchNFLOGAttribute(a, onPacket, onError)
		return 0
	}, func(e error) int {
		signalStopped()
		if receiveCtx.Err() != nil {
			cancel()
			return 1
		}
		var netErr net.Error
		if errors.Is(e, net.ErrClosed) || errors.Is(e, os.ErrClosed) || errors.Is(e, syscall.EBADF) ||
			errors.Is(e, os.ErrDeadlineExceeded) || (errors.As(e, &netErr) && netErr.Timeout()) {
			onError(terminalReceiveError{err: e})
			cancel()
			return 1
		}
		onError(e)
		return 0
	})
	if err != nil {
		cancel()
		_ = nf.Close()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			timer := time.NewTimer(time.Second)
			defer timer.Stop()
			// Callbacks follow go-nflog's background WaitGroup.Add, ordering it before Close's Wait.
			// The timeout lacks that ordering; avoid sink I/O here so a wedged logger cannot block Close.
			select {
			case <-stopped:
			case <-timer.C:
			}
			_ = nf.Close()
		})
	}, nil
}

func dispatchNFLOGAttribute(a nflog.Attribute, onPacket func(Packet), onError func(error)) {
	if a.Prefix == nil {
		return
	}
	var payload []byte
	if a.Payload != nil {
		payload = *a.Payload
	}
	p, matched, ok := DecodeNFLOG(*a.Prefix, payload)
	if !matched {
		return
	}
	if !ok {
		onError(errDecodePacket)
		return
	}
	onPacket(p)
}

func isOverrunError(err error) bool {
	return errors.Is(err, syscall.ENOBUFS)
}
