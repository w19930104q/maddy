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

package directory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/foxcpp/maddy/framework/log"
	"github.com/foxcpp/maddy/framework/module"
)

const ModName = "table.directory"

// Directory is the persistent online directory and a module.Table /
// module.MultiTable implementation for the message pipeline.
type Directory struct {
	modName  string
	instName string
	stateDir string
	path     string
	logger   *log.Logger

	// writeMu serializes read-modify-write transactions and file replacement.
	// Reads use the atomic snapshot and do not take this lock.
	writeMu sync.Mutex
	snap    atomic.Pointer[Snapshot]
}

// NewDirectory creates a Directory backed by path and loads its persisted
// state. It is primarily intended for tests and direct API wiring.
func NewDirectory(path string, logger *log.Logger) (*Directory, error) {
	if logger == nil {
		logger = log.DefaultLogger.Sublogger(ModName)
	}
	d := &Directory{
		modName:  ModName,
		instName: "directory",
		path:     path,
		logger:   logger,
	}
	if err := d.load(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *Directory) Name() string {
	return d.modName
}

func (d *Directory) InstanceName() string {
	return d.instName
}

// Snapshot returns the current immutable routing index.
func (d *Directory) Snapshot() *Snapshot {
	return d.snap.Load()
}

func (d *Directory) load() error {
	state, err := readState(d.path)
	if err != nil {
		return fmt.Errorf("%s: load %s: %w", ModName, d.path, err)
	}
	snapshot, err := buildSnapshot(state)
	if err != nil {
		return fmt.Errorf("%s: validate persisted state: %w", ModName, err)
	}
	d.snap.Store(snapshot)
	d.logger.Printf("loaded directory state: %d domains, %d aliases",
		len(state.Domains), len(state.Aliases))
	return nil
}

func readState(path string) (*State, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return newState(), nil
	}
	if err != nil {
		return nil, err
	}

	state := newState()
	if err := json.Unmarshal(data, state); err != nil {
		return nil, fmt.Errorf("parse JSON: %w", err)
	}
	if state.Domains == nil {
		state.Domains = make(map[string]*Domain)
	}
	if state.Aliases == nil {
		state.Aliases = make(map[string]*Alias)
	}
	if state.Revision == 0 {
		state.Revision = 1
	}
	if err := canonicalizeState(state); err != nil {
		return nil, err
	}
	return state, nil
}

func canonicalizeState(state *State) error {
	domains := make(map[string]*Domain, len(state.Domains))
	for rawKey, domain := range state.Domains {
		if domain == nil {
			return invalidError("domain record %q is nil", rawKey)
		}
		name, err := NormalizeDomain(domain.Name)
		if err != nil {
			return err
		}
		if _, exists := domains[name]; exists {
			return conflictError("duplicate domain after normalization: %q", name)
		}
		domain.Name = name
		domains[name] = domain
	}
	state.Domains = domains

	aliases := make(map[string]*Alias, len(state.Aliases))
	for rawKey, alias := range state.Aliases {
		if alias == nil {
			return invalidError("alias record %q is nil", rawKey)
		}
		keySource := alias.Address
		if keySource == "" {
			keySource = rawKey
		}
		key, err := NormalizeAlias(keySource, "")
		if err != nil {
			return err
		}
		target, err := NormalizeAccount(alias.Target, "")
		if err != nil {
			return err
		}
		if _, exists := aliases[key]; exists {
			return conflictError("duplicate alias after normalization: %q", key)
		}
		alias.Address = key
		alias.Target = target
		alias.Domain = DomainOfAddress(key)
		alias.Wildcard = isCatchAllKey(key)
		aliases[key] = alias
	}
	state.Aliases = aliases
	return nil
}

// mutate runs fn against a private copy of the current state. The resulting
// state is validated, durably replaced and only then published to readers.
// The write lock makes concurrent modifications linearizable in the order
// in which transactions acquire it.
func (d *Directory) mutate(fn func(*State) error) (*Snapshot, error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	current := d.snap.Load()
	next := cloneState(current.state)
	next.Revision = current.state.Revision + 1

	if err := fn(next); err != nil {
		return nil, err
	}

	snapshot, err := buildSnapshot(next)
	if err != nil {
		return nil, err
	}
	if err := writeStateAtomic(d.path, next); err != nil {
		return nil, newError(KindPersistence, "persist directory state: %v", err)
	}
	d.snap.Store(snapshot)
	return snapshot, nil
}

func writeStateAtomic(path string, state *State) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".directory-*.json.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false

	if dirHandle, err := os.Open(dir); err == nil {
		_ = dirHandle.Sync()
		_ = dirHandle.Close()
	}
	return nil
}

