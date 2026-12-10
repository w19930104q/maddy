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

// Package directory implements the persistent, online-managed domain and
// alias directory used by the administrative HTTP API and the message
// routing tables.
package directory

import (
	"fmt"
	"strings"
	"time"

	"github.com/foxcpp/maddy/framework/address"
	"github.com/foxcpp/maddy/framework/dns"
)

// ErrorKind classifies a directory operation error for API mapping.
type ErrorKind string

const (
	KindInvalid     ErrorKind = "invalid"
	KindNotFound    ErrorKind = "not_found"
	KindConflict    ErrorKind = "conflict"
	KindPersistence ErrorKind = "persistence"
)

// Error is a user-facing validation, state or storage error.
type Error struct {
	Kind    ErrorKind         `json:"kind"`
	Message string            `json:"message"`
	Details map[string]string `json:"details,omitempty"`
}

func (e *Error) Error() string {
	return e.Message
}

func newError(kind ErrorKind, format string, args ...any) *Error {
	return &Error{Kind: kind, Message: fmt.Sprintf(format, args...)}
}

func invalidError(format string, args ...any) *Error {
	return newError(KindInvalid, format, args...)
}

func notFoundError(format string, args ...any) *Error {
	return newError(KindNotFound, format, args...)
}

func conflictError(format string, args ...any) *Error {
	return newError(KindConflict, format, args...)
}

