/*
Maddy Mail Server - Composable all-in-one email server.
Copyright © 2019-2026 Max Mazurov <foxcpp@disroot.org>, Maddy Mail Server contributors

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

package vacation

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testSettings(owner string, now time.Time) Settings {
	return Settings{
		Owner:   owner,
		Start:   now.Add(-time.Hour),
		End:     now.Add(24 * time.Hour),
		Subject: "Out of office",
		Body:    "I am away.",
	}
}

func TestStoreSettingsCRUDAndPersistence(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "vacation.db")
	store, err := OpenStore(dbPath)
	require.NoError(t, err)

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	settings := testSettings("Alice@Example.COM", now)
	require.NoError(t, store.SetSettings(ctx, settings))

	loaded, ok, err := store.GetSettings(ctx, "alice@example.com")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "alice@example.com", loaded.Owner)
	require.Equal(t, settings.Body, loaded.Body)
	require.Equal(t, settings.Start.UnixMilli(), loaded.Start.UnixMilli())
	require.Equal(t, settings.End.UnixMilli(), loaded.End.UnixMilli())

	settings.Body = "Updated message."
	settings.End = now.Add(48 * time.Hour)
	require.NoError(t, store.SetSettings(ctx, settings))

	list, err := store.ListSettings(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "Updated message.", list[0].Body)

	require.NoError(t, store.Close())

	reopened, err := OpenStore(dbPath)
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()

	loaded, ok, err = reopened.GetSettings(ctx, "ALICE@example.com")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "Updated message.", loaded.Body)

	removed, err := reopened.DeleteSettings(ctx, "alice@example.com")
	require.NoError(t, err)
	require.True(t, removed)
	_, ok, err = reopened.GetSettings(ctx, "alice@example.com")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestStoreReplyDeduplicationWindow(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "vacation.db"))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	current := base
	store.now = func() time.Time { return current }

	request := ReplyRequest{
		Sender:   "Bob@Example.COM",
		Settings: testSettings("alice@example.com", base),
	}

	enqueued, firstJobID, err := store.EnqueueReply(ctx, request, time.Hour)
	require.NoError(t, err)
	require.True(t, enqueued)
	require.NotZero(t, firstJobID)

	enqueued, _, err = store.EnqueueReply(ctx, request, time.Hour)
	require.NoError(t, err)
	require.False(t, enqueued, "same sender inside the window must not enqueue again")

	job, err := store.ClaimJob(ctx)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, firstJobID, job.ID)
	require.NoError(t, store.MarkJobSent(ctx, job.ID))

	current = base.Add(59 * time.Minute)
	enqueued, _, err = store.EnqueueReply(ctx, request, time.Hour)
	require.NoError(t, err)
	require.False(t, enqueued, "59 minutes is still inside a one-hour window")

	current = base.Add(61 * time.Minute)
	enqueued, secondJobID, err := store.EnqueueReply(ctx, request, time.Hour)
	require.NoError(t, err)
	require.True(t, enqueued, "after the window expires a new reply may be scheduled")
	require.NotEqual(t, firstJobID, secondJobID)

	otherSender := request
	otherSender.Sender = "carol@example.com"
	enqueued, _, err = store.EnqueueReply(ctx, otherSender, time.Hour)
	require.NoError(t, err)
	require.True(t, enqueued, "different senders have independent quotas")
}

func TestStoreJobRetryAndReset(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "vacation.db"))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	request := ReplyRequest{Sender: "bob@example.com", Settings: testSettings("alice@example.com", time.Now())}
	_, jobID, err := store.EnqueueReply(ctx, request, time.Hour)
	require.NoError(t, err)

	job, err := store.ClaimJob(ctx)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, jobID, job.ID)

	require.NoError(t, store.MarkJobRetry(ctx, jobID, time.Now().Add(time.Hour), assertError("temporary failure")))
	counts, err := store.JobCounts(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, counts["pending"])

	require.NoError(t, store.ResetProcessing(ctx))
	// The retry backoff is in the future, so ClaimJob must not return it yet.
	job, err = store.ClaimJob(ctx)
	require.NoError(t, err)
	require.Nil(t, job)

	require.NoError(t, store.MarkJobRetry(ctx, jobID, time.Now().Add(-time.Second), assertError("retry now")))
	job, err = store.ClaimJob(ctx)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, 2, job.Attempts)
	require.NoError(t, store.MarkJobFailed(ctx, jobID, assertError("permanent failure")))
	counts, err = store.JobCounts(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, counts["failed"])
}

type staticError string

func (e staticError) Error() string { return string(e) }

func assertError(message string) error { return staticError(message) }