// Lookup implements module.Table. For a recipient in a managed domain it
// reports membership; for an alias it returns the resolved account.
func (d *Directory) Lookup(_ context.Context, key string) (string, bool, error) {
	snapshot := d.snap.Load()
	if snapshot == nil {
		return "", false, nil
	}
	if target, ok := snapshot.ResolveAddress(key); ok {
		return target, true, nil
	}
	domain := DomainOfAddress(key)
	if domain != "" {
		if _, ok := snapshot.domains[domain]; ok {
			return key, true, nil
		}
	}
	return "", false, nil
}

// LookupMulti implements module.MultiTable. It returns the final alias target
// when key is an alias or matches a catch-all rule. It returns no values for
// ordinary managed addresses so replace_rcpt can continue with its local-part
// fallback behavior.
func (d *Directory) LookupMulti(_ context.Context, key string) ([]string, error) {
	snapshot := d.snap.Load()
	if snapshot == nil {
		return nil, nil
	}
	if target, ok := snapshot.ResolveAddress(key); ok {
		return []string{target}, nil
	}
	return nil, nil
}

func (d *Directory) ListDomainInfos() ([]DomainInfo, error) {
	snapshot := d.snap.Load()
	if snapshot == nil {
		return nil, nil
	}
	infos := make([]DomainInfo, 0, len(snapshot.state.Domains))
	for name, domain := range snapshot.state.Domains {
		info := DomainInfo{Domain: *domain}
		for _, alias := range snapshot.state.Aliases {
			if alias.Domain == name {
				info.AliasCount++
				if alias.Wildcard {
					info.WildcardCount++
				}
			}
		}
		infos = append(infos, info)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
	return infos, nil
}

func (d *Directory) GetDomain(raw string) (DomainInfo, error) {
	name, err := NormalizeDomain(raw)
	if err != nil {
		return DomainInfo{}, err
	}
	infos, err := d.ListDomainInfos()
	if err != nil {
		return DomainInfo{}, err
	}
	for _, info := range infos {
		if info.Name == name {
			return info, nil
		}
	}
	return DomainInfo{}, notFoundError("domain %q does not exist", name)
}

func (d *Directory) CreateDomain(raw string) (Domain, error) {
	name, err := NormalizeDomain(raw)
	if err != nil {
		return Domain{}, err
	}
	var created Domain
	_, err = d.mutate(func(state *State) error {
		if _, ok := state.Domains[name]; ok {
			return conflictError("domain %q already exists", name)
		}
		now := time.Now().UTC()
		domain := &Domain{Name: name, CreatedAt: now, UpdatedAt: now}
		state.Domains[name] = domain
		created = *domain
		return nil
	})
	return created, err
}

func (d *Directory) RenameDomain(oldRaw, newRaw string) (Domain, error) {
	oldName, err := NormalizeDomain(oldRaw)
	if err != nil {
		return Domain{}, err
	}
	newName, err := NormalizeDomain(newRaw)
	if err != nil {
		return Domain{}, err
	}
	if oldName == newName {
		info, err := d.GetDomain(oldName)
		if err != nil {
			return Domain{}, err
		}
		return info.Domain, nil
	}

	var renamed Domain
	_, err = d.mutate(func(state *State) error {
		oldDomain, ok := state.Domains[oldName]
		if !ok {
			return notFoundError("domain %q does not exist", oldName)
		}
		if _, exists := state.Domains[newName]; exists {
			return conflictError("domain %q already exists", newName)
		}

		now := time.Now().UTC()
		migratedAliases := make(map[string]*Alias, len(state.Aliases))
		for key, alias := range state.Aliases {
			newKey := replaceDomain(key, oldName, newName)
			newTarget := replaceDomain(alias.Target, oldName, newName)
			if _, exists := migratedAliases[newKey]; exists {
				return conflictError("renaming %q to %q would merge aliases at %q",
					oldName, newName, newKey)
			}
			copied := *alias
			copied.Address = newKey
			copied.Target = newTarget
			copied.Domain = DomainOfAddress(newKey)
			copied.Wildcard = isCatchAllKey(newKey)
			copied.UpdatedAt = now
			migratedAliases[newKey] = &copied
		}
		state.Aliases = migratedAliases

		delete(state.Domains, oldName)
		state.Domains[newName] = &Domain{
			Name:      newName,
			CreatedAt: oldDomain.CreatedAt,
			UpdatedAt: now,
		}
		renamed = *state.Domains[newName]
		return nil
	})
	return renamed, err
}

// DeleteDomain removes a domain. When cascade is true its aliases are removed
// as well. When cascade is false and aliases remain, the operation is rejected.
func (d *Directory) DeleteDomain(raw string, cascade bool) (int, error) {
	name, err := NormalizeDomain(raw)
	if err != nil {
		return 0, err
	}
	removedAliases := 0
	_, err = d.mutate(func(state *State) error {
		if _, ok := state.Domains[name]; !ok {
			return notFoundError("domain %q does not exist", name)
		}
		for key, alias := range state.Aliases {
			if alias.Domain == name {
				if !cascade {
					return conflictError("domain %q still has aliases; remove them first or delete with cascade=true", name)
				}
				delete(state.Aliases, key)
				removedAliases++
			}
		}
		delete(state.Domains, name)
		return nil
	})
	return removedAliases, err
}

func (d *Directory) ListAliases(filter AliasFilter) ([]Alias, error) {
	snapshot := d.snap.Load()
	if snapshot == nil {
		return nil, nil
	}
	var domain string
	if strings.TrimSpace(filter.Domain) != "" {
		normalized, err := NormalizeDomain(filter.Domain)
		if err != nil {
			return nil, err
		}
		domain = normalized
	}
	var account string
	if strings.TrimSpace(filter.Account) != "" {
		normalized, err := NormalizeAccount(filter.Account, domain)
		if err != nil {
			return nil, err
		}
		account = normalized
	}

	aliases := make([]Alias, 0, len(snapshot.state.Aliases))
	for _, alias := range snapshot.state.Aliases {
		if domain != "" && alias.Domain != domain {
			continue
		}
		if account != "" && alias.Target != account {
			continue
		}
		aliases = append(aliases, *alias)
	}
	sort.Slice(aliases, func(i, j int) bool { return aliases[i].Address < aliases[j].Address })
	return aliases, nil
}

func (d *Directory) GetAlias(raw, defaultDomain string) (Alias, error) {
	key, err := NormalizeAlias(raw, defaultDomain)
	if err != nil {
		return Alias{}, err
	}
	snapshot := d.snap.Load()
	if alias, ok := snapshot.state.Aliases[key]; ok {
		return *alias, nil
	}
	return Alias{}, notFoundError("alias %q does not exist", key)
}

func (d *Directory) AddAlias(input AddAliasInput) (Alias, bool, error) {
	key, err := NormalizeAlias(input.Alias, input.AliasDefaultDomain)
	if err != nil {
		return Alias{}, false, err
	}
	aliasDomain := DomainOfAddress(key)
	accountDefault := input.AccountDefaultDomain
	if accountDefault == "" {
		accountDefault = aliasDomain
	}
	target, err := NormalizeAccount(input.Account, accountDefault)
	if err != nil {
		return Alias{}, false, err
	}

	var result Alias
	created := false
	_, err = d.mutate(func(state *State) error {
		if existing, ok := state.Aliases[key]; ok {
			if existing.Target == target {
				result = *existing
				return nil
			}
			return conflictError(
				"alias %q already points to account %q; remove it before assigning it to %q",
				key, existing.Target, target,
			)
		}
		if _, ok := state.Domains[aliasDomain]; !ok {
			return notFoundError("domain %q is not managed; create it before adding aliases", aliasDomain)
		}

		now := time.Now().UTC()
		alias := &Alias{
			Address:   key,
			Domain:    aliasDomain,
			Target:    target,
			Wildcard:  isCatchAllKey(key),
			CreatedAt: now,
			UpdatedAt: now,
		}
		state.Aliases[key] = alias
		result = *alias
		created = true
		return nil
	})
	return result, created, err
}

func (d *Directory) RemoveAlias(raw, defaultDomain string) (Alias, error) {
	key, err := NormalizeAlias(raw, defaultDomain)
	if err != nil {
		return Alias{}, err
	}
	var removed Alias
	_, err = d.mutate(func(state *State) error {
		alias, ok := state.Aliases[key]
		if !ok {
			return notFoundError("alias %q does not exist", key)
		}
		removed = *alias
		delete(state.Aliases, key)
		return nil
	})
	return removed, err
}

// RemoveAliasForAccount removes an alias only when it currently points to
// account. It is used by account-scoped management routes.
func (d *Directory) RemoveAliasForAccount(aliasRaw, accountRaw, aliasDefaultDomain, accountDefaultDomain string) (Alias, error) {
	account, err := NormalizeAccount(accountRaw, accountDefaultDomain)
	if err != nil {
		return Alias{}, err
	}
	if strings.TrimSpace(aliasDefaultDomain) == "" {
		aliasDefaultDomain = DomainOfAddress(account)
	}
	key, err := NormalizeAlias(aliasRaw, aliasDefaultDomain)
	if err != nil {
		return Alias{}, err
	}
	var removed Alias
	_, err = d.mutate(func(state *State) error {
		alias, ok := state.Aliases[key]
		if !ok {
			return notFoundError("alias %q does not exist", key)
		}
		if alias.Target != account {
			return conflictError("alias %q points to %q, not requested account %q",
				key, alias.Target, account)
		}
		removed = *alias
		delete(state.Aliases, key)
		return nil
	})
	return removed, err
}

var _ module.Table = (*Directory)(nil)
var _ module.MultiTable = (*Directory)(nil)
