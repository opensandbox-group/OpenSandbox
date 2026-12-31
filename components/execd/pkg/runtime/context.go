// Copyright 2025 The OpenSandbox Authors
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

package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"k8s.io/client-go/util/retry"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter"
	jupytersession "github.com/alibaba/opensandbox/execd/pkg/jupyter/session"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
)

// CreateContext provisions a kernel-backed session and returns its ID.
// Bash language uses Jupyter kernel like other languages; for pipe-based bash sessions use CreateBashSession (session API).
// It keeps retrying while Jupyter starts, until ctx is done.
func (c *Controller) CreateContext(ctx context.Context, req *CreateContextRequest) (string, error) {
	if c.baseURL == "" || len(c.jupyterTokens()) == 0 {
		return "", errJupyterNotConfigured
	}

	client, session, err := c.waitForJupyterContext(ctx, *req)
	if err != nil {
		return "", err
	}

	kernel := &jupyterKernel{
		kernelID: session.Kernel.ID,
		client:   client,
		language: req.Language,
	}
	c.storeJupyterKernel(session.ID, kernel)

	return session.ID, nil
}

func (c *Controller) DeleteContext(session string) error {
	return c.deleteSessionAndCleanup(session)
}

func (c *Controller) GetContext(session string) (CodeContext, error) {
	kernel := c.getJupyterKernel(session)
	if kernel == nil {
		return CodeContext{}, ErrContextNotFound
	}
	return CodeContext{
		ID:       session,
		Language: kernel.language,
	}, nil
}

func (c *Controller) ListContext(language string) ([]CodeContext, error) {
	switch language {
	case Command.String(), BackgroundCommand.String(), SQL.String():
		return nil, fmt.Errorf("%w context operation: %s", ErrUnsupportedLanguage, language)
	case "":
		return c.listAllContexts()
	default:
		return c.listLanguageContexts(Language(language))
	}
}

func (c *Controller) DeleteLanguageContext(language Language) error {
	contexts, err := c.listLanguageContexts(language)
	if err != nil {
		return err
	}

	seen := make(map[string]struct{})
	for _, context := range contexts {
		if _, ok := seen[context.ID]; ok {
			continue
		}
		seen[context.ID] = struct{}{}

		if err := c.deleteSessionAndCleanup(context.ID); err != nil {
			return fmt.Errorf("error deleting context %s: %w", context.ID, err)
		}
	}
	return nil
}

func (c *Controller) deleteSessionAndCleanup(session string) error {
	kernel := c.getJupyterKernel(session)
	if kernel == nil {
		return ErrContextNotFound
	}
	client := kernel.client
	if client == nil {
		client = c.jupyterClient()
	}
	// A session Jupyter no longer has (e.g. after a Jupyter restart) is
	// already deleted; drop the stale entry instead of failing forever.
	if err := client.DeleteSession(session); err != nil && !errors.Is(err, jupytersession.ErrSessionNotFound) {
		return err
	}
	c.defaultSessionMu.Lock()
	c.jupyterClientMap.Delete(session)
	c.deleteDefaultSessionByID(session)
	c.defaultSessionMu.Unlock()
	kernel.markDeletedAndDisconnect()
	return nil
}

func (c *Controller) newContextID() string {
	return strings.ReplaceAll(uuid.New().String(), "-", "")
}

func (c *Controller) newIpynbPath(sessionID, cwd string) (string, error) {
	resolvedCwd, err := pathutil.ExpandPath(cwd)
	if err != nil {
		return "", err
	}
	if cwd != "" {
		err := os.MkdirAll(resolvedCwd, os.ModePerm)
		if err != nil {
			return "", err
		}
	}

	return filepath.Join(resolvedCwd, fmt.Sprintf("%s.ipynb", sessionID)), nil
}

// createDefaultLanguageJupyterContext prewarms a session for stateless execution.
func (c *Controller) createDefaultLanguageJupyterContext(ctx context.Context, language Language) error {
	if c.getDefaultLanguageSession(language) != "" {
		return nil
	}
	if c.baseURL == "" || len(c.jupyterTokens()) == 0 {
		return errJupyterNotConfigured
	}

	client, session, err := c.waitForJupyterContext(ctx, CreateContextRequest{Language: language})
	if err != nil {
		return err
	}

	kernel := &jupyterKernel{
		kernelID: session.Kernel.ID,
		client:   client,
		language: language,
	}
	if !c.storeDefaultJupyterKernel(session.ID, kernel) {
		// A concurrent request set the default first; drop this extra session.
		if err := client.DeleteSession(session.ID); err != nil {
			log.Warn("jupyter: delete extra default session %s: %v", session.ID, err)
		}
	}
	return nil
}

// waitForJupyterContext retries createJupyterContext while Jupyter starts. It
// stops on success, on missing configuration, or once ctx is done.
func (c *Controller) waitForJupyterContext(ctx context.Context, req CreateContextRequest) (*jupyter.Client, *jupytersession.Session, error) {
	var (
		client  *jupyter.Client
		session *jupytersession.Session
	)
	err := retry.OnError(kernelWaitingBackoff, func(err error) bool {
		if ctx.Err() != nil || errors.Is(err, errJupyterNotConfigured) || errors.Is(err, ErrUnsupportedLanguage) ||
			errors.Is(err, ErrInvalidContextCwd) {
			return false
		}
		log.Error("jupyter: create context failed, retrying: %v", err)
		return true
	}, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		client, session, err = c.createJupyterContext(req)
		return err
	})
	return client, session, err
}

