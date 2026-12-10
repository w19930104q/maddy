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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/emersion/go-message/textproto"
	imapsql "github.com/foxcpp/go-imap-sql"
	"github.com/stretchr/testify/require"
)

func newUsageTestStorage(t *testing.T) *Storage {
	t.Helper()

	dir := t.TempDir()
	storeDir := filepath.Join(dir, "messages")
	require.NoError(t, os.MkdirAll(storeDir, 0o700))

	backend, err := imapsql.New(
		"sqlite3",
		filepath.Join(dir, "usage.db"),
		&imapsql.FSStore{Root: storeDir},
		imapsql.Opts{BusyTimeout: 1000},
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })

	return &Storage{Back: backend}
}

func deliverUsageTestMessage(t *testing.T, store *Storage, account, body string) {
	t.Helper()

	delivery := store.Back.NewDelivery()
	require.NoError(t, delivery.AddRcpt(account, textproto.Header{}))
	message := "From: sender@example.net\r\n" +
		"To: " + account + "\r\n" +
		"Subject: usage test\r\n" +
		"\r\n" + body + "\r\n"
	require.NoError(t, delivery.BodyRaw(strings.NewReader(message)))
	require.NoError(t, delivery.Commit())
}

func TestStorageQueryUsageCountsCommittedMessages(t *testing.T) {
	store := newUsageTestStorage(t)
	ctx := context.Background()

	require.NoError(t, store.Back.CreateUser("alice@example.com"))
	require.NoError(t, store.Back.CreateUser("bob@example.org"))
	deliverUsageTestMessage(t, store, "alice@example.com", "hello alice")
	deliverUsageTestMessage(t, store, "bob@example.org", "hello bob")

	stats, err := store.QueryUsage(ctx)
	require.NoError(t, err)
	require.Len(t, stats, 2)

	byAccount := make(map[string]struct {
		domain string
		count  int64
		bytes  int64
	}, len(stats))
	for _, stat := range stats {
		byAccount[stat.Account] = struct {
			domain string
			count  int64
			bytes  int64
		}{stat.Domain, stat.Messages, stat.StorageBytes}
	}

	alice, ok := byAccount["alice@example.com"]
	require.True(t, ok)
	require.Equal(t, "example.com", alice.domain)
	require.Equal(t, int64(1), alice.count)
	require.Positive(t, alice.bytes)

	bob, ok := byAccount["bob@example.org"]
	require.True(t, ok)
	require.Equal(t, "example.org", bob.domain)
	require.Equal(t, int64(1), bob.count)
	require.Positive(t, bob.bytes)

	// A newly committed message is visible on the next request because the
	// aggregate query reads the current database state instead of a cache.
	deliverUsageTestMessage(t, store, "alice@example.com", "second message")
	stats, err = store.QueryUsage(ctx)
	require.NoError(t, err)
	for _, stat := range stats {
		if stat.Account == "alice@example.com" {
			require.Equal(t, int64(2), stat.Messages)
			require.Greater(t, stat.StorageBytes, alice.bytes)
			return
		}
	}
	t.Fatal("alice@example.com missing from usage stats")
}

func TestStorageQueryUsageEmptyDatabase(t *testing.T) {
	store := newUsageTestStorage(t)
	stats, err := store.QueryUsage(context.Background())
	require.NoError(t, err)
	require.Empty(t, stats)
}
