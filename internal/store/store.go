package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// Message represents a queued Discord webhook payload.
type Message struct {
	ID           int64
	ReceivedAt   time.Time
	WebhookID    string
	WebhookToken string
	Method       string // HTTP method to replay: POST (execute webhook) or PATCH (modify webhook)
	ContentType  string
	Query        string // raw query string from the ingest URL (e.g. "thread_id=123"), forwarded to Discord
	Payload      []byte
	Part         int // 1-based position when an oversized message was split; 1 otherwise
	Parts        int // total parts the original message was split into; 1 if not split
	RetryCount   int
	LastError    string
	LastAttempt  *time.Time
}

// Store is the durable queue backed by SQLite.
type Store struct {
	db *sql.DB
}

// Open opens (or creates) the SQLite database at path and initializes the schema.
func Open(path string) (*Store, error) {
	dir := filepath.Dir(path)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil, fmt.Errorf("data directory %q does not exist (running as uid:gid %d:%d): create it and set ownership accordingly", dir, os.Getuid(), os.Getgid())
	}
	tmp, err := os.CreateTemp(dir, ".write-test-*")
	if err != nil {
		return nil, fmt.Errorf("data directory %q is not writable (running as uid:gid %d:%d): check ownership and permissions", dir, os.Getuid(), os.Getgid())
	}
	tmp.Close()
	os.Remove(tmp.Name())

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}

	// Single connection: serializes all reads and writes, avoids SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{db: db}
	if err := s.init(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) init() error {
	pragmas := []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA foreign_keys=ON",
	}
	for _, p := range pragmas {
		if _, err := s.db.Exec(p); err != nil {
			return fmt.Errorf("pragma %q: %w", p, err)
		}
	}

	_, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS messages (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			received_at   DATETIME NOT NULL DEFAULT (datetime('now')),
			webhook_id    TEXT NOT NULL,
			webhook_token TEXT NOT NULL,
			content_type  TEXT NOT NULL,
			payload       BLOB NOT NULL,
			status        TEXT NOT NULL DEFAULT 'pending',
			retry_count   INTEGER NOT NULL DEFAULT 0,
			last_error    TEXT,
			last_attempt  DATETIME
		);
		CREATE INDEX IF NOT EXISTS idx_messages_status_id
			ON messages (status, id);
		DROP INDEX IF EXISTS idx_messages_status_received;
	`)
	if err != nil {
		return fmt.Errorf("create schema: %w", err)
	}

	// Migrations for databases created by older versions.
	if err := s.addColumnIfMissing("messages", "query", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := s.addColumnIfMissing("messages", "method", "TEXT NOT NULL DEFAULT 'POST'"); err != nil {
		return err
	}
	if err := s.addColumnIfMissing("messages", "part", "INTEGER NOT NULL DEFAULT 1"); err != nil {
		return err
	}
	if err := s.addColumnIfMissing("messages", "parts", "INTEGER NOT NULL DEFAULT 1"); err != nil {
		return err
	}
	return nil
}

// addColumnIfMissing adds a column to an existing table if it is not already present.
func (s *Store) addColumnIfMissing(table, column, definition string) error {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("table_info %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid       int
			name      string
			ctype     string
			notnull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			return fmt.Errorf("scan table_info %s: %w", table, err)
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("table_info %s: %w", table, err)
	}
	rows.Close()

	if _, err := s.db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition)); err != nil {
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}
	return nil
}

// ResetInFlight resets any messages stuck in_flight (from a previous crash) back to pending.
// Returns the number of messages reset.
func (s *Store) ResetInFlight() (int64, error) {
	res, err := s.db.Exec(`UPDATE messages SET status = 'pending' WHERE status = 'in_flight'`)
	if err != nil {
		return 0, fmt.Errorf("reset in_flight: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// Payload is one request body to deliver to Discord.
type Payload struct {
	ContentType string
	Body        []byte
}

// Enqueue adds a request to the queue and returns the IDs of its rows. A
// message split into several payloads is stored atomically as consecutive
// rows, which are delivered in order. method is the HTTP method to replay
// (POST or PATCH); query is the raw query string from the ingest URL,
// forwarded verbatim to Discord with every payload.
func (s *Store) Enqueue(method, webhookID, webhookToken, query string, payloads []Payload) ([]int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("enqueue: begin: %w", err)
	}
	defer tx.Rollback()

	ids := make([]int64, 0, len(payloads))
	for i, p := range payloads {
		res, err := tx.Exec(
			`INSERT INTO messages (method, webhook_id, webhook_token, content_type, query, payload, part, parts)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			method, webhookID, webhookToken, p.ContentType, query, p.Body, i+1, len(payloads),
		)
		if err != nil {
			return nil, fmt.Errorf("enqueue: %w", err)
		}
		id, _ := res.LastInsertId()
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("enqueue: commit: %w", err)
	}
	return ids, nil
}

