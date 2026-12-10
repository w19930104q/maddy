//go:build integration
// +build integration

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

package tests_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/smtp"
	"strconv"
	"testing"
	"time"

	usageapi "github.com/foxcpp/maddy/internal/usage"
	"github.com/foxcpp/maddy/tests"
	"github.com/stretchr/testify/require"
)

func TestUsageAPIAccountAndDomainReport(tt *testing.T) {
	tt.Parallel()

	t := tests.NewT(tt)
	t.AllowFDSharing()
	t.DNS(nil)

	smtpPort := t.Port("smtp")
	usagePort := t.Port("usage")

	t.Config(`
		hostname maddy.test

		storage.imapsql local_mailboxes {
			driver sqlite3
			dsn imapsql.db
		}

		smtp {env:TEST_ENDPOINT_smtp} {
			tls off
			deliver_to &local_mailboxes
		}

		usage {env:TEST_ENDPOINT_usage} {
			storage &local_mailboxes
			quota account alice@maddy.test 10000
			quota domain maddy.test 100000
		}
	`)

	t.MustRunCLI("imap-acct", "create", "--no-specialuse", "alice@maddy.test")
	t.MustRunCLI("imap-acct", "create", "--no-specialuse", "bob@maddy.test")

	t.Run(2)
	defer t.Close()

	send := func(rcpt, subject, body string) {
		tt.Helper()
		message := fmt.Sprintf(
			"From: sender@example.net\r\nTo: %s\r\nSubject: %s\r\n\r\n%s\r\n",
			rcpt, subject, body,
		)
		err := smtp.SendMail(
			"127.0.0.1:"+strconv.Itoa(int(smtpPort)),
			nil,
			"sender@example.net",
			[]string{rcpt},
			[]byte(message),
		)
		require.NoError(tt, err)
	}

	send("alice@maddy.test", "one", "alice body one")
	send("alice@maddy.test", "two", "alice body two")
	send("bob@maddy.test", "one", "bob body")

	url := fmt.Sprintf("http://127.0.0.1:%d/usage?pretty=1", usagePort)
	var report usageapi.Report
	require.Eventually(tt, func() bool {
		resp, err := http.Get(url)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		if err := json.NewDecoder(resp.Body).Decode(&report); err != nil {
			return false
		}
		return report.Summary.Accounts == 2 && report.Summary.Messages == 3
	}, 5*time.Second, 50*time.Millisecond)

	require.Equal(tt, 2, report.Summary.Accounts)
	require.Equal(tt, 1, report.Summary.Domains)
	require.Equal(tt, int64(3), report.Summary.Messages)

	byAccount := make(map[string]usageapi.AccountUsage, len(report.Accounts))
	for _, account := range report.Accounts {
		byAccount[account.Account] = account
	}

	alice := byAccount["alice@maddy.test"]
	require.Equal(tt, "maddy.test", alice.Domain)
	require.Equal(tt, int64(2), alice.Messages)
	require.Positive(tt, alice.StorageBytes)
	require.NotNil(tt, alice.Quota)
	require.Equal(tt, int64(10000), alice.Quota.Bytes)
	require.Equal(tt, "account", alice.Quota.Source)
	require.Equal(tt, 10000-alice.StorageBytes, alice.Quota.RemainingBytes)
	require.False(tt, alice.Quota.OverQuota)

	bob := byAccount["bob@maddy.test"]
	require.Equal(tt, int64(1), bob.Messages)
	require.NotNil(tt, bob.Quota)
	require.Equal(tt, int64(100000), bob.Quota.Bytes)
	require.Equal(tt, "domain", bob.Quota.Source)
	require.Equal(tt, 100000-bob.StorageBytes, bob.Quota.RemainingBytes)

	require.Len(tt, report.Domains, 1)
	domain := report.Domains[0]
	require.Equal(tt, "maddy.test", domain.Domain)
	require.Equal(tt, 2, domain.AccountCount)
	require.Equal(tt, int64(3), domain.Messages)
	require.NotNil(tt, domain.Quota)
	require.Equal(tt, int64(100000), domain.Quota.Bytes)
	require.Equal(tt, 100000-domain.StorageBytes, domain.Quota.RemainingBytes)

	domainResp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/usage/domains?domain=maddy.test", usagePort))
	require.NoError(tt, err)
	defer domainResp.Body.Close()
	require.Equal(tt, http.StatusOK, domainResp.StatusCode)

	// The domains endpoint returns a response object with a domains array;
	// decode the full wrapper through the handler DTO shape used by tests.
	var wrapper struct {
		Domains []usageapi.DomainUsage `json:"domains"`
	}
	require.NoError(tt, json.NewDecoder(domainResp.Body).Decode(&wrapper))
	require.Len(tt, wrapper.Domains, 1)
	require.Equal(tt, domain.StorageBytes, wrapper.Domains[0].StorageBytes)
}
