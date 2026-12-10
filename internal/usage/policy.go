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

// Package usage builds account and domain usage reports and applies
// configured storage quotas to raw storage statistics.
package usage

import (
	"errors"
	"strings"

	"github.com/foxcpp/maddy/framework/address"
	"github.com/foxcpp/maddy/framework/dns"
)

// Quota is the comparison between one usage value and its configured limit.
type Quota struct {
	// Bytes is the configured limit in bytes. A zero value is a real zero
	// quota: no storage may be used.
	Bytes int64 `json:"quota_bytes"`

	// Source identifies which configuration rule supplied the quota:
	// account, domain, or default.
	Source string `json:"quota_source"`

	// RemainingBytes is Bytes minus StorageBytes. It is negative when the
	// account or domain is over quota.
	RemainingBytes int64 `json:"remaining_bytes"`

	// AvailableBytes is RemainingBytes clamped at zero.
	AvailableBytes int64 `json:"available_bytes"`

	// UsedPercent is StorageBytes as a percentage of Bytes. For a zero limit
	// with usage it is reported as 100; OverQuota carries the precise state.
	UsedPercent float64 `json:"used_percent"`

	OverQuota bool `json:"over_quota"`
}

// Policy contains configured byte quotas. A nil *int64 means that level is
// not configured and accounts inherit the next lower-priority level.
type Policy struct {
	DefaultBytes *int64
	AccountBytes map[string]int64
	DomainBytes  map[string]int64
}

// NewPolicy returns an initialized empty quota policy.
func NewPolicy() Policy {
	return Policy{
		AccountBytes: make(map[string]int64),
		DomainBytes:  make(map[string]int64),
	}
}

// SetDefault sets the quota applied to accounts without an account- or
// domain-specific rule.
func (p *Policy) SetDefault(bytes int64) {
	value := bytes
	p.DefaultBytes = &value
}

// AddAccount adds an account-specific quota. Account names are canonicalized
// before storage so case and Unicode domain variants compare equal.
func (p *Policy) AddAccount(account string, bytes int64) error {
	canonical, err := CanonicalAccount(account)
	if err != nil {
		return err
	}
	if p.AccountBytes == nil {
		p.AccountBytes = make(map[string]int64)
	}
	p.AccountBytes[canonical] = bytes
	return nil
}

// AddDomain adds a domain-specific quota used both for accounts in that domain
// and for domain rollups.
func (p *Policy) AddDomain(domain string, bytes int64) error {
	canonical, err := CanonicalDomain(domain)
	if err != nil {
		return err
	}
	if p.DomainBytes == nil {
		p.DomainBytes = make(map[string]int64)
	}
	p.DomainBytes[canonical] = bytes
	return nil
}

// AccountQuota resolves the effective per-account quota using priority
// account > domain > default.
func (p *Policy) AccountQuota(account, domain string, usedBytes int64) *Quota {
	if p.AccountBytes != nil {
		if limit, ok := p.AccountBytes[CanonicalAccountOrRaw(account)]; ok {
			return NewQuota(limit, usedBytes, "account")
		}
	}

	canonicalDomain := CanonicalDomainOrRaw(domain)
	if p.DomainBytes != nil {
		if limit, ok := p.DomainBytes[canonicalDomain]; ok {
			return NewQuota(limit, usedBytes, "domain")
		}
	}

	if p.DefaultBytes != nil {
		return NewQuota(*p.DefaultBytes, usedBytes, "default")
	}

	return nil
}

// DomainQuota resolves the quota for a domain rollup. Domain rollups use only
// an explicit domain rule; a default account quota is not a domain aggregate
// quota.
func (p *Policy) DomainQuota(domain string, usedBytes int64) *Quota {
	if p.DomainBytes == nil {
		return nil
	}
	limit, ok := p.DomainBytes[CanonicalDomainOrRaw(domain)]
	if !ok {
		return nil
	}
	return NewQuota(limit, usedBytes, "domain")
}

// NewQuota builds a quota comparison value.
func NewQuota(limit, usedBytes int64, source string) *Quota {
	remaining := limit - usedBytes
	available := remaining
	if available < 0 {
		available = 0
	}

	percent := 0.0
	switch {
	case limit > 0:
		percent = float64(usedBytes) / float64(limit) * 100
	case usedBytes > 0:
		percent = 100
	}
	// Keep JSON output compact while retaining enough precision for large
	// quotas and small messages.
	percent = float64(int64(percent*1000+0.5)) / 1000

	return &Quota{
		Bytes:          limit,
		Source:         source,
		RemainingBytes: remaining,
		AvailableBytes: available,
		UsedPercent:    percent,
		OverQuota:      usedBytes > limit,
	}
}

// DomainOf returns the canonical domain part of an account name. Account
// names without a domain return an empty string.
func DomainOf(account string) string {
	_, domain, err := address.Split(account)
	if err != nil {
		return ""
	}
	return CanonicalDomainOrRaw(domain)
}

// CanonicalDomain canonicalizes a domain or an email address's domain part.
func CanonicalDomain(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("empty domain")
	}
	if strings.Contains(value, "@") {
		_, domain, err := address.Split(value)
		if err != nil {
			return "", err
		}
		value = domain
	}
	canonical, err := dns.ForLookup(value)
	if err != nil {
		return "", err
	}
	if canonical == "" {
		return "", errors.New("empty domain")
	}
	return canonical, nil
}

func CanonicalDomainOrRaw(value string) string {
	canonical, err := CanonicalDomain(value)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(value))
	}
	return canonical
}

// CanonicalAccount canonicalizes an account name for quota and filter
// comparisons.
func CanonicalAccount(account string) (string, error) {
	return address.ForLookup(strings.TrimSpace(account))
}

func CanonicalAccountOrRaw(account string) string {
	canonical, err := CanonicalAccount(account)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(account))
	}
	return canonical
}
