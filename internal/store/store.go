package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
}

type MailRef struct {
	ID         int64
	Upstream   string
	MessageUID uint32
	MessageID  string
	InReplyTo  string
	References []string
	FromAddr   string
	FromHeader string
	Subject    string
	ReceivedAt time.Time
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	stmts := []string{
		`PRAGMA journal_mode = WAL;`,
		`CREATE TABLE IF NOT EXISTS kv (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS upstream_state (
			upstream TEXT PRIMARY KEY,
			last_uid INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE TABLE IF NOT EXISTS mail_refs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			upstream TEXT NOT NULL,
			message_uid INTEGER NOT NULL,
			message_id TEXT NOT NULL,
			in_reply_to TEXT NOT NULL,
			references_text TEXT NOT NULL,
			from_addr TEXT NOT NULL,
			from_header TEXT NOT NULL,
			subject TEXT NOT NULL,
			received_at TEXT NOT NULL,
			UNIQUE(upstream, message_uid)
		);`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("init sqlite schema: %w", err)
		}
	}

	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) GetLastUID(upstream string) (uint32, error) {
	var lastUID int64
	err := s.db.QueryRow(`SELECT last_uid FROM upstream_state WHERE upstream = ?`, upstream).Scan(&lastUID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("query last uid for %s: %w", upstream, err)
	}
	if lastUID < 0 {
		return 0, nil
	}
	return uint32(lastUID), nil
}

func (s *Store) SetLastUID(upstream string, uid uint32) error {
	_, err := s.db.Exec(
		`INSERT INTO upstream_state (upstream, last_uid, updated_at)
		 VALUES (?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(upstream) DO UPDATE SET last_uid = excluded.last_uid, updated_at = CURRENT_TIMESTAMP`,
		upstream,
		uid,
	)
	if err != nil {
		return fmt.Errorf("upsert last uid for %s: %w", upstream, err)
	}
	return nil
}

func (s *Store) SaveMailRef(ref MailRef) (int64, error) {
	refsText := strings.Join(ref.References, " ")
	_, err := s.db.Exec(
		`INSERT INTO mail_refs (upstream, message_uid, message_id, in_reply_to, references_text, from_addr, from_header, subject, received_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(upstream, message_uid) DO NOTHING`,
		ref.Upstream,
		ref.MessageUID,
		ref.MessageID,
		ref.InReplyTo,
		refsText,
		ref.FromAddr,
		ref.FromHeader,
		ref.Subject,
		ref.ReceivedAt.UTC().Format(time.RFC3339),
	)
	if err != nil {
		return 0, fmt.Errorf("insert mail ref: %w", err)
	}

	var id int64
	err = s.db.QueryRow(`SELECT id FROM mail_refs WHERE upstream = ? AND message_uid = ?`, ref.Upstream, ref.MessageUID).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("query mail ref id: %w", err)
	}
	return id, nil
}

func (s *Store) GetMailRef(id int64) (MailRef, error) {
	var ref MailRef
	var refsText string
	var receivedAt string
	err := s.db.QueryRow(
		`SELECT id, upstream, message_uid, message_id, in_reply_to, references_text, from_addr, from_header, subject, received_at
		 FROM mail_refs WHERE id = ?`,
		id,
	).Scan(
		&ref.ID,
		&ref.Upstream,
		&ref.MessageUID,
		&ref.MessageID,
		&ref.InReplyTo,
		&refsText,
		&ref.FromAddr,
		&ref.FromHeader,
		&ref.Subject,
		&receivedAt,
	)
	if err != nil {
		return MailRef{}, err
	}
	if refsText != "" {
		ref.References = strings.Fields(refsText)
	}
	t, err := time.Parse(time.RFC3339, receivedAt)
	if err == nil {
		ref.ReceivedAt = t
	}
	return ref, nil
}

func (s *Store) GetTelegramOffset() (int64, error) {
	return s.getInt64("telegram_offset")
}

func (s *Store) SetTelegramOffset(offset int64) error {
	return s.setInt64("telegram_offset", offset)
}

func (s *Store) getInt64(key string) (int64, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM kv WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var result int64
	_, err = fmt.Sscan(value, &result)
	if err != nil {
		return 0, err
	}
	return result, nil
}

func (s *Store) setInt64(key string, value int64) error {
	_, err := s.db.Exec(
		`INSERT INTO kv (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key,
		fmt.Sprintf("%d", value),
	)
	return err
}
