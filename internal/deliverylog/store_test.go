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
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testStoreOptions(t *testing.T, maxMessages int) Options {
	t.Helper()
	return Options{
		Path:          filepath.Join(t.TempDir(), "delivery-log.db"),
		MaxMessages:   maxMessages,
		QueueSize:     1024,
		BatchSize:     4,
		FlushInterval: time.Hour,
	}
}

func TestStoreRetentionKeepsNewestMessages(t *testing.T) {
	ctx := context.Background()
	opts := testStoreOptions(t, 5)
	store, err := Open(opts, nil)
	require.NoError(t, err)
	store.Start()

	base := time.Now().UTC()
	for i := 0; i < 8; i++ {
		store.Submit(&Record{
			MessageID: fmt.Sprintf("msg-%03d", i),
			Time:      base.Add(time.Duration(i) * time.Second),
			Sender:    fmt.Sprintf("user%d@Example.COM", i%2),
			Recipients: []RecipientResult{
				{Address: "shared@example.com", Failure: Failure{Status: StatusSuccess}},
				{Address: fmt.Sprintf("to-%03d@example.com", i), Failure: Failure{Status: StatusSuccess}},
			},
		})
	}
	require.NoError(t, store.Flush(ctx))
	require.NoError(t, store.Close())

	reader, err := OpenReader(opts.Path)
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()

	messages, total, err := reader.Query(ctx, Query{Limit: 100})
	require.NoError(t, err)
	require.Equal(t, 5, total)
	require.Len(t, messages, 5)
	require.Equal(t, "msg-007", messages[0].MessageID)

	ids := make(map[string]bool, len(messages))
	for _, msg := range messages {
		ids[msg.MessageID] = true
		require.Len(t, msg.Recipients, 2)
	}
	for _, id := range []string{"msg-003", "msg-004", "msg-005", "msg-006", "msg-007"} {
		require.True(t, ids[id], "expected retained record %s", id)
	}
	for _, id := range []string{"msg-000", "msg-001", "msg-002"} {
		require.False(t, ids[id], "old record %s should be evicted", id)
	}

	senderMatches, total, err := reader.Query(ctx, Query{Sender: "USER0@example.com", Limit: 100})
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, senderMatches, 2)
	for _, msg := range senderMatches {
		require.Equal(t, "user0@example.com", msg.Sender)
	}

	recipientMatches, total, err := reader.Query(ctx, Query{Recipient: "TO-007@EXAMPLE.COM", Limit: 100})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, "msg-007", recipientMatches[0].MessageID)

	timeMatches, total, err := reader.Query(ctx, Query{
		Since: base.Add(5 * time.Second),
		Until: base.Add(6 * time.Second),
		Limit: 100,
	})
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Equal(t, "msg-006", timeMatches[0].MessageID)
	require.Equal(t, "msg-005", timeMatches[1].MessageID)
}

func TestStoreQueryStatusCategoryAndTime(t *testing.T) {
	ctx := context.Background()
	opts := testStoreOptions(t, 100)
	opts.BatchSize = 100
	store, err := Open(opts, nil)
	require.NoError(t, err)
	store.Start()

	recordTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	records := []*Record{
		{
			MessageID: "ok-1", Time: recordTime, Sender: "alice@example.com",
			Recipients: []RecipientResult{{Address: "bob@example.com", Failure: Failure{Status: StatusSuccess}}},
		},
		{
			MessageID: "reject-1", Time: recordTime.Add(time.Minute), Sender: "carol@example.org",
			Failure: &Failure{
				Status: StatusRejected, Category: CategoryRecipientUnknown,
				Code: 550, EnhancedCode: "5.1.1", Module: "pipeline",
			},
			Recipients: []RecipientResult{{
				Address: "dave@example.org",
				Failure: Failure{
					Status: StatusRejected, Category: CategoryRecipientUnknown,
					Code: 550, EnhancedCode: "5.1.1",
				},
			}},
		},
		{
			MessageID: "temp-1", Time: recordTime.Add(2 * time.Minute), Sender: "alice@example.com",
			Failure: &Failure{
				Status: StatusTemporary, Category: CategoryNetwork,
				Code: 451, EnhancedCode: "4.4.1", Module: "target.remote",
			},
			Recipients: []RecipientResult{{
				Address: "eve@example.com",
				Failure: Failure{
					Status: StatusTemporary, Category: CategoryNetwork,
					Code: 451, EnhancedCode: "4.4.1",
				},
			}},
		},
	}
	for _, record := range records {
		store.Submit(record)
	}
	require.NoError(t, store.Flush(ctx))
	require.NoError(t, store.Close())

	reader, err := OpenReader(opts.Path)
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()

	rejected, total, err := reader.Query(ctx, Query{Status: StatusRejected})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, rejected, 1)
	require.Equal(t, "reject-1", rejected[0].MessageID)
	require.Equal(t, CategoryRecipientUnknown, rejected[0].Category)

	categoryMatches, total, err := reader.Query(ctx, Query{Category: CategoryNetwork})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, "temp-1", categoryMatches[0].MessageID)

	failures, total, err := reader.Query(ctx, Query{Status: StatusFailure, Limit: 100})
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, failures, 2)

	oldRange, total, err := reader.Query(ctx, Query{
		Since: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		Until: time.Date(2025, 12, 31, 23, 59, 59, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Equal(t, 0, total)
	require.Empty(t, oldRange)
}

func TestStoreSubmitsHighVolumeWithoutDiskOnCaller(t *testing.T) {
	ctx := context.Background()
	opts := DefaultOptions()
	opts.Path = filepath.Join(t.TempDir(), "load.db")
	opts.MaxMessages = 100000
	opts.QueueSize = 8192
	opts.BatchSize = 512
	opts.FlushInterval = time.Second

	store, err := Open(opts, nil)
	require.NoError(t, err)
	store.Start()

	start := time.Now()
	for i := 0; i < 1000; i++ {
		store.Submit(&Record{
			MessageID: fmt.Sprintf("load-%04d", i),
			Time:      time.Now().UTC(),
			Sender:    "load@example.com",
			Recipients: []RecipientResult{{
				Address: fmt.Sprintf("rcpt-%04d@example.com", i),
				Failure: Failure{Status: StatusSuccess},
			}},
		})
	}
	submitDuration := time.Since(start)
	require.Less(t, submitDuration, 2*time.Second,
		"enqueueing 1000 records took too long: %s", submitDuration)

	require.NoError(t, store.Flush(ctx))
	require.NoError(t, store.Close())

	reader, err := OpenReader(opts.Path)
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	messages, total, err := reader.Query(ctx, Query{Sender: "load@example.com", Limit: 10000})
	require.NoError(t, err)
	require.Equal(t, 1000, total)
	require.Len(t, messages, 1000)
}
