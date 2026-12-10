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

// Package vacation implements a delivery target wrapper that sends personal
// vacation auto-replies.
//
// Settings and reply deduplication state are stored in SQLite. Reply jobs are
// kept in a durable outbox so the message acceptance path only performs a
// small database transaction and never waits for an outbound SMTP transaction.
package vacation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/foxcpp/maddy/framework/address"
)

// Settings is the vacation configuration for one recipient address.
//
// Times are stored and compared as time.Time values. Start is inclusive and
// End is exclusive. A zero Start means that the setting is active immediately.
type Settings struct {
	Owner       string    `json:"owner"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
	Subject     string    `json:"subject,omitempty"`
	Body        string    `json:"body"`
	FromName    string    `json:"from_name,omitempty"`
	FromAddress string    `json:"from_address,omitempty"`
	ReplyTo     string    `json:"reply_to,omitempty"`
}

// Active reports whether now is inside the configured interval and the reply
// text is usable.
func (s Settings) Active(now time.Time) bool {
	if strings.TrimSpace(s.Body) == "" || s.End.IsZero() {
		return false
	}
	if !s.Start.IsZero() && now.Before(s.Start) {
		return false
	}
	return now.Before(s.End)
}

// Validate checks the parts of a settings record that can be checked without
// knowing the current time.
func (s Settings) Validate() error {
	if strings.TrimSpace(s.Body) == "" {
		return errors.New("vacation: reply body must not be empty")
	}
	if s.End.IsZero() {
		return errors.New("vacation: end time is required")
	}
	if !s.Start.IsZero() && !s.End.After(s.Start) {
		return errors.New("vacation: end time must be after start time")
	}
	if s.FromAddress != "" && !address.Valid(s.FromAddress) {
		return fmt.Errorf("vacation: invalid From address %q", s.FromAddress)
	}
	if s.ReplyTo != "" && !address.Valid(s.ReplyTo) {
		return fmt.Errorf("vacation: invalid Reply-To address %q", s.ReplyTo)
	}
	return nil
}

// ReplyRequest is the immutable information needed to generate one reply.
type ReplyRequest struct {
	Settings           Settings `json:"settings"`
	Sender             string   `json:"sender"`
	OriginalMessageID  string   `json:"original_message_id,omitempty"`
	OriginalSubject    string   `json:"original_subject,omitempty"`
	OriginalReferences string   `json:"original_references,omitempty"`
}

// Job is a claimed reply outbox entry.
type Job struct {
	ID            int64
	Attempts      int
	NextAttemptAt time.Time
	Request       ReplyRequest
}

// Store contains all persistent vacation state.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// OpenStore opens or creates the SQLite database at path.
func OpenStore(path string) (*Store, error) {
	if path == "" {
		path = "vacation.db"
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("vacation: create state directory: %w", err)
		}
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("vacation: open database: %w", err)
	}
	// The module's request path serializes short transactions through one
	// connection. Separate CLI processes still use SQLite's file locking.
	db.SetMaxOpenConns(1)

	store := &Store{db: db, now: time.Now}
	if _, err := db.ExecContext(context.Background(), "PRAGMA busy_timeout = 5000"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("vacation: set busy timeout: %w", err)
	}
	if _, err := db.ExecContext(context.Background(), "PRAGMA journal_mode = WAL"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("vacation: enable WAL: %w", err)
	}
	if err := store.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

// Close releases the database handle.
func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate(ctx context.Context) error {
	schema := `
CREATE TABLE IF NOT EXISTS vacation_settings (
    owner TEXT PRIMARY KEY,
    start_ms INTEGER NOT NULL,
    end_ms INTEGER NOT NULL,
    subject TEXT NOT NULL DEFAULT '',
    body TEXT NOT NULL,
    from_name TEXT NOT NULL DEFAULT '',
    from_address TEXT NOT NULL DEFAULT '',
    reply_to TEXT NOT NULL DEFAULT '',
    updated_at_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS vacation_replies (
    owner TEXT NOT NULL,
    sender TEXT NOT NULL,
    first_sent_at_ms INTEGER NOT NULL,
    last_sent_at_ms INTEGER NOT NULL,
    reply_count INTEGER NOT NULL DEFAULT 1,
    job_id INTEGER NOT NULL,
    PRIMARY KEY (owner, sender)
);

CREATE TABLE IF NOT EXISTS vacation_jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner TEXT NOT NULL,
    sender TEXT NOT NULL,
    request_json TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'pending',
    next_attempt_at_ms INTEGER NOT NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_vacation_jobs_dispatch
    ON vacation_jobs(status, next_attempt_at_ms, id);

CREATE INDEX IF NOT EXISTS idx_vacation_replies_last
    ON vacation_replies(owner, sender, last_sent_at_ms);
`
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("vacation: initialize schema: %w", err)
	}
	return nil
}

// SetSettings creates or replaces the settings for owner.
func (s *Store) SetSettings(ctx context.Context, settings Settings) error {
	owner, err := address.ForLookup(settings.Owner)
	if err != nil || !address.Valid(settings.Owner) {
		return fmt.Errorf("vacation: invalid owner address %q", settings.Owner)
	}
	settings.Owner = owner
	if settings.FromAddress != "" {
		from, err := address.ForLookup(settings.FromAddress)
		if err != nil {
			return fmt.Errorf("vacation: normalize From address: %w", err)
		}
		settings.FromAddress = from
	}
	if settings.ReplyTo != "" {
		replyTo, err := address.ForLookup(settings.ReplyTo)
		if err != nil {
			return fmt.Errorf("vacation: normalize Reply-To address: %w", err)
		}
		settings.ReplyTo = replyTo
	}
	if err := settings.Validate(); err != nil {
		return err
	}

	now := s.now().UnixMilli()
	_, err = s.db.ExecContext(ctx, `
INSERT INTO vacation_settings (
    owner, start_ms, end_ms, subject, body, from_name,
    from_address, reply_to, updated_at_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(owner) DO UPDATE SET
    start_ms = excluded.start_ms,
    end_ms = excluded.end_ms,
    subject = excluded.subject,
    body = excluded.body,
    from_name = excluded.from_name,
    from_address = excluded.from_address,
    reply_to = excluded.reply_to,
    updated_at_ms = excluded.updated_at_ms
`,
		owner, settings.Start.UTC().UnixMilli(), settings.End.UTC().UnixMilli(),
		settings.Subject, settings.Body, settings.FromName,
		settings.FromAddress, settings.ReplyTo, now)
	if err != nil {
		return fmt.Errorf("vacation: save settings: %w", err)
	}
	return nil
}

// GetSettings returns settings for owner. The boolean is false when no record
// exists.
func (s *Store) GetSettings(ctx context.Context, owner string) (Settings, bool, error) {
	canonical, err := address.ForLookup(owner)
	if err != nil {
		return Settings{}, false, fmt.Errorf("vacation: normalize owner: %w", err)
	}

	var settings Settings
	var startMS, endMS, updatedMS int64
	err = s.db.QueryRowContext(ctx, `
SELECT owner, start_ms, end_ms, subject, body, from_name,
       from_address, reply_to, updated_at_ms
FROM vacation_settings WHERE owner = ?
`, canonical).Scan(
		&settings.Owner, &startMS, &endMS, &settings.Subject, &settings.Body,
		&settings.FromName, &settings.FromAddress, &settings.ReplyTo, &updatedMS)
	if errors.Is(err, sql.ErrNoRows) {
		return Settings{}, false, nil
	}
	if err != nil {
		return Settings{}, false, fmt.Errorf("vacation: load settings: %w", err)
	}
	settings.Start = time.UnixMilli(startMS).UTC()
	settings.End = time.UnixMilli(endMS).UTC()
	return settings, true, nil
}

// ListSettings returns all configured recipients sorted by address.
func (s *Store) ListSettings(ctx context.Context) ([]Settings, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT owner, start_ms, end_ms, subject, body, from_name,
       from_address, reply_to, updated_at_ms
FROM vacation_settings ORDER BY owner`)
	if err != nil {
		return nil, fmt.Errorf("vacation: list settings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var result []Settings
	for rows.Next() {
		var settings Settings
		var startMS, endMS, updatedMS int64
		if err := rows.Scan(
			&settings.Owner, &startMS, &endMS, &settings.Subject, &settings.Body,
			&settings.FromName, &settings.FromAddress, &settings.ReplyTo, &updatedMS); err != nil {
			return nil, fmt.Errorf("vacation: scan settings: %w", err)
		}
		settings.Start = time.UnixMilli(startMS).UTC()
		settings.End = time.UnixMilli(endMS).UTC()
		result = append(result, settings)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("vacation: iterate settings: %w", err)
	}
	return result, nil
}

// DeleteSettings removes the settings for owner and returns whether a record
// was deleted.
func (s *Store) DeleteSettings(ctx context.Context, owner string) (bool, error) {
	canonical, err := address.ForLookup(owner)
	if err != nil {
		return false, fmt.Errorf("vacation: normalize owner: %w", err)
	}
	result, err := s.db.ExecContext(ctx, `DELETE FROM vacation_settings WHERE owner = ?`, canonical)
	if err != nil {
		return false, fmt.Errorf("vacation: delete settings: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("vacation: delete settings row count: %w", err)
	}
	return rows > 0, nil
}

// EnqueueReply atomically claims the sender quota for one owner/sender pair
// and inserts the reply job. It returns false when the pair was already
// contacted within window.
func (s *Store) EnqueueReply(ctx context.Context, request ReplyRequest, window time.Duration) (bool, int64, error) {
	if window <= 0 {
		window = 24 * time.Hour
	}
	owner, err := address.ForLookup(request.Settings.Owner)
	if err != nil || owner == "" {
		return false, 0, errors.New("vacation: invalid recipient address")
	}
	sender, err := address.ForLookup(request.Sender)
	if err != nil || sender == "" {
		return false, 0, errors.New("vacation: invalid sender address")
	}
	request.Settings.Owner = owner
	request.Sender = sender

	payload, err := json.Marshal(request)
	if err != nil {
		return false, 0, fmt.Errorf("vacation: encode reply request: %w", err)
	}

	now := s.now()
	nowMS := now.UnixMilli()
	cutoffMS := now.Add(-window).UnixMilli()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, fmt.Errorf("vacation: begin enqueue transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var lastSentMS int64
	err = tx.QueryRowContext(ctx, `
SELECT last_sent_at_ms FROM vacation_replies
WHERE owner = ? AND sender = ?`, owner, sender).Scan(&lastSentMS)
	switch {
	case err == nil && lastSentMS > cutoffMS:
		if err := tx.Commit(); err != nil {
			return false, 0, fmt.Errorf("vacation: commit deduplication check: %w", err)
		}
		return false, 0, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return false, 0, fmt.Errorf("vacation: check reply deduplication: %w", err)
	}

	result, err := tx.ExecContext(ctx, `
INSERT INTO vacation_jobs (
    owner, sender, request_json, attempts, status,
    next_attempt_at_ms, last_error, created_at_ms, updated_at_ms
) VALUES (?, ?, ?, 0, 'pending', ?, '', ?, ?)
`, owner, sender, string(payload), nowMS, nowMS, nowMS)
	if err != nil {
		return false, 0, fmt.Errorf("vacation: insert reply job: %w", err)
	}
	jobID, err := result.LastInsertId()
	if err != nil {
		return false, 0, fmt.Errorf("vacation: read reply job id: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO vacation_replies (
    owner, sender, first_sent_at_ms, last_sent_at_ms, reply_count, job_id
) VALUES (?, ?, ?, ?, 1, ?)
ON CONFLICT(owner, sender) DO UPDATE SET
    last_sent_at_ms = excluded.last_sent_at_ms,
    reply_count = vacation_replies.reply_count + 1,
    job_id = excluded.job_id
`, owner, sender, nowMS, nowMS, jobID)
	if err != nil {
		return false, 0, fmt.Errorf("vacation: update reply deduplication: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, 0, fmt.Errorf("vacation: commit reply job: %w", err)
	}
	return true, jobID, nil
}

// ClaimJob marks the next due pending job as processing and returns it.
// It returns nil without error when no job is due.
func (s *Store) ClaimJob(ctx context.Context) (*Job, error) {
	nowMS := s.now().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("vacation: begin claim transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var id int64
	var payload string
	var attempts int
	err = tx.QueryRowContext(ctx, `
SELECT id, request_json, attempts
FROM vacation_jobs
WHERE status = 'pending' AND next_attempt_at_ms <= ?
ORDER BY id LIMIT 1`, nowMS).Scan(&id, &payload, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("vacation: commit empty claim: %w", err)
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("vacation: select reply job: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE vacation_jobs
SET status = 'processing', attempts = attempts + 1, updated_at_ms = ?
WHERE id = ?`, nowMS, id); err != nil {
		return nil, fmt.Errorf("vacation: mark job processing: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("vacation: commit job claim: %w", err)
	}

	var request ReplyRequest
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return nil, fmt.Errorf("vacation: decode reply job %d: %w", id, err)
	}
	return &Job{ID: id, Attempts: attempts + 1, NextAttemptAt: s.now(), Request: request}, nil
}

// ResetProcessing returns jobs interrupted by a process restart to pending.
func (s *Store) ResetProcessing(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE vacation_jobs SET status = 'pending', updated_at_ms = ?
WHERE status = 'processing'`, s.now().UnixMilli())
	if err != nil {
		return fmt.Errorf("vacation: reset processing jobs: %w", err)
	}
	return nil
}

// MarkJobSent records successful delivery to the reply target.
func (s *Store) MarkJobSent(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE vacation_jobs SET status = 'sent', last_error = '', updated_at_ms = ?
WHERE id = ?`, s.now().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("vacation: mark job sent: %w", err)
	}
	return nil
}

// MarkJobRetry returns a failed job to the pending queue with a backoff.
func (s *Store) MarkJobRetry(ctx context.Context, id int64, nextAttempt time.Time, cause error) error {
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE vacation_jobs
SET status = 'pending', next_attempt_at_ms = ?, last_error = ?, updated_at_ms = ?
WHERE id = ?`, nextAttempt.UnixMilli(), message, s.now().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("vacation: schedule job retry: %w", err)
	}
	return nil
}

// MarkJobFailed permanently records that a job exhausted its attempts.
func (s *Store) MarkJobFailed(ctx context.Context, id int64, cause error) error {
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE vacation_jobs SET status = 'failed', last_error = ?, updated_at_ms = ?
WHERE id = ?`, message, s.now().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("vacation: mark job failed: %w", err)
	}
	return nil
}

// JobCounts returns the number of jobs in each status.
func (s *Store) JobCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM vacation_jobs GROUP BY status`)
	if err != nil {
		return nil, fmt.Errorf("vacation: count jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	counts := make(map[string]int)
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return nil, fmt.Errorf("vacation: scan job count: %w", err)
		}
		counts[status] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("vacation: iterate job counts: %w", err)
	}
	return counts, nil
}
