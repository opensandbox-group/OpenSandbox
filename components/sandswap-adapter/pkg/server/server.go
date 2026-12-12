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

// Package server wires the execd-compatible routes of every sandbox.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/auth"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/commandlog"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/config"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/execd"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/sandswap"
)

// Options are the collaborators of one adapter process.
type Options struct {
	Config   *config.Config
	Client   *sandswap.Client
	Verifier *auth.Verifier
	Store    *commandlog.Store
	Log      logger.Logger
}

// Server is the HTTP front of the adapter.
type Server struct {
	handler http.Handler
	http    *http.Server
	log     logger.Logger
}

type sandboxKey struct{}

// New builds the route table.
func New(opts *Options) *Server {
	handlers := execd.NewHandlers(&execd.Deps{
		Client:             opts.Client,
		Store:              opts.Store,
		RecordsDir:         opts.Config.SandboxRecordsDir,
		SyncExecCap:        time.Duration(opts.Config.SyncExecCapSeconds) * time.Second,
		ExecMargin:         time.Duration(opts.Config.ExecMarginSeconds) * time.Second,
		PollInterval:       opts.Config.PollInterval,
		MaxBackgroundLease: time.Duration(opts.Config.MaxBackgroundLeaseSeconds) * time.Second,
		MaxUploadBytes:     opts.Config.MaxUploadBytes,
		Log:                opts.Log,
	})
	log := opts.Log

	// protect validates the sandbox id and the execd token, then hands the
	// SandFS id to the handler; ping/ready stay open like execd's.
	protected := func(next func(http.ResponseWriter, *http.Request, string, string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			sandboxID := r.PathValue("id")
			sandfsID, err := auth.SandfsID(sandboxID)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, execd.ErrorBody{Code: execd.CodeInvalidRequest, Message: err.Error()})
				return
			}
			if opts.Verifier != nil && !opts.Verifier.Verify(sandboxID, r.Header.Get("X-EXECD-ACCESS-TOKEN")) {
				log.Warnf("rejected execd request without a valid token for %s", sandboxID)
				writeJSON(w, http.StatusUnauthorized, execd.ErrorBody{Code: "UNAUTHORIZED", Message: "missing or invalid X-EXECD-ACCESS-TOKEN"})
				return
			}
			next(w, r.WithContext(context.WithValue(r.Context(), sandboxKey{}, sandfsID)), sandboxID, sandfsID)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /sandboxes/{id}/ping", func(w http.ResponseWriter, r *http.Request) {
		if _, err := auth.SandfsID(r.PathValue("id")); err != nil {
			writeJSON(w, http.StatusBadRequest, execd.ErrorBody{Code: execd.CodeInvalidRequest, Message: err.Error()})
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /sandboxes/{id}/ready", func(w http.ResponseWriter, r *http.Request) {
		sandboxID := r.PathValue("id")
		if _, err := auth.SandfsID(sandboxID); err != nil {
			writeJSON(w, http.StatusBadRequest, execd.ErrorBody{Code: execd.CodeInvalidRequest, Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"initialized": true, "sandboxId": sandboxID})
	})

	mux.HandleFunc("POST /sandboxes/{id}/command", protected(handlers.RunCommand))
	mux.HandleFunc("DELETE /sandboxes/{id}/command", protected(func(w http.ResponseWriter, r *http.Request, _, sandfsID string) {
		handlers.Interrupt(w, r, sandfsID)
	}))
	// /command/status/{id} and /command/{id}/logs are both two-segment under
	// /command and Go's mux cannot tell them apart, so one pattern dispatches.
	// Adapter-issued command ids never equal "status".
	mux.HandleFunc("GET /sandboxes/{id}/command/{a}/{b}", protected(func(w http.ResponseWriter, r *http.Request, _, sandfsID string) {
		first, second := r.PathValue("a"), r.PathValue("b")
		switch {
		case first == "status":
			handlers.CommandStatus(w, r, sandfsID, second)
		case second == "logs":
			handlers.CommandLogs(w, r, sandfsID, first)
		default:
			writeJSON(w, http.StatusNotFound, execd.ErrorBody{Code: execd.CodeInvalidRequest, Message: "unknown command route"})
		}
	}))
	mux.HandleFunc("GET /sandboxes/{id}/files/info", protected(func(w http.ResponseWriter, r *http.Request, _, sandfsID string) {
		handlers.FilesInfo(w, r, sandfsID)
	}))
	mux.HandleFunc("DELETE /sandboxes/{id}/files", protected(func(w http.ResponseWriter, r *http.Request, _, sandfsID string) {
		handlers.RemoveFiles(w, r, sandfsID)
	}))
	mux.HandleFunc("POST /sandboxes/{id}/files/mv", protected(func(w http.ResponseWriter, r *http.Request, _, sandfsID string) {
		handlers.RenameFiles(w, r, sandfsID)
	}))
	mux.HandleFunc("POST /sandboxes/{id}/files/permissions", protected(func(w http.ResponseWriter, r *http.Request, sandboxID, sandfsID string) {
		handlers.ChmodFiles(w, r, sandboxID, sandfsID)
	}))
	mux.HandleFunc("POST /sandboxes/{id}/files/upload", protected(func(w http.ResponseWriter, r *http.Request, _, sandfsID string) {
		handlers.UploadFile(w, r, sandfsID)
	}))
	mux.HandleFunc("GET /sandboxes/{id}/files/download", protected(func(w http.ResponseWriter, r *http.Request, _, sandfsID string) {
		handlers.DownloadFile(w, r, sandfsID)
	}))
	mux.HandleFunc("GET /sandboxes/{id}/directories/list", protected(func(w http.ResponseWriter, r *http.Request, _, sandfsID string) {
		handlers.ListDirectory(w, r, sandfsID)
	}))
	mux.HandleFunc("POST /sandboxes/{id}/directories", protected(func(w http.ResponseWriter, r *http.Request, _, sandfsID string) {
		handlers.MakeDirs(w, r, sandfsID)
	}))
	mux.HandleFunc("DELETE /sandboxes/{id}/directories", protected(func(w http.ResponseWriter, r *http.Request, _, sandfsID string) {
		handlers.RemoveDirs(w, r, sandfsID)
	}))

	// Everything execd offers that Sandswap cannot honor answers 501 with a
	// named reason instead of a vague 404. The catch-all covers the rest.
	unsupported := map[string]string{
		"policy":           "runtime network policy",
		"credential-vault": "the credential vault",
		"session":          "persistent shell sessions",
		"pty":              "interactive terminals",
		"code":             "Jupyter code execution",
		"metrics":          "sandbox metrics",
		"proxy":            "inbound ports",
		"files/search":     "file search",
		"files/replace":    "in-place content replace",
		"v1/isolated":      "isolated sessions",
		"v1/filesystem":    "filesystem identity selection",
		"internal/init":    "runtime init",
	}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for prefix, feature := range unsupported {
			mux.HandleFunc(fmt.Sprintf("%s /sandboxes/{id}/%s", method, prefix), notSupported(feature))
			mux.HandleFunc(fmt.Sprintf("%s /sandboxes/{id}/%s/", method, prefix), notSupported(feature))
		}
		mux.HandleFunc(method+" /sandboxes/{id}/", notSupported("this execd operation"))
	}

	return &Server{
		handler: mux,
		http: &http.Server{
			Handler:           mux,
			Addr:              opts.Config.ListenAddr,
			ReadHeaderTimeout: 30 * time.Second,
			// Commands stream for as long as they run.
			ReadTimeout: 0,
			IdleTimeout: 120 * time.Second,
		},
		log: log,
	}
}

// Handler exposes the route table (for tests and custom servers).
func (s *Server) Handler() http.Handler { return s.handler }

func notSupported(feature string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotImplemented, execd.ErrorBody{
			Code:    execd.CodeNotSupported,
			Message: fmt.Sprintf("%s is not supported by the sandswap runtime", feature),
		})
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// ListenAndServe runs until ctx is cancelled, then drains in-flight requests.
func (s *Server) ListenAndServe(ctx context.Context) error {
	listener, err := net.Listen("tcp", s.http.Addr)
	if err != nil {
		return err
	}
	s.log.Infof("sandswap-adapter listening on %s", s.http.Addr)
	errCh := make(chan error, 1)
	go func() { errCh <- s.http.Serve(listener) }()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.http.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