// Domain is one managed mail domain.
type Domain struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Alias is one routing rule from an alias address to a concrete account.
//
// The only wildcard form supported by the directory is the catch-all
// local-part "*" in a managed domain, for example "*@example.com".
type Alias struct {
	Address   string    `json:"address"`
	Domain    string    `json:"domain"`
	Target    string    `json:"target"`
	Wildcard  bool      `json:"wildcard"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// State is the complete persisted directory state.
type State struct {
	Revision uint64             `json:"revision"`
	Domains  map[string]*Domain `json:"domains"`
	Aliases  map[string]*Alias  `json:"aliases"`
}

// AddAliasInput contains the normalized or partially normalized request
// values used by AddAlias.
type AddAliasInput struct {
	Alias                string
	Account              string
	AliasDefaultDomain   string
	AccountDefaultDomain string
}

// AliasFilter selects aliases for listing. Empty fields disable filtering.
type AliasFilter struct {
	Domain  string
	Account string
}

// DomainInfo is a domain together with derived alias counters.
type DomainInfo struct {
	Domain
	AliasCount    int
	WildcardCount int
}

func newState() *State {
	return &State{
		Revision: 1,
		Domains:  make(map[string]*Domain),
		Aliases:  make(map[string]*Alias),
	}
}

func cloneState(in *State) *State {
	out := &State{
		Revision: in.Revision,
		Domains:  make(map[string]*Domain, len(in.Domains)),
		Aliases:  make(map[string]*Alias, len(in.Aliases)),
	}
	for name, domain := range in.Domains {
		copied := *domain
		out.Domains[name] = &copied
	}
	for key, alias := range in.Aliases {
		copied := *alias
		out.Aliases[key] = &copied
	}
	return out
}

// NormalizeDomain validates and canonicalizes a domain. The canonical form
// is NFC-normalized, case-folded U-label form without a trailing root dot.
func NormalizeDomain(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", invalidError("domain must not be empty")
	}
	if strings.ContainsAny(raw, "*?[]") {
		return "", invalidError("domain %q must not contain wildcard characters", raw)
	}

	canonical, err := dns.ForLookup(raw)
	if err != nil || !address.ValidDomain(canonical) {
		return "", invalidError("invalid domain %q", raw)
	}
	return canonical, nil
}

// NormalizeAlias validates and canonicalizes an alias pattern. If raw has no
// domain part, defaultDomain is appended.
func NormalizeAlias(raw, defaultDomain string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", invalidError("alias address must not be empty")
	}
	if defaultDomain != "" && !strings.Contains(raw, "@") {
		raw = raw + "@" + strings.TrimSpace(defaultDomain)
	}

	mailbox, domain, err := address.Split(raw)
	if err != nil {
		return "", invalidError("invalid alias address %q: %v", raw, err)
	}
	canonicalDomain, err := NormalizeDomain(domain)
	if err != nil {
		return "", err
	}

	if mailbox == "*" {
		return "*@" + canonicalDomain, nil
	}
	if strings.ContainsAny(mailbox, "*?[") {
		return "", invalidError(
			"unsupported wildcard alias %q: use the catch-all form *@domain (for example *@example.com)",
			raw,
		)
	}
	if !address.ValidMailboxName(mailbox) {
		return "", invalidError("invalid alias local-part in %q", raw)
	}

	canonical, err := address.ForLookup(raw)
	if err != nil || !address.Valid(canonical) {
		return "", invalidError("invalid alias address %q", raw)
	}
	return canonical, nil
}

// NormalizeAccount validates and canonicalizes a concrete account address.
// Wildcards are not valid account targets.
func NormalizeAccount(raw, defaultDomain string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", invalidError("account address must not be empty")
	}
	if defaultDomain != "" && !strings.Contains(raw, "@") {
		raw = raw + "@" + strings.TrimSpace(defaultDomain)
	}
	if strings.Contains(raw, "*") {
		return "", invalidError("account target %q must be a concrete address and must not contain a wildcard", raw)
	}
	if !address.Valid(raw) {
		return "", invalidError("invalid account address %q", raw)
	}
	canonical, err := address.ForLookup(raw)
	if err != nil {
		return "", invalidError("invalid account address %q: %v", raw, err)
	}
	return canonical, nil
}

// DomainOfAddress returns the canonical domain part of an address-like key.
// It returns an empty string for domain-less values.
func DomainOfAddress(addr string) string {
	canonical, err := address.ForLookup(strings.TrimSpace(addr))
	if err != nil {
		_, domain, splitErr := address.Split(addr)
		if splitErr != nil {
			return ""
		}
		domain, _ = dns.ForLookup(domain)
		return domain
	}
	_, domain, err := address.Split(canonical)
	if err != nil {
		return ""
	}
	return domain
}

func isCatchAllKey(key string) bool {
	mailbox, _, err := address.Split(key)
	return err == nil && mailbox == "*"
}

func replaceDomain(addr, oldDomain, newDomain string) string {
	mailbox, domain, err := address.Split(addr)
	if err != nil || domain != oldDomain {
		return addr
	}
	return mailbox + "@" + newDomain
}

// Snapshot is an immutable routing index published after every committed
// mutation. Readers use it without taking the write lock.
type Snapshot struct {
	state *State

	domains  map[string]struct{}
	exact    map[string]*Alias
	catchAll map[string]*Alias
	resolved map[string]string
}

func (s *Snapshot) ruleByKey(key string) *Alias {
	if alias, ok := s.exact[key]; ok {
		return alias
	}
	if isCatchAllKey(key) {
		if alias, ok := s.catchAll[DomainOfAddress(key)]; ok {
			return alias
		}
	}
	return nil
}

func (s *Snapshot) ruleForAddress(addr string) *Alias {
	canonical, err := address.ForLookup(addr)
	if err != nil {
		canonical = strings.ToLower(strings.TrimSpace(addr))
	}
	if alias, ok := s.exact[canonical]; ok {
		return alias
	}
	domain := DomainOfAddress(canonical)
	if domain == "" {
		return nil
	}
	return s.catchAll[domain]
}

// exactRuleForTarget returns the explicit alias that continues a chain from
// rule.Target. Wildcard rules are routing entry points for incoming recipients,
// not recursive matchers for the fixed concrete account they produce.
func (s *Snapshot) exactRuleForTarget(addr string) *Alias {
	canonical, err := address.ForLookup(addr)
	if err != nil {
		canonical = strings.ToLower(strings.TrimSpace(addr))
	}
	return s.exact[canonical]
}

// ResolveAddress returns the final concrete account for a recipient address.
// Exact aliases take precedence over the domain catch-all rule.
func (s *Snapshot) ResolveAddress(addr string) (string, bool) {
	rule := s.ruleForAddress(addr)
	if rule == nil {
		return "", false
	}
	if final, ok := s.resolved[rule.Address]; ok {
		return final, true
	}
	return rule.Target, true
}

func buildSnapshot(state *State) (*Snapshot, error) {
	if state == nil {
		state = newState()
	}
	if state.Domains == nil {
		state.Domains = make(map[string]*Domain)
	}
	if state.Aliases == nil {
		state.Aliases = make(map[string]*Alias)
	}

	snap := &Snapshot{
		state:    state,
		domains:  make(map[string]struct{}, len(state.Domains)),
		exact:    make(map[string]*Alias, len(state.Aliases)),
		catchAll: make(map[string]*Alias),
		resolved: make(map[string]string, len(state.Aliases)),
	}

	for name, domain := range state.Domains {
		if domain == nil {
			return nil, invalidError("domain record %q is nil", name)
		}
		canonicalName, err := NormalizeDomain(domain.Name)
		if err != nil {
			return nil, err
		}
		if canonicalName != name {
			return nil, invalidError("domain map key %q is not canonical (%q)", name, canonicalName)
		}
		snap.domains[name] = struct{}{}
	}

	for key, alias := range state.Aliases {
		if alias == nil {
			return nil, invalidError("alias record %q is nil", key)
		}
		if alias.Address != key {
			return nil, invalidError("alias map key %q does not match address %q", key, alias.Address)
		}
		canonicalKey, err := NormalizeAlias(key, "")
		if err != nil {
			return nil, err
		}
		if canonicalKey != key {
			return nil, invalidError("alias key %q is not canonical (%q)", key, canonicalKey)
		}
		target, err := NormalizeAccount(alias.Target, "")
		if err != nil {
			return nil, err
		}
		alias.Target = target
		alias.Domain = DomainOfAddress(key)
		alias.Wildcard = isCatchAllKey(key)

		if _, ok := snap.domains[alias.Domain]; !ok {
			return nil, invalidError("alias %q belongs to unmanaged domain %q", key, alias.Domain)
		}

		if alias.Wildcard {
			if existing, ok := snap.catchAll[alias.Domain]; ok {
				return nil, conflictError("catch-all alias for domain %q already exists: %s -> %s",
					alias.Domain, existing.Address, existing.Target)
			}
			snap.catchAll[alias.Domain] = alias
		} else {
			snap.exact[key] = alias
		}
	}

	if err := detectAliasCycles(snap); err != nil {
		return nil, err
	}

	for key := range state.Aliases {
		final, err := resolveRuleChain(snap, key)
		if err != nil {
			return nil, err
		}
		snap.resolved[key] = final
	}

	return snap, nil
}

func detectAliasCycles(snap *Snapshot) error {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	color := make(map[string]uint8, len(snap.state.Aliases))
	stack := make([]string, 0, len(snap.state.Aliases))
	var cycle []string

	var dfs func(string)
	dfs = func(key string) {
		color[key] = visiting
		stack = append(stack, key)

		rule := snap.ruleByKey(key)
		if rule != nil {
			next := snap.exactRuleForTarget(rule.Target)
			if next != nil {
				switch color[next.Address] {
				case visiting:
					start := indexOf(stack, next.Address)
					if start >= 0 {
						cycle = append(append([]string{}, stack[start:]...), next.Address)
					}
				case unvisited:
					dfs(next.Address)
				}
			}
		}

		stack = stack[:len(stack)-1]
		color[key] = visited
	}

	for key := range snap.state.Aliases {
		if color[key] == unvisited {
			dfs(key)
		}
	}

	if cycle == nil {
		return nil
	}
	return conflictError("%s", formatCycle(cycle))
}

func resolveRuleChain(snap *Snapshot, startKey string) (string, error) {
	visited := make(map[string]struct{})
	currentKey := startKey
	for {
		if _, ok := visited[currentKey]; ok {
			return "", conflictError("alias cycle detected while resolving %s", startKey)
		}
		visited[currentKey] = struct{}{}

		rule := snap.ruleByKey(currentKey)
		if rule == nil {
			return "", invalidError("alias rule %q disappeared during resolution", currentKey)
		}
		next := snap.exactRuleForTarget(rule.Target)
		if next == nil {
			return rule.Target, nil
		}
		currentKey = next.Address
	}
}

func indexOf(items []string, want string) int {
	for i, item := range items {
		if item == want {
			return i
		}
	}
	return -1
}

func formatCycle(cycle []string) string {
	if len(cycle) < 2 {
		return "alias cycle detected"
	}
	// The cycle slice contains the repeating starting rule at both ends.
	// Rule graph edges follow explicit alias targets, so the key sequence is
	// already a readable address path.
	return "alias cycle detected: " + strings.Join(cycle, " -> ")
}
