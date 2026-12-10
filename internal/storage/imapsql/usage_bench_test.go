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

package imapsql

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	imapsql "github.com/foxcpp/go-imap-sql"
	usageapi "github.com/foxcpp/maddy/internal/usage"
)

func newUsageBenchStorage(b *testing.B) *Storage {
	b.Helper()

	dir := b.TempDir()
	storeDir := filepath.Join(dir, "messages")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		b.Fatal(err)
	}

	backend, err := imapsql.New(
		"sqlite3",
		filepath.Join(dir, "usage-bench.db"),
		&imapsql.FSStore{Root: storeDir},
		imapsql.Opts{BusyTimeout: 10000},
	)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = backend.Close() })

	return &Storage{Back: backend}
}

func seedUsageBenchmark(b *testing.B, store *Storage, accounts, messagesPerAccount int) {
	b.Helper()

	for i := 0; i < accounts; i++ {
		account := fmt.Sprintf("user%05d@example.com", i)
		if err := store.Back.CreateUser(account); err != nil {
			b.Fatalf("create account %s: %v", account, err)
		}
	}

	// Insert message rows directly because this benchmark measures the usage
	// aggregation path, not message ingestion or blob storage.
	seedSQL := fmt.Sprintf(`
WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < %d
)
INSERT INTO msgs (
	mboxId, msgId, date, bodyLen, mark,
	bodyStructure, cachedHeader, extBodyKey,
	seen, compressAlgo, recent
)
SELECT mb.id, seq.n, strftime('%%s', 'now'), 1000 + seq.n, 0,
       '{}', '', NULL,
       0, '', 1
FROM mboxes AS mb
JOIN users AS u ON u.id = mb.uid
CROSS JOIN seq
WHERE mb.name = 'INBOX'`, messagesPerAccount)
	if _, err := store.Back.DB.Exec(seedSQL); err != nil {
		b.Fatalf("seed messages: %v", err)
	}
}

// BenchmarkUsageQuery10kAccounts measures the complete server-side report
// construction for the target scale: 10,000 accounts and 100,000 message
// rows (10 messages per account).
func BenchmarkUsageQuery10kAccounts(b *testing.B) {
	store := newUsageBenchStorage(b)
	const accounts = 10000
	seedUsageBenchmark(b, store, accounts, 10)

	policy := usageapi.NewPolicy()
	policy.SetDefault(1024 * 1024 * 1024)

	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stats, err := store.QueryUsage(ctx)
		if err != nil {
			b.Fatal(err)
		}
		report := usageapi.BuildReport(stats, usageapi.Filter{}, &policy, time.Now())
		if report.Summary.Accounts != accounts {
			b.Fatalf("accounts = %d, want %d", report.Summary.Accounts, accounts)
		}
		if report.Summary.Messages != int64(accounts*10) {
			b.Fatalf("messages = %d, want %d", report.Summary.Messages, accounts*10)
		}
	}
}