func (c *Controller) createJupyterContext(request CreateContextRequest) (*jupyter.Client, *jupytersession.Session, error) {
	tokens := c.jupyterTokens()
	if c.baseURL == "" || len(tokens) == 0 {
		return nil, nil, errJupyterNotConfigured
	}

	var (
		client *jupyter.Client
		kernel string
		err    error
	)
	var unsupported error
	for _, token := range tokens {
		candidateClient := c.jupyterClientWithToken(token)
		kernel, err = c.searchKernel(candidateClient, request.Language)
		if err == nil {
			client = candidateClient
			break
		}
		if errors.Is(err, ErrUnsupportedLanguage) {
			unsupported = err
		}
	}
	if err != nil {
		// A token that reached Jupyter and found no matching kernel is more
		// telling than a later stale token's auth failure.
		if unsupported != nil {
			return nil, nil, unsupported
		}
		return nil, nil, err
	}

	sessionID := c.newContextID()
	ipynb, err := c.newIpynbPath(sessionID, request.Cwd)
	if err != nil {
		return nil, nil, fmt.Errorf("%w %q: %w", ErrInvalidContextCwd, request.Cwd, err)
	}

	jupyterSession, err := client.CreateSession(sessionID, ipynb, kernel)
	if err != nil {
		return nil, nil, err
	}

	if err := kernelListed(client, jupyterSession.Kernel.ID); err != nil {
		// The caller retries with a new session; do not leave this one behind.
		if deleteErr := client.DeleteSession(jupyterSession.ID); deleteErr != nil {
			log.Warn("jupyter: delete session %s after failed create: %v", jupyterSession.ID, deleteErr)
		}
		return nil, nil, err
	}

	return client, jupyterSession, nil
}

func kernelListed(client *jupyter.Client, kernelID string) error {
	kernels, err := client.ListKernels()
	if err != nil {
		return err
	}
	for _, k := range kernels {
		if k.ID == kernelID {
			return nil
		}
	}
	return errors.New("kernel not found")
}

func (c *Controller) storeJupyterKernel(sessionID string, kernel *jupyterKernel) {
	c.jupyterClientMap.Store(sessionID, kernel)
}

// storeDefaultJupyterKernel stores kernel as the default for its language. It
// stores nothing and reports false when the language already has a default.
func (c *Controller) storeDefaultJupyterKernel(sessionID string, kernel *jupyterKernel) bool {
	c.defaultSessionMu.Lock()
	defer c.defaultSessionMu.Unlock()

	if c.getDefaultLanguageSession(kernel.language) != "" {
		return false
	}
	c.storeJupyterKernel(sessionID, kernel)
	c.defaultLanguageSessions.Store(kernel.language, sessionID)
	return true
}

func (c *Controller) jupyterClient() *jupyter.Client {
	return c.jupyterClientWithToken(c.jupyterToken())
}

// jupyterRequestTimeout bounds each Jupyter REST call so a server that accepts
// connections but never answers cannot stall context creation. It leaves room
// for POST /api/sessions, which starts the kernel. Kernel execution uses a
// websocket and is not affected.
var jupyterRequestTimeout = 30 * time.Second

func (c *Controller) jupyterClientWithToken(token string) *jupyter.Client {
	httpClient := &http.Client{
		Timeout: jupyterRequestTimeout,
		Transport: &jupyter.AuthTransport{
			Token: token,
			Base:  http.DefaultTransport,
		},
	}

	return jupyter.NewClient(c.baseURL,
		jupyter.WithToken(token),
		jupyter.WithHTTPClient(httpClient))
}

func (c *Controller) getDefaultLanguageSession(language Language) string {
	if v, ok := c.defaultLanguageSessions.Load(language); ok {
		if session, ok := v.(string); ok {
			return session
		}
	}
	return ""
}

func (c *Controller) deleteDefaultSessionByID(sessionID string) {
	c.defaultLanguageSessions.Range(func(key, value any) bool {
		if s, ok := value.(string); ok && s == sessionID {
			c.defaultLanguageSessions.Delete(key)
		}
		return true
	})
}

func (c *Controller) listAllContexts() ([]CodeContext, error) {
	contexts := make([]CodeContext, 0)
	seen := make(map[string]struct{})

	c.jupyterClientMap.Range(func(key, value any) bool {
		session, _ := key.(string)
		if kernel, ok := value.(*jupyterKernel); ok && kernel != nil {
			contexts = append(contexts, CodeContext{ID: session, Language: kernel.language})
			seen[session] = struct{}{}
		}
		return true
	})

	c.defaultLanguageSessions.Range(func(key, value any) bool {
		lang, _ := key.(Language)
		session, _ := value.(string)
		if session == "" {
			return true
		}
		if _, exists := seen[session]; exists {
			return true
		}
		contexts = append(contexts, CodeContext{ID: session, Language: lang})
		return true
	})

	return contexts, nil
}

func (c *Controller) listLanguageContexts(language Language) ([]CodeContext, error) {
	contexts := make([]CodeContext, 0)
	seen := make(map[string]struct{})

	c.jupyterClientMap.Range(func(key, value any) bool {
		session, _ := key.(string)
		if kernel, ok := value.(*jupyterKernel); ok && kernel != nil && kernel.language == language {
			contexts = append(contexts, CodeContext{ID: session, Language: language})
			seen[session] = struct{}{}
		}
		return true
	})

	if defaultContext := c.getDefaultLanguageSession(language); defaultContext != "" {
		if _, exists := seen[defaultContext]; !exists {
			contexts = append(contexts, CodeContext{ID: defaultContext, Language: language})
		}
	}

	return contexts, nil
}
