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

// Package fakeenvd simulates first-time initialization and token checks in envd
// 0.8.0 for local tests. As in envd, every route is open until /init sets a
// token. It omits MMDS authorization and the file and process APIs.
package fakeenvd

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
)

const DefaultVersion = "0.8.0"

type Config struct {
	Version string
	// DropInitResponse applies /init and then closes the connection.
	DropInitResponse bool
	// IgnoreDefaultUser accepts /init without applying its default user.
	IgnoreDefaultUser bool
	// RestartAfterInit loses the token, user and environment once /init has replied.
	RestartAfterInit bool
}

type Server struct {
	cfg Config

	mu          sync.Mutex
	token       string
	defaultUser string
	envVars     map[string]string
	requests    []string
}

func New(cfg Config) *Server {
	if cfg.Version == "" {
		cfg.Version = DefaultVersion
	}
	return &Server{cfg: cfg}
}

// Requests returns the method and path of each request in arrival order.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *Server) EnvVars() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.envVars)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	route := r.Method + " " + r.URL.Path
	s.requests = append(s.requests, route)
	authorized := s.token == "" || r.Header.Get("X-Access-Token") == s.token
	switch {
	case route == "POST /init":
		s.init(w, r)
	case route == "GET /health":
		w.WriteHeader(http.StatusNoContent)
	case !authorized:
		w.WriteHeader(http.StatusUnauthorized)
	case route == "GET /metrics":
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) init(w http.ResponseWriter, r *http.Request) {
	// envd reports its version on every /init response, including errors.
	w.Header().Set("X-Envd-Version", s.cfg.Version)
	var req struct {
		AccessToken string            `json:"accessToken"`
		DefaultUser string            `json:"defaultUser"`
		EnvVars     map[string]string `json:"envVars"`
	}
	body, err := io.ReadAll(r.Body)
	if err == nil && len(body) > 0 {
		err = json.Unmarshal(body, &req)
	}
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// /init authenticates against the body. The first token is always accepted.
	if s.token != "" && req.AccessToken != s.token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	s.token = req.AccessToken
	if req.EnvVars != nil {
		s.envVars = req.EnvVars
	}
	if req.DefaultUser != "" && !s.cfg.IgnoreDefaultUser {
		s.defaultUser = req.DefaultUser
	}
	// envd falls back to root until it is given a user.
	w.Header().Set("X-Envd-Defaults", fmt.Sprintf(`{"user":%q,"fallback":%t}`, cmp.Or(s.defaultUser, "root"), s.defaultUser == ""))
	if s.cfg.DropInitResponse {
		panic(http.ErrAbortHandler)
	}
	if s.cfg.RestartAfterInit {
		s.token, s.defaultUser, s.envVars = "", "", nil
	}
	w.WriteHeader(http.StatusNoContent)
}
