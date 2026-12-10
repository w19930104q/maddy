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
	"strings"
	"time"
)

// Reader is a read-only query handle for an existing delivery log database.
type Reader struct {
	db *sql.DB
}

// OpenReader opens an existing database for CLI and administrative queries.
func OpenReader(path string) (*Reader, error) {
	if path == "" {
		return nil, errors.New("deliverylog: database path is required")
	}
	if path != ":memory:" {
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("deliverylog: open database: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("deliverylog: open query database: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA query_only=ON"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("deliverylog: set query-only mode: %w", err)
	}
	return &Reader{db: db}, nil
}

// Close releases the query database handle.
func (r *Reader) Close() error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.Close()
}

// Query returns matching messages in newest-first order and the total number
// of matching messages before pagination.
func (s *Store) Query(ctx context.Context, q Query) ([]Message, int, error) {
	return queryDB(ctx, s.db, q)
}

// Query implements querying for a standalone reader.
func (r *Reader) Query(ctx context.Context, q Query) ([]Message, int, error) {
	return queryDB(ctx, r.db, q)
}

func queryDB(ctx context.Context, db *sql.DB, q Query) ([]Message, int, error) {
	where, args := buildWhere(q)

	var total int
	countQuery := "SELECT COUNT(*) FROM messages m WHERE " + where
	if err := db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("deliverylog: count records: %w", err)
	}

	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 10000 {
		limit = 10000
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}

	rows, err := db.QueryContext(ctx, `
SELECT m.seq, m.msg_id, m.scope, m.sender, m.sender_domain, m.status,
       m.category, m.smtp_code, m.enhanced_code, m.module,
       m.recipient_count, m.success_count, m.failure_count,
       m.started_at_ns, m.created_at_ns
FROM messages m
WHERE `+where+`
ORDER BY m.seq DESC
LIMIT ? OFFSET ?`, append(append([]any{}, args...), limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("deliverylog: query records: %w", err)
	}
	defer func() { _ = rows.Close() }()

	messages := make([]Message, 0)
	seqByIndex := make(map[int64]int)
	seqs := make([]int64, 0)
	for rows.Next() {
		var msg Message
		var status, category, enhanced, moduleName string
		var code, recipientCount, successCount, failureCount int
		var startedNS, createdNS int64
		if err := rows.Scan(
			&msg.Seq, &msg.MessageID, &msg.Scope, &msg.Sender, &msg.SenderDomain,
			&status, &category, &code, &enhanced, &moduleName,
			&recipientCount, &successCount, &failureCount, &startedNS, &createdNS,
		); err != nil {
			return nil, 0, fmt.Errorf("deliverylog: scan record: %w", err)
		}
		msg.Status = Status(status)
		msg.Category = Category(category)
		msg.Code = code
		msg.EnhancedCode = enhanced
		msg.Module = moduleName
		msg.RecipientCount = recipientCount
		msg.SuccessCount = successCount
		msg.Time = time.Unix(0, createdNS).UTC()
		msg.StartedAt = time.Unix(0, startedNS).UTC()
		seqByIndex[msg.Seq] = len(messages)
		seqs = append(seqs, msg.Seq)
		messages = append(messages, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("deliverylog: iterate records: %w", err)
	}

	if len(seqs) > 0 {
		recipients, err := loadRecipients(ctx, db, seqs)
		if err != nil {
			return nil, 0, err
		}
		for _, recipient := range recipients {
			index, ok := seqByIndex[recipient.MessageSeq]
			if !ok {
				continue
			}
			messages[index].Recipients = append(messages[index].Recipients, recipient.Result)
		}
	}

	return messages, total, nil
}

type storedRecipient struct {
	MessageSeq int64
	Result     RecipientResult
}

func loadRecipients(ctx context.Context, db *sql.DB, seqs []int64) ([]storedRecipient, error) {
	placeholders := strings.Repeat("?,", len(seqs))
	placeholders = strings.TrimSuffix(placeholders, ",")
	args := make([]any, len(seqs))
	for i, seq := range seqs {
		args[i] = seq
	}
	rows, err := db.QueryContext(ctx, `
SELECT message_seq, address, domain, status, category, smtp_code,
       enhanced_code, module
FROM recipients
WHERE message_seq IN (`+placeholders+`)
ORDER BY message_seq, position, seq`, args...)
	if err != nil {
		return nil, fmt.Errorf("deliverylog: query recipients: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make([]storedRecipient, 0)
	for rows.Next() {
		var item storedRecipient
		var status, category, enhanced, moduleName string
		var code int
		if err := rows.Scan(
			&item.MessageSeq, &item.Result.Address, &item.Result.Domain,
			&status, &category, &code, &enhanced, &moduleName,
		); err != nil {
			return nil, fmt.Errorf("deliverylog: scan recipient: %w", err)
		}
		item.Result.Status = Status(status)
		item.Result.Category = Category(category)
		item.Result.Code = code
		item.Result.EnhancedCode = enhanced
		item.Result.Module = moduleName
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("deliverylog: iterate recipients: %w", err)
	}
	return result, nil
}

func buildWhere(q Query) (string, []any) {
	conditions := []string{"1=1"}
	args := make([]any, 0, 8)

	if !q.Since.IsZero() {
		conditions = append(conditions, "m.created_at_ns >= ?")
		args = append(args, q.Since.UTC().UnixNano())
	}
	if !q.Until.IsZero() {
		conditions = append(conditions, "m.created_at_ns <= ?")
		args = append(args, q.Until.UTC().UnixNano())
	}
	if sender := CanonicalAddress(q.Sender); sender != "" {
		conditions = append(conditions, "m.sender = ?")
		args = append(args, sender)
	}
	if messageID := cleanText(q.MessageID, 128); messageID != "" {
		conditions = append(conditions, "m.msg_id = ?")
		args = append(args, messageID)
	}
	if category := cleanText(string(q.Category), 64); category != "" {
		conditions = append(conditions, `(
			m.category = ? OR EXISTS (
				SELECT 1 FROM recipients rc
				WHERE rc.message_seq = m.seq AND rc.category = ?
			))`)
		args = append(args, category, category)
	}
	if recipient := CanonicalAddress(q.Recipient); recipient != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM recipients r
			WHERE r.message_seq = m.seq AND r.address = ?)`)
		args = append(args, recipient)
	}
	if q.Status != "" {
		switch q.Status {
		case StatusFailure:
			conditions = append(conditions, `(
				m.status IN (?, ?, ?, ?) OR EXISTS (
					SELECT 1 FROM recipients r
					WHERE r.message_seq = m.seq
					  AND r.status IN (?, ?, ?, ?)))`)
			failureStatuses := []Status{StatusTemporary, StatusPermanent, StatusRejected, StatusPartial}
			for _, status := range failureStatuses {
				args = append(args, string(status))
			}
			for _, status := range failureStatuses {
				args = append(args, string(status))
			}
		case StatusSuccess:
			conditions = append(conditions, "m.status = ?")
			args = append(args, string(StatusSuccess))
		default:
			conditions = append(conditions, `(
				m.status = ? OR EXISTS (
					SELECT 1 FROM recipients r
					WHERE r.message_seq = m.seq AND r.status = ?))`)
			args = append(args, string(q.Status), string(q.Status))
		}
	}

	return strings.Join(conditions, " AND "), args
}
