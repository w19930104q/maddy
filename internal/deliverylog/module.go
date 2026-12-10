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

package deliverylog

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/foxcpp/maddy/framework/config"
	"github.com/foxcpp/maddy/framework/container"
	"github.com/foxcpp/maddy/framework/log"
	"github.com/foxcpp/maddy/framework/module"
	"github.com/foxcpp/maddy/framework/module/modules"
)

const ModuleName = "delivery_log"

var errModuleNotConfigured = errors.New("delivery_log: module is not configured")

// Sink accepts privacy-safe delivery records from a message pipeline.
type Sink interface {
	Submit(record *Record)
}

// Module is the configurable delivery-log module and query backend.
type Module struct {
	instName string
	log      *log.Logger
	opts     Options
	store    *Store
}

// NewModule constructs a delivery_log module instance.
func NewModule(c *container.C, modName, instName string) (module.Module, error) {
	logger := c.DefaultLogger.Sublogger(ModuleName)
	if modName != "" && modName != ModuleName {
		logger = c.DefaultLogger.Sublogger(modName)
	}
	return &Module{
		instName: instName,
		log:      logger,
		opts:     DefaultOptions(),
	}, nil
}

// Configure parses module directives and opens the persistent store.
func (m *Module) Configure(_ []string, cfg *config.Map) error {
	m.opts = DefaultOptions()
	defaultPath := filepath.Join(config.StateDirectory, "delivery-log.db")
	cfg.String("path", false, false, defaultPath, &m.opts.Path)
	cfg.Int("max_messages", false, false, m.opts.MaxMessages, &m.opts.MaxMessages)
	cfg.Int("queue_size", false, false, m.opts.QueueSize, &m.opts.QueueSize)
	cfg.Int("batch_size", false, false, m.opts.BatchSize, &m.opts.BatchSize)
	cfg.Duration("flush_interval", false, false, m.opts.FlushInterval, &m.opts.FlushInterval)
	cfg.Bool("debug", true, false, &m.log.Debug)
	if _, err := cfg.Process(); err != nil {
		return err
	}
	if m.opts.MaxMessages < 1 {
		return config.NodeErr(cfg.Block, "max_messages must be at least 1")
	}
	if m.opts.FlushInterval < time.Millisecond {
		return config.NodeErr(cfg.Block, "flush_interval must be at least 1ms")
	}

	store, err := Open(m.opts, m.log)
	if err != nil {
		return err
	}
	m.store = store
	return nil
}

// Start begins asynchronous persistence.
func (m *Module) Start() error {
	if m.store == nil {
		return errModuleNotConfigured
	}
	m.store.Start()
	return nil
}

// Stop flushes pending records and closes the database.
func (m *Module) Stop() error {
	if m.store == nil {
		return nil
	}
	return m.store.Close()
}

// Submit implements Sink.
func (m *Module) Submit(record *Record) {
	if m.store != nil {
		m.store.Submit(record)
	}
}

// Query searches the configured database.
func (m *Module) Query(ctx context.Context, q Query) ([]Message, int, error) {
	if m.store == nil {
		return nil, 0, errModuleNotConfigured
	}
	return m.store.Query(ctx, q)
}

// Name returns the registered module name.
func (m *Module) Name() string {
	return ModuleName
}

// InstanceName returns the configured instance name.
func (m *Module) InstanceName() string {
	return m.instName
}

func init() {
	modules.Register(ModuleName, NewModule)
}
