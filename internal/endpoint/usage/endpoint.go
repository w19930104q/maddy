/*
Maddy Mail Server - Composable all-in-one email server.
Copyright © 2019-2026 Max Mazurov <fox.cpp@disroot.org>, Maddy Mail Server contributors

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

// Package usage implements the HTTP usage query endpoint.
package usage

import (
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/foxcpp/maddy/framework/config"
	modconfig "github.com/foxcpp/maddy/framework/config/module"
	"github.com/foxcpp/maddy/framework/container"
	"github.com/foxcpp/maddy/framework/log"
	"github.com/foxcpp/maddy/framework/module"
	"github.com/foxcpp/maddy/framework/module/modules"
	"github.com/foxcpp/maddy/framework/resource/netresource"
	usageapi "github.com/foxcpp/maddy/internal/usage"
)

const modName = "usage"

// Endpoint is the configurable HTTP listener for account and domain usage.
type Endpoint struct {
	modName string
	addrs   []string

	store    module.Storage
	provider module.UsageProvider
	policy   usageapi.Policy

	token  string
	logger *log.Logger

	endpoints []config.Endpoint
	server    *http.Server
	handler   http.Handler

	listenersWg sync.WaitGroup
}

// New creates a usage endpoint instance.
func New(c *container.C, modName string, addrs []string) (container.LifetimeModule, error) {
	return &Endpoint{
		modName: modName,
		addrs:   addrs,
		logger:  c.DefaultLogger.Sublogger(modName),
		policy:  usageapi.NewPolicy(),
	}, nil
}

// Configure parses the endpoint block and wires the storage usage provider.
func (e *Endpoint) Configure(_ []string, cfg *config.Map) error {
	cfg.Custom("storage", false, true, nil, modconfig.StorageDirective, &e.store)
	cfg.Callback("quota", func(_ *config.Map, node config.Node) error {
		return usageapi.ParseQuotaDirective(node, &e.policy)
	})
	cfg.String("auth_token", false, false, "", &e.token)
	cfg.Bool("debug", true, false, &e.logger.Debug)
	if _, err := cfg.Process(); err != nil {
		return err
	}

	provider, ok := e.store.(module.UsageProvider)
	if !ok {
		return fmt.Errorf("%s: storage module %s does not implement usage queries",
			modName, module.DisplayName(e.store))
	}
	e.provider = provider

	if len(e.addrs) == 0 {
		return errors.New(modName + ": at least one listen address is required")
	}

	for _, addr := range e.addrs {
		endp, err := config.ParseEndpoint(addr)
		if err != nil {
			return fmt.Errorf("%s: malformed endpoint %q: %w", modName, addr, err)
		}
		if endp.IsTLS() {
			return errors.New(modName + ": TLS endpoints are not supported; bind to loopback or use a TLS reverse proxy")
		}
		e.endpoints = append(e.endpoints, endp)
	}

	e.handler = newHandler(e.provider, &e.policy, e.token, e.logger, time.Now)
	e.server = &http.Server{
		Handler:           e.handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	return nil
}

// Name implements module.Module.
func (e *Endpoint) Name() string {
	return e.modName
}

// InstanceName implements module.Module.
func (e *Endpoint) InstanceName() string {
	return e.modName
}

// Start begins listening on all configured addresses.
func (e *Endpoint) Start() error {
	for _, endp := range e.endpoints {
		listener, err := netresource.Listen(endp.Network(), endp.Address())
		if err != nil {
			if stopErr := e.Stop(); stopErr != nil {
				e.logger.Error("failed to stop after listen failure", stopErr)
			}
			return fmt.Errorf("%s: %w", modName, err)
		}

		e.listenersWg.Add(1)
		go func() {
			defer e.listenersWg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					e.logger.Msg("usage HTTP listener panic", "panic", recovered, "stack", string(debug.Stack()))
				}
			}()
			e.logger.Println("listening on", endp.String())
			if err := e.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				e.logger.Error("serve failed", err, "endpoint", endp.String())
			}
		}()
	}
	return nil
}

// Stop closes the HTTP server and waits for listener goroutines.
func (e *Endpoint) Stop() error {
	if e.server != nil {
		if err := e.server.Close(); err != nil {
			return err
		}
	}
	e.listenersWg.Wait()
	return nil
}

func init() {
	modules.RegisterEndpoint(modName, New)
}
