/*
Maddy Mail Server - Composable all-in-one email server.
Copyright © 2026 Maddy Mail Server contributors

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/

// Package adminapi implements the authenticated HTTP management interface
// for online domain and alias administration.
package adminapi

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/foxcpp/maddy/framework/config"
	modconfig "github.com/foxcpp/maddy/framework/config/module"
	configtls "github.com/foxcpp/maddy/framework/config/tls"
	"github.com/foxcpp/maddy/framework/container"
	"github.com/foxcpp/maddy/framework/log"
	"github.com/foxcpp/maddy/framework/module"
	"github.com/foxcpp/maddy/framework/module/modules"
	"github.com/foxcpp/maddy/framework/resource/netresource"
	"github.com/foxcpp/maddy/internal/directory"
)

const modName = "adminapi"

// Endpoint is the top-level adminapi endpoint module.
type Endpoint struct {
	addrs    []string
	stateDir string
	logger   *log.Logger

	dir       *directory.Directory
	tokens    map[string]struct{}
	tlsConfig *tls.Config
	handler   http.Handler
	server    http.Server
	endpoints []config.Endpoint

	listenersWg sync.WaitGroup
}

func New(c *container.C, modName string, addrs []string) (container.LifetimeModule, error) {
	return &Endpoint{
		addrs:    addrs,
		stateDir: c.Config.StateDirectory,
		logger:   c.DefaultLogger.Sublogger(modName),
		tokens:   make(map[string]struct{}),
	}, nil
}

func (e *Endpoint) Name() string {
	return modName
}

func (e *Endpoint) InstanceName() string {
	return modName
}

func (e *Endpoint) Configure(_ []string, cfg *config.Map) error {
	var adminToken string
	var tokenFile string
	var tokenValues []string
	var directoryTable module.Table

	cfg.String("admin_token", false, false, "", &adminToken)
	cfg.String("admin_token_file", false, false, "", &tokenFile)
	cfg.StringList("admin_tokens", false, false, nil, &tokenValues)
	cfg.Bool("debug", true, false, &e.logger.Debug)
	modconfig.Table(cfg, "directory", false, true, nil, &directoryTable)
	cfg.Custom("tls", true, false, nil, configtls.TLSDirective, &e.tlsConfig)

	if _, err := cfg.Process(); err != nil {
		return err
	}

	e.dir, _ = directoryTable.(*directory.Directory)
	if e.dir == nil {
		return fmt.Errorf("%s: directory reference must be a table.directory module", modName)
	}

	addToken := func(token string) {
		token = strings.TrimSpace(token)
		if token != "" {
			e.tokens[token] = struct{}{}
		}
	}
	addToken(adminToken)
	for _, token := range tokenValues {
		addToken(token)
	}
	if tokenFile != "" {
		if !filepath.IsAbs(tokenFile) {
			tokenFile = filepath.Join(e.stateDir, tokenFile)
		}
		contents, err := os.ReadFile(tokenFile)
		if err != nil {
			return fmt.Errorf("%s: read admin_token_file: %w", modName, err)
		}
		for _, line := range strings.Split(string(contents), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			addToken(line)
		}
	}

	if len(e.tokens) == 0 {
		return fmt.Errorf("%s: configure admin_token, admin_tokens or admin_token_file", modName)
	}

	e.handler = NewHandler(e.dir, tokenSet(e.tokens), e.logger)
	e.server.Handler = e.handler
	e.server.ReadHeaderTimeout = 10 * time.Second
	e.server.ReadTimeout = 30 * time.Second
	e.server.WriteTimeout = 30 * time.Second
	e.server.IdleTimeout = 60 * time.Second

	for _, addr := range e.addrs {
		endpoint, err := config.ParseEndpoint(addr)
		if err != nil {
			return fmt.Errorf("%s: malformed endpoint %q: %w", modName, addr, err)
		}
		if endpoint.IsTLS() && e.tlsConfig == nil {
			return fmt.Errorf("%s: TLS endpoint requires a tls block", modName)
		}
		if !endpoint.IsTLS() && endpoint.Network() == "tcp" && !isLoopbackHost(endpoint.Host) {
			e.logger.Println("WARNING: admin API is exposed over plain HTTP; bind to loopback or configure TLS/reverse proxy to protect the admin token")
		}
		e.endpoints = append(e.endpoints, endpoint)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "localhost" || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (e *Endpoint) Start() error {
	for _, endpoint := range e.endpoints {
		listener, err := netresource.Listen(endpoint.Network(), endpoint.Address())
		if err != nil {
			if stopErr := e.Stop(); stopErr != nil {
				e.logger.Error("failed to stop after listener failure", stopErr)
			}
			return fmt.Errorf("%s: listen %s: %w", modName, endpoint.String(), err)
		}
		if endpoint.IsTLS() {
			listener = tls.NewListener(listener, e.tlsConfig)
		}

		e.listenersWg.Add(1)
		go func(listener net.Listener, endpoint config.Endpoint) {
			defer e.listenersWg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					e.logger.Msg("admin API server panic",
						"panic", recovered, "stack", string(debug.Stack()))
				}
			}()
			e.logger.Printf("admin API listening on %s", endpoint.String())
			if err := e.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				e.logger.Error("admin API serve failed", err, "endpoint", endpoint.String())
			}
		}(listener, endpoint)
	}
	return nil
}

func (e *Endpoint) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.server.Shutdown(ctx); err != nil {
		e.logger.Error("admin API graceful shutdown failed, closing", err)
		_ = e.server.Close()
	}
	e.listenersWg.Wait()
	return nil
}
func tokenSet(tokens map[string]struct{}) []string {
	result := make([]string, 0, len(tokens))
	for token := range tokens {
		result = append(result, token)
	}
	return result
}

// NewHandler builds the authenticated management HTTP handler.
func NewHandler(dir *directory.Directory, tokens []string, logger *log.Logger) http.Handler {
	if logger == nil {
		logger = log.DefaultLogger.Sublogger(modName)
	}
	allowed := make(map[string]struct{}, len(tokens))
	for _, token := range tokens {
		if strings.TrimSpace(token) != "" {
			allowed[token] = struct{}{}
		}
	}
	return &authHandler{
		next:   newMux(dir, logger),
		tokens: allowed,
		logger: logger,
	}
}

type authHandler struct {
	next   http.Handler
	tokens map[string]struct{}
	logger *log.Logger
}

func (h *authHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="maddy-admin", Basic realm="maddy-admin"`)
		writeError(w, http.StatusUnauthorized, "unauthorized", "valid administrator token is required")
		return
	}
	h.next.ServeHTTP(w, r)
}

func (h *authHandler) authorized(r *http.Request) bool {
	presented := ""
	if auth := r.Header.Get("Authorization"); auth != "" {
		if strings.HasPrefix(auth, "Bearer ") {
			presented = strings.TrimPrefix(auth, "Bearer ")
		} else if strings.HasPrefix(auth, "Basic ") {
			if _, password, ok := r.BasicAuth(); ok {
				presented = password
			}
		}
	}
	if presented == "" {
		presented = r.Header.Get("X-Admin-Token")
	}
	if presented == "" || len(h.tokens) == 0 {
		return false
	}
	for token := range h.tokens {
		if subtle.ConstantTimeCompare([]byte(presented), []byte(token)) == 1 {
			return true
		}
	}
	return false
}

func init() {
	modules.RegisterEndpoint(modName, New)
}
