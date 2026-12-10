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
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/foxcpp/maddy/framework/log"
	_ "modernc.org/sqlite"
)

// Options configures the asynchronous delivery log store.
type Options struct {
	// Path is the SQLite database file.
	Path string

	// MaxMessages is the maximum number of message rows retained. Once the
	// limit is exceeded, the oldest messages and their recipient rows are
	// removed.
	MaxMessages int

	// QueueSize is the number of pending records accepted by Submit without
	// performing disk I/O on the delivery goroutine.
	QueueSize int

	// BatchSize flushes after this many records.
	BatchSize int

	// FlushInterval is the maximum delay before a partial batch is written.
	FlushInterval time.Duration
}

// DefaultOptions returns production-sized defaults.
func DefaultOptions() Options {
	return Options{
		Path:          "delivery-log.db",
		MaxMessages:   100000,
		QueueSize:     4096,
		BatchSize:     256,
		FlushInterval: 50 * time.Millisecond,
	}
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS messages (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	msg_id TEXT NOT NULL,
	scope TEXT NOT NULL DEFAULT '',
	sender TEXT NOT NULL DEFAULT '',
	sender_domain TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	category TEXT NOT NULL DEFAULT '',
	smtp_code INTEGER NOT NULL DEFAULT 0,
	enhanced_code TEXT NOT NULL DEFAULT '',
	module TEXT NOT NULL DEFAULT '',
	recipient_count INTEGER NOT NULL DEFAULT 0,
	success_count INTEGER NOT NULL DEFAULT 0,
	failure_count INTEGER NOT NULL DEFAULT 0,
	started_at_ns INTEGER NOT NULL,
	created_at_ns INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_delivery_messages_time ON messages(created_at_ns);
CREATE INDEX IF NOT EXISTS idx_delivery_messages_sender ON messages(sender);
CREATE INDEX IF NOT EXISTS idx_delivery_messages_sender_domain ON messages(sender_domain);
CREATE INDEX IF NOT EXISTS idx_delivery_messages_status ON messages(status);
CREATE INDEX IF NOT EXISTS idx_delivery_messages_category ON messages(category);
CREATE INDEX IF NOT EXISTS idx_delivery_messages_msg_id ON messages(msg_id);

CREATE TABLE IF NOT EXISTS recipients (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	message_seq INTEGER NOT NULL REFERENCES messages(seq) ON DELETE CASCADE,
	position INTEGER NOT NULL DEFAULT 0,
	address TEXT NOT NULL,
	domain TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	category TEXT NOT NULL DEFAULT '',
	smtp_code INTEGER NOT NULL DEFAULT 0,
	enhanced_code TEXT NOT NULL DEFAULT '',
	module TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_delivery_recipients_message ON recipients(message_seq);
CREATE INDEX IF NOT EXISTS idx_delivery_recipients_address ON recipients(address);
CREATE INDEX IF NOT EXISTS idx_delivery_recipients_domain ON recipients(domain);
CREATE INDEX IF NOT EXISTS idx_delivery_recipients_status ON recipients(status);
CREATE INDEX IF NOT EXISTS idx_delivery_recipients_category ON recipients(category);
`

// Store asynchronously persists delivery records to SQLite and serves queries.
type Store struct {
	opts   Options
	db     *sql.DB
	logger *log.Logger
	reader bool

	records  chan *Record
	barriers chan chan struct{}
	stop     chan struct{}

	startOnce sync.Once
	closeOnce sync.Once
	dbOnce    sync.Once
	closed    atomic.Bool
	wg        sync.WaitGroup

	insertMessage   *sql.Stmt
	insertRecipient *sql.Stmt
}

// Open creates and migrates the database but does not start the writer.
func Open(opts Options, logger *log.Logger) (*Store, error) {
	if logger == nil {
		logger = log.DefaultLogger.Sublogger("delivery_log")
	}
	if opts.Path == "" {
		return nil, errors.New("deliverylog: database path is required")
	}
	if opts.MaxMessages <= 0 {
		return nil, errors.New("deliverylog: max_messages must be positive")
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = DefaultOptions().QueueSize
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultOptions().BatchSize
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = DefaultOptions().FlushInterval
	}

	if opts.Path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(opts.Path), 0o700); err != nil {
			return nil, fmt.Errorf("deliverylog: create database directory: %w", err)
		}
	}

	db, err := sql.Open("sqlite", opts.Path)
	if err != nil {
		return nil, fmt.Errorf("deliverylog: open database: %w", err)
	}
	// The writer uses one connection so batch transactions and retention are
	// serialized without lock contention.
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA foreign_keys=ON",
		"PRAGMA busy_timeout=5000",
	}
	for _, pragma := range pragmas {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("deliverylog: set %s: %w", pragma, err)
		}
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("deliverylog: create schema: %w", err)
	}
	if opts.Path != ":memory:" {
		if err := os.Chmod(opts.Path, 0o600); err != nil && !os.IsNotExist(err) {
			logger.Debugf("failed to tighten delivery log permissions: %v", err)
		}
	}

	insertMessage, err := db.Prepare(`
INSERT INTO messages (
	msg_id, scope, sender, sender_domain, status, category, smtp_code,
	enhanced_code, module, recipient_count, success_count, failure_count,
	started_at_ns, created_at_ns
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	insertRecipient, err := db.Prepare(`
INSERT INTO recipients (
	message_seq, position, address, domain, status, category, smtp_code,
	enhanced_code, module
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{
		opts:            opts,
		db:              db,
		logger:          logger,
		records:         make(chan *Record, opts.QueueSize),
		barriers:        make(chan chan struct{}),
		stop:            make(chan struct{}),
		insertMessage:   insertMessage,
		insertRecipient: insertRecipient,
	}, nil
}

// Start launches the asynchronous batch writer.
func (s *Store) Start() {
	s.startOnce.Do(func() {
		s.wg.Add(1)
		go s.worker()
	})
}

// Submit enqueues a record. The calling delivery goroutine performs no file or
// database I/O. Backpressure is limited to channel insertion; the writer is
// sized for at least the required 100 messages/s workload.
func (s *Store) Submit(record *Record) {
	if s == nil || record == nil || s.reader || s.closed.Load() {
		return
	}
	select {
	case s.records <- record:
	case <-s.stop:
	}
}

// Flush waits until all records submitted before the call have been written.
// It is primarily useful for tests and graceful administrative checks.
func (s *Store) Flush(ctx context.Context) error {
	if s == nil || s.reader || s.closed.Load() {
		return nil
	}
	done := make(chan struct{})
	select {
	case s.barriers <- done:
	case <-s.stop:
		return errors.New("deliverylog: store is closed")
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops the writer after flushing the current batch and closes the DB.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	if s.reader {
		return s.db.Close()
	}
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.stop)
	})
	s.wg.Wait()
	var closeErr error
	s.dbOnce.Do(func() {
		closeErr = s.closeDB()
	})
	return closeErr
}

func (s *Store) closeDB() error {
	defer func() { _ = s.insertMessage.Close() }()
	defer func() { _ = s.insertRecipient.Close() }()
	return s.db.Close()
}

func (s *Store) worker() {
	defer s.wg.Done()
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.Error("delivery log writer panicked",
				fmt.Errorf("%v\n%s", recovered, debug.Stack()))
		}
	}()

	ticker := time.NewTicker(s.opts.FlushInterval)
	defer ticker.Stop()
	batch := make([]*Record, 0, s.opts.BatchSize)

	flush := func() {
		if len(batch) == 0 {
			return
		}
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					s.logger.Error("delivery log batch writer panicked",
						fmt.Errorf("%v\n%s", recovered, debug.Stack()))
				}
			}()
			s.writeBatch(batch)
		}()
		batch = batch[:0]
	}
	drain := func() {
		for {
			select {
			case record := <-s.records:
				if record != nil {
					batch = append(batch, record)
				}
				if len(batch) >= s.opts.BatchSize {
					flush()
				}
			default:
				return
			}
		}
	}

	for {
		select {
		case record := <-s.records:
			if record != nil {
				batch = append(batch, record)
			}
			if len(batch) >= s.opts.BatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case done := <-s.barriers:
			drain()
			flush()
			close(done)
		case <-s.stop:
			drain()
			flush()
			return
		}
	}
}

func (s *Store) writeBatch(batch []*Record) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.logger.Error("delivery log batch begin failed", err)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	messageStmt := tx.StmtContext(ctx, s.insertMessage)
	recipientStmt := tx.StmtContext(ctx, s.insertRecipient)
	defer func() { _ = messageStmt.Close() }()
	defer func() { _ = recipientStmt.Close() }()

	for _, record := range batch {
		if err := s.insertRecordTx(ctx, tx, messageStmt, recipientStmt, record); err != nil {
			s.logger.Error("delivery log record insert failed", err)
			return
		}
	}

	var total int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages").Scan(&total); err != nil {
		s.logger.Error("delivery log retention count failed", err)
		return
	}
	if total > int64(s.opts.MaxMessages) {
		excess := total - int64(s.opts.MaxMessages)
		// Select the oldest sequences first. The subquery form is supported by
		// SQLite builds without UPDATE/DELETE LIMIT extensions. Foreign-key
		// cascade removes their recipient rows.
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM messages WHERE seq IN (
				SELECT seq FROM messages ORDER BY seq ASC LIMIT ?
			)`, excess); err != nil {
			s.logger.Error("delivery log retention cleanup failed", err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		s.logger.Error("delivery log batch commit failed", err)
		return
	}
	committed = true
}

func (s *Store) insertRecordTx(ctx context.Context, tx *sql.Tx, messageStmt, recipientStmt *sql.Stmt, record *Record) error {
	now := time.Now().UTC()
	if record.Time.IsZero() {
		record.Time = now
	} else {
		record.Time = record.Time.UTC()
	}
	if record.StartedAt.IsZero() {
		record.StartedAt = record.Time
	} else {
		record.StartedAt = record.StartedAt.UTC()
	}

	messageID := cleanText(record.MessageID, 128)
	scope := cleanText(record.Scope, 128)
	sender := CanonicalAddress(record.Sender)
	senderDomain := record.SenderDomain
	if senderDomain == "" {
		senderDomain = DomainOf(sender)
	} else {
		senderDomain = stringsToLowerTrim(record.SenderDomain)
	}

	status := AggregateStatus(record.Recipients, record.Failure)
	primary := primaryFailure(record)
	successCount, failureCount := countRecipients(record.Recipients)

	result, err := messageStmt.ExecContext(ctx,
		messageID, scope, sender, senderDomain, string(status),
		string(primary.Category), primary.Code, primary.EnhancedCode, cleanText(primary.Module, 128),
		len(record.Recipients), successCount, failureCount,
		record.StartedAt.UnixNano(), record.Time.UnixNano())
	if err != nil {
		return err
	}
	seq, err := result.LastInsertId()
	if err != nil {
		return err
	}

	for position, recipient := range record.Recipients {
		address := CanonicalAddress(recipient.Address)
		domain := recipient.Domain
		if domain == "" {
			domain = DomainOf(address)
		} else {
			domain = stringsToLowerTrim(domain)
		}
		if _, err := recipientStmt.ExecContext(ctx,
			seq, position, address, domain, string(recipient.Status),
			string(recipient.Category), recipient.Code, recipient.EnhancedCode,
			cleanText(recipient.Module, 128)); err != nil {
			return err
		}
	}
	return nil
}

func primaryFailure(record *Record) Failure {
	if record.Failure != nil {
		return *record.Failure
	}
	for _, recipient := range record.Recipients {
		if recipient.Status != StatusSuccess && recipient.Status != "" {
			return recipient.Failure
		}
	}
	return Failure{Status: StatusSuccess}
}

func countRecipients(recipients []RecipientResult) (success int, failed int) {
	for _, recipient := range recipients {
		if recipient.Status == StatusSuccess {
			success++
		} else {
			failed++
		}
	}
	return success, failed
}

func stringsToLowerTrim(value string) string {
	return cleanText(strings.ToLower(value), 255)
}
