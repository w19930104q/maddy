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

package usage

import (
	"sort"
	"time"

	"github.com/foxcpp/maddy/framework/dns"
	"github.com/foxcpp/maddy/framework/module"
)

// Filter selects accounts included in a report. Empty fields mean no
// restriction for that dimension.
type Filter struct {
	Account string
	Domain  string
}

// AccountUsage is one account's usage and effective quota comparison.
type AccountUsage struct {
	Account      string `json:"account"`
	Domain       string `json:"domain"`
	Messages     int64  `json:"messages"`
	StorageBytes int64  `json:"storage_bytes"`
	Quota        *Quota `json:"quota,omitempty"`
}

// DomainUsage is the rollup of all matching accounts in one domain.
type DomainUsage struct {
	Domain       string `json:"domain"`
	AccountCount int    `json:"account_count"`
	Messages     int64  `json:"messages"`
	StorageBytes int64  `json:"storage_bytes"`
	Quota        *Quota `json:"quota,omitempty"`
}

// Summary contains totals for the complete filtered report.
type Summary struct {
	Accounts          int   `json:"accounts"`
	Domains           int   `json:"domains"`
	Messages          int64 `json:"messages"`
	StorageBytes      int64 `json:"storage_bytes"`
	QuotaAccounts     int   `json:"quota_accounts"`
	OverQuotaAccounts int   `json:"over_quota_accounts"`
}

// Report is the stable JSON response body for usage queries.
type Report struct {
	GeneratedAt time.Time      `json:"generated_at"`
	Filter      Filter         `json:"filter"`
	Summary     Summary        `json:"summary"`
	Accounts    []AccountUsage `json:"accounts"`
	Domains     []DomainUsage  `json:"domains"`
}

// BuildReport filters raw storage statistics, applies quotas, and builds
// sorted account and domain rollups.
func BuildReport(stats []module.UsageStats, filter Filter, policy *Policy, now time.Time) Report {
	report := Report{
		GeneratedAt: now.UTC(),
		Filter:      filter,
		Accounts:    make([]AccountUsage, 0, len(stats)),
		Domains:     make([]DomainUsage, 0),
	}

	domainIndex := make(map[string]*DomainUsage)
	domainOrder := make([]string, 0)

	for _, stat := range stats {
		domain := stat.Domain
		if domain == "" {
			domain = DomainOf(stat.Account)
		}
		if !matchesFilter(stat.Account, domain, filter) {
			continue
		}

		account := AccountUsage{
			Account:      stat.Account,
			Domain:       domain,
			Messages:     stat.Messages,
			StorageBytes: stat.StorageBytes,
			Quota:        policy.AccountQuota(stat.Account, domain, stat.StorageBytes),
		}
		report.Accounts = append(report.Accounts, account)

		report.Summary.Accounts++
		report.Summary.Messages += stat.Messages
		report.Summary.StorageBytes += stat.StorageBytes
		if account.Quota != nil {
			report.Summary.QuotaAccounts++
			if account.Quota.OverQuota {
				report.Summary.OverQuotaAccounts++
			}
		}

		domainUsage, ok := domainIndex[domain]
		if !ok {
			domainUsage = &DomainUsage{Domain: domain}
			domainIndex[domain] = domainUsage
			domainOrder = append(domainOrder, domain)
		}
		domainUsage.AccountCount++
		domainUsage.Messages += stat.Messages
		domainUsage.StorageBytes += stat.StorageBytes
	}

	sort.Slice(report.Accounts, func(i, j int) bool {
		return report.Accounts[i].Account < report.Accounts[j].Account
	})

	for _, domain := range domainOrder {
		domainUsage := domainIndex[domain]
		domainUsage.Quota = policy.DomainQuota(domain, domainUsage.StorageBytes)
		report.Domains = append(report.Domains, *domainUsage)
	}
	sort.Slice(report.Domains, func(i, j int) bool {
		return report.Domains[i].Domain < report.Domains[j].Domain
	})

	report.Summary.Domains = len(report.Domains)
	return report
}

func matchesFilter(account, domain string, filter Filter) bool {
	if filter.Account != "" && !accountMatches(account, filter.Account) {
		return false
	}
	if filter.Domain != "" && !dns.Equal(domain, filter.Domain) {
		return false
	}
	return true
}

func accountMatches(actual, wanted string) bool {
	return CanonicalAccountOrRaw(actual) == CanonicalAccountOrRaw(wanted)
}