// NextPending returns the oldest pending message, or nil if the queue is empty.
func (s *Store) NextPending() (*Message, error) {
	row := s.db.QueryRow(`
		SELECT id, received_at, webhook_id, webhook_token, method, content_type, query, payload,
		       part, parts, retry_count, COALESCE(last_error, ''), last_attempt
		FROM messages
		WHERE status = 'pending'
		ORDER BY id ASC
		LIMIT 1
	`)

	var m Message
	var lastAttempt sql.NullTime
	err := row.Scan(
		&m.ID, &m.ReceivedAt, &m.WebhookID, &m.WebhookToken, &m.Method,
		&m.ContentType, &m.Query, &m.Payload,
		&m.Part, &m.Parts, &m.RetryCount, &m.LastError, &lastAttempt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("next pending: %w", err)
	}
	if lastAttempt.Valid {
		m.LastAttempt = &lastAttempt.Time
	}
	return &m, nil
}

// MarkInFlight marks a message as currently being sent.
func (s *Store) MarkInFlight(id int64) error {
	_, err := s.db.Exec(
		`UPDATE messages SET status = 'in_flight', last_attempt = datetime('now') WHERE id = ?`,
		id,
	)
	return err
}

// MarkFailed returns a message to pending after a failed delivery attempt,
// incrementing its retry count and recording the error.
func (s *Store) MarkFailed(id int64, errMsg string) error {
	_, err := s.db.Exec(
		`UPDATE messages SET status = 'pending', retry_count = retry_count + 1, last_error = ? WHERE id = ?`,
		errMsg, id,
	)
	return err
}

// MarkRejected moves a message to the terminal 'rejected' status after Discord
// permanently refused it (e.g. HTTP 400 for an invalid payload, 404 for a deleted
// webhook). The row is kept for inspection and is no longer retried or counted
// in the queue depth.
func (s *Store) MarkRejected(id int64, errMsg string) error {
	_, err := s.db.Exec(
		`UPDATE messages SET status = 'rejected', retry_count = retry_count + 1, last_error = ? WHERE id = ?`,
		errMsg, id,
	)
	return err
}

// MarkSent deletes a successfully delivered message from the queue.
func (s *Store) MarkSent(id int64) error {
	_, err := s.db.Exec(`DELETE FROM messages WHERE id = ?`, id)
	return err
}

// QueueItem is a redacted view of a queued message, safe to expose via the API.
// webhook_token and payload are intentionally omitted.
type QueueItem struct {
	ID          int64      `json:"id"`
	ReceivedAt  time.Time  `json:"received_at"`
	WebhookID   string     `json:"webhook_id"`
	Method      string     `json:"method"`
	Query       string     `json:"query,omitempty"`
	Part        int        `json:"part,omitempty"`  // only set for split messages
	Parts       int        `json:"parts,omitempty"` // only set for split messages
	Status      string     `json:"status"`
	RetryCount  int        `json:"retry_count"`
	LastError   string     `json:"last_error,omitempty"`
	LastAttempt *time.Time `json:"last_attempt,omitempty"`
}

// ListQueue returns all messages currently in the queue, ordered oldest first.
func (s *Store) ListQueue() ([]QueueItem, error) {
	rows, err := s.db.Query(`
		SELECT id, received_at, webhook_id, method, query, part, parts, status,
		       retry_count, COALESCE(last_error, ''), last_attempt
		FROM messages
		ORDER BY id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list queue: %w", err)
	}
	defer rows.Close()

	var items []QueueItem
	for rows.Next() {
		var item QueueItem
		var lastAttempt sql.NullTime
		if err := rows.Scan(
			&item.ID, &item.ReceivedAt, &item.WebhookID, &item.Method, &item.Query, &item.Part, &item.Parts, &item.Status,
			&item.RetryCount, &item.LastError, &lastAttempt,
		); err != nil {
			return nil, fmt.Errorf("scan queue item: %w", err)
		}
		if lastAttempt.Valid {
			item.LastAttempt = &lastAttempt.Time
		}
		if item.Parts <= 1 {
			item.Part, item.Parts = 0, 0 // omit for messages that weren't split
		}
		items = append(items, item)
	}
	if items == nil {
		items = []QueueItem{}
	}
	return items, rows.Err()
}

// Delete removes a single message by ID regardless of status, except in_flight.
// Returns true if a row was deleted, false if the ID was not found or is in_flight.
func (s *Store) Delete(id int64) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM messages WHERE id = ? AND status != 'in_flight'`, id)
	if err != nil {
		return false, fmt.Errorf("delete message: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteAllPending removes all messages that are not in_flight.
// Returns the number of rows deleted.
func (s *Store) DeleteAllPending(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE status != 'in_flight'`)
	if err != nil {
		return 0, fmt.Errorf("delete all pending: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// QueueDepth returns the number of messages still awaiting delivery
// (pending or in_flight). Rejected messages are not counted.
func (s *Store) QueueDepth() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE status != 'rejected'`).Scan(&n)
	return n, err
}

// RejectedCount returns the number of messages Discord permanently rejected
// that are still stored for inspection.
func (s *Store) RejectedCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE status = 'rejected'`).Scan(&n)
	return n, err
}

// Close closes the database connection.
func (s *Store) Close() error {
	return s.db.Close()
}
