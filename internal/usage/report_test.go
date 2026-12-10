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
	"testing"
	"time"

	"github.com/foxcpp/maddy/framework/config"
	"github.com/foxcpp/maddy/framework/module"
	"github.com/stretchr/testify/require"
)

func TestBuildReportQuotaHierarchyAndDomainRollup(t *testing.T) {
	policy := NewPolicy()
	require.NoError(t, policy.AddAccount("Alice@Example.COM", 100))
	require.NoError(t, policy.AddDomain("example.org", 1000))
	policy.SetDefault(10000)

	stats := []module.UsageStats{
		{Account: "alice@example.com", Domain: "example.com", Messages: 2, StorageBytes: 30},
		{Account: "bob@example.org", Domain: "example.org", Messages: 1, StorageBytes: 2000},
		{Account: "carol@other.example", Domain: "other.example", Messages: 0, StorageBytes: 0},
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	report := BuildReport(stats, Filter{}, &policy, now)

	require.Equal(t, now, report.GeneratedAt)
	require.Len(t, report.Accounts, 3)
	require.Equal(t, "alice@example.com", report.Accounts[0].Account)
	require.Equal(t, "bob@example.org", report.Accounts[1].Account)
	require.Equal(t, "carol@other.example", report.Accounts[2].Account)

	alice := report.Accounts[0].Quota
	require.NotNil(t, alice)
	require.Equal(t, int64(100), alice.Bytes)
	require.Equal(t, "account", alice.Source)
	require.Equal(t, int64(70), alice.RemainingBytes)
	require.Equal(t, int64(70), alice.AvailableBytes)
	require.InDelta(t, 30.0, alice.UsedPercent, 0.001)
	require.False(t, alice.OverQuota)

	bob := report.Accounts[1].Quota
	require.NotNil(t, bob)
	require.Equal(t, int64(1000), bob.Bytes)
	require.Equal(t, "domain", bob.Source)
	require.Equal(t, int64(-1000), bob.RemainingBytes)
	require.Equal(t, int64(0), bob.AvailableBytes)
	require.InDelta(t, 200.0, bob.UsedPercent, 0.001)
	require.True(t, bob.OverQuota)

	carol := report.Accounts[2].Quota
	require.NotNil(t, carol)
	require.Equal(t, "default", carol.Source)
	require.Equal(t, int64(10000), carol.Bytes)
	require.Equal(t, int64(10000), carol.RemainingBytes)

	require.Len(t, report.Domains, 3)
	require.Equal(t, "example.com", report.Domains[0].Domain)
	require.Equal(t, 1, report.Domains[0].AccountCount)
	require.Equal(t, int64(2), report.Domains[0].Messages)
	require.Equal(t, int64(30), report.Domains[0].StorageBytes)
	require.Nil(t, report.Domains[0].Quota)

	exampleOrg := report.Domains[1]
	require.Equal(t, "example.org", exampleOrg.Domain)
	require.Equal(t, int64(2000), exampleOrg.StorageBytes)
	require.NotNil(t, exampleOrg.Quota)
	require.True(t, exampleOrg.Quota.OverQuota)

	require.Equal(t, Summary{
		Accounts:          3,
		Domains:           3,
		Messages:          3,
		StorageBytes:      2030,
		QuotaAccounts:     3,
		OverQuotaAccounts: 1,
	}, report.Summary)
}

func TestBuildReportFiltersAndZeroQuota(t *testing.T) {
	policy := NewPolicy()
	require.NoError(t, policy.AddAccount("zero@example.com", 0))

	stats := []module.UsageStats{
		{Account: "zero@example.com", Domain: "example.com", Messages: 1, StorageBytes: 5},
		{Account: "other@example.org", Domain: "example.org", Messages: 9, StorageBytes: 90},
	}

	domainReport := BuildReport(stats, Filter{Domain: "EXAMPLE.COM"}, &policy, time.Now())
	require.Len(t, domainReport.Accounts, 1)
	require.Equal(t, "zero@example.com", domainReport.Accounts[0].Account)
	require.Len(t, domainReport.Domains, 1)

	accountReport := BuildReport(stats, Filter{Account: "OTHER@EXAMPLE.ORG"}, &policy, time.Now())
	require.Len(t, accountReport.Accounts, 1)
	require.Equal(t, "other@example.org", accountReport.Accounts[0].Account)
	require.Nil(t, accountReport.Accounts[0].Quota)

	zeroQuota := domainReport.Accounts[0].Quota
	require.NotNil(t, zeroQuota)
	require.Equal(t, int64(0), zeroQuota.Bytes)
	require.Equal(t, int64(-5), zeroQuota.RemainingBytes)
	require.Equal(t, int64(0), zeroQuota.AvailableBytes)
	require.InDelta(t, 100.0, zeroQuota.UsedPercent, 0.001)
	require.True(t, zeroQuota.OverQuota)
}

func TestParseQuotaDirective(t *testing.T) {
	policy := NewPolicy()

	require.NoError(t, ParseQuotaDirective(config.Node{Args: []string{"10G"}}, &policy))
	require.NotNil(t, policy.DefaultBytes)
	require.Equal(t, int64(10*1024*1024*1024), *policy.DefaultBytes)

	require.NoError(t, ParseQuotaDirective(config.Node{Args: []string{"account", "bare@example.com", "4096"}}, &policy))
	require.Equal(t, int64(4096), policy.AccountBytes["bare@example.com"])

	require.NoError(t, ParseQuotaDirective(config.Node{Args: []string{"default", "100M", "5K"}}, &policy))
	require.Equal(t, int64(100*1024*1024+5*1024), *policy.DefaultBytes)

	require.NoError(t, ParseQuotaDirective(config.Node{Args: []string{"domain", "Example.ORG", "100G"}}, &policy))
	require.Equal(t, int64(100*1024*1024*1024), policy.DomainBytes["example.org"])

	require.NoError(t, ParseQuotaDirective(config.Node{Args: []string{"account", "Alice@Example.COM", "5G"}}, &policy))
	require.Equal(t, int64(5*1024*1024*1024), policy.AccountBytes["alice@example.com"])

	for _, node := range []config.Node{
		{Args: nil},
		{Args: []string{"default"}},
		{Args: []string{"domain", "example.org"}},
		{Args: []string{"account", "alice@example.com"}},
		{Args: []string{"bad-size"}},
	} {
		require.Error(t, ParseQuotaDirective(node, &policy))
	}
}
