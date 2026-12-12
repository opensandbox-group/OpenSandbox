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

// sandswap-adapter serves the execd HTTP contract for Sandswap sandboxes by
// translating it to the Sandswap gateway agent API. Sandswap tinyVMs are
// time-shared across sandboxes and run no execd, so the data plane lives here.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/internal/version"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/auth"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/commandlog"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/config"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/sandswap"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/server"
)

func main() {
	version.EchoVersion("OpenSandbox Sandswap Adapter")
	cfg, err := config.Parse()
	if err != nil {
		log := logger.MustNew(logger.Config{Level: "info"}).Named("opensandbox.sandswap-adapter")
		log.Errorf("invalid configuration: %v", err)
		os.Exit(2)
	}
	log := logger.MustNew(logger.Config{Level: cfg.LogLevel}).Named("opensandbox.sandswap-adapter")

	// A sync exec is clamped by Sandswap at SyncExecCap; the HTTP call must be
	// willing to wait longer than that plus the adapter margin.
	requestTimeout := cfg.RequestTimeout
	if minimum := time.Duration(cfg.SyncExecCapSeconds+cfg.ExecMarginSeconds+5) * time.Second; requestTimeout < minimum {
		requestTimeout = minimum
	}
	client, err := sandswap.New(cfg.AgentAPIURL, cfg.AgentAPIKey, cfg.CACertFile, requestTimeout)
	if err != nil {
		log.Errorf("%v", err)
		os.Exit(2)
	}
	var verifier *auth.Verifier
	if cfg.AuthKeyRingFile != "" {
		verifier, err = auth.NewVerifier(cfg.AuthKeyRingFile)
		if err != nil {
			log.Errorf("%v", err)
			os.Exit(2)
		}
	} else {
		log.Warnf("running without execd token verification (--allow-unauthenticated); never do this outside development")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store := commandlog.NewStore(cfg.LogBufferBytes)
	srv := server.New(&server.Options{Config: cfg, Client: client, Verifier: verifier, Store: store, Log: log})

	sweeperDone := make(chan struct{})
	go func() {
		defer close(sweeperDone)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if removed := store.Sweep(time.Now(), cfg.Retention); removed > 0 {
					log.Infof("dropped %d expired command records", removed)
				}
			}
		}
	}()

	if err := srv.ListenAndServe(ctx); err != nil {
		log.Errorf("server stopped: %v", err)
		os.Exit(1)
	}
	<-sweeperDone
	client.Close()
}
