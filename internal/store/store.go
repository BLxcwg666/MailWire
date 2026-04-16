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
	ID          int64
	Upstream    string
	MessageUID  uint32
	MessageID   string
	InReplyTo   string
	ReplyToAddr string
	References  []string
	FromAddr    string
	FromHeader  string
	Subject     string
	Preview     string
	PreviewHTML string
	ReceivedAt  time.Time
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
			reply_to_addr TEXT NOT NULL DEFAULT '',
			references_text TEXT NOT NULL,
			from_addr TEXT NOT NULL,
			from_header TEXT NOT NULL,
			subject TEXT NOT NULL,
			received_at TEXT NOT NULL,
			telegram_notified INTEGER NOT NULL DEFAULT 0,
			UNIQUE(upstream, message_uid)
		);`,
		`CREATE TABLE IF NOT EXISTS mail_previews (
			mail_ref_id INTEGER PRIMARY KEY,
			preview_text TEXT NOT NULL,
			preview_html TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS telegram_message_refs (
			chat_id INTEGER NOT NULL,
			message_id INTEGER NOT NULL,
			mail_ref_id INTEGER NOT NULL,
			PRIMARY KEY (chat_id, message_id)
		);`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("init sqlite schema: %w", err)
		}
	}
	if err := ensureMailRefColumns(db); err != nil {
		db.Close()
		return nil, err
	}

	return &Store{db: db}, nil
}

func ensureMailRefColumns(db *sql.DB) error {
	alterStatements := []string{
		`ALTER TABLE mail_refs ADD COLUMN reply_to_addr TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE mail_refs ADD COLUMN telegram_notified INTEGER NOT NULL DEFAULT 0`,
	}
	for _, stmt := range alterStatements {
		if _, err := db.Exec(stmt); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return fmt.Errorf("migrate mail_refs schema: %w", err)
		}
	}
	return nil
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

func (s *Store) SaveMailRef(ref MailRef) (int64, bool, error) {
	refsText := strings.Join(ref.References, " ")
	result, err := s.db.Exec(
		`INSERT INTO mail_refs (upstream, message_uid, message_id, in_reply_to, reply_to_addr, references_text, from_addr, from_header, subject, received_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(upstream, message_uid) DO UPDATE SET
		 	message_id = excluded.message_id,
		 	in_reply_to = excluded.in_reply_to,
		 	reply_to_addr = excluded.reply_to_addr,
		 	references_text = excluded.references_text,
		 	from_addr = excluded.from_addr,
		 	from_header = excluded.from_header,
		 	subject = excluded.subject,
		 	received_at = excluded.received_at`,
		ref.Upstream,
		ref.MessageUID,
		ref.MessageID,
		ref.InReplyTo,
		ref.ReplyToAddr,
		refsText,
		ref.FromAddr,
		ref.FromHeader,
		ref.Subject,
		ref.ReceivedAt.UTC().Format(time.RFC3339),
	)
	if err != nil {
		return 0, false, fmt.Errorf("insert mail ref: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return 0, false, fmt.Errorf("mail ref rows affected: %w", err)
	}

	var id int64
	err = s.db.QueryRow(`SELECT id FROM mail_refs WHERE upstream = ? AND message_uid = ?`, ref.Upstream, ref.MessageUID).Scan(&id)
	if err != nil {
		return 0, false, fmt.Errorf("query mail ref id: %w", err)
	}

	_, err = s.db.Exec(
		`INSERT INTO mail_previews (mail_ref_id, preview_text, preview_html)
		 VALUES (?, ?, ?)
		 ON CONFLICT(mail_ref_id) DO UPDATE SET preview_text = excluded.preview_text, preview_html = excluded.preview_html`,
		id,
		ref.Preview,
		ref.PreviewHTML,
	)
	if err != nil {
		return 0, false, fmt.Errorf("upsert mail preview: %w", err)
	}
	return id, inserted > 0, nil
}

func (s *Store) GetMailRef(id int64) (MailRef, error) {
	var ref MailRef
	var refsText string
	var receivedAt string
	err := s.db.QueryRow(
		`SELECT id, upstream, message_uid, message_id, in_reply_to, reply_to_addr, references_text, from_addr, from_header, subject, received_at
		 FROM mail_refs WHERE id = ?`,
		id,
	).Scan(
		&ref.ID,
		&ref.Upstream,
		&ref.MessageUID,
		&ref.MessageID,
		&ref.InReplyTo,
		&ref.ReplyToAddr,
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
	_ = s.db.QueryRow(
		`SELECT preview_text, preview_html FROM mail_previews WHERE mail_ref_id = ?`,
		id,
	).Scan(&ref.Preview, &ref.PreviewHTML)
	return ref, nil
}

func (s *Store) IsMailRefNotified(id int64) (bool, error) {
	var notified int64
	err := s.db.QueryRow(`SELECT telegram_notified FROM mail_refs WHERE id = ?`, id).Scan(&notified)
	if err != nil {
		return false, fmt.Errorf("query mail ref notification state: %w", err)
	}
	return notified != 0, nil
}

func (s *Store) MarkMailRefNotified(id int64) error {
	_, err := s.db.Exec(`UPDATE mail_refs SET telegram_notified = 1 WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("mark mail ref notified: %w", err)
	}
	return nil
}

func (s *Store) SaveTelegramMessageRef(chatID int64, messageID int64, mailRefID int64) error {
	_, err := s.db.Exec(
		`INSERT INTO telegram_message_refs (chat_id, message_id, mail_ref_id)
		 VALUES (?, ?, ?)
		 ON CONFLICT(chat_id, message_id) DO UPDATE SET mail_ref_id = excluded.mail_ref_id`,
		chatID,
		messageID,
		mailRefID,
	)
	if err != nil {
		return fmt.Errorf("upsert telegram message ref: %w", err)
	}
	return nil
}

func (s *Store) GetMailRefByTelegramMessage(chatID int64, messageID int64) (MailRef, error) {
	var mailRefID int64
	err := s.db.QueryRow(
		`SELECT mail_ref_id FROM telegram_message_refs WHERE chat_id = ? AND message_id = ?`,
		chatID,
		messageID,
	).Scan(&mailRefID)
	if err != nil {
		return MailRef{}, err
	}
	return s.GetMailRef(mailRefID)
}

func (s *Store) GetTelegramOffset() (int64, error) {
	return s.getInt64("telegram_offset")
}

func (s *Store) SetTelegramOffset(offset int64) error {
	return s.setInt64("telegram_offset", offset)
}

func (s *Store) GetOrInitFirstStartupTime(now time.Time) (time.Time, error) {
	const key = "first_startup_time"
	value, err := s.getString(key)
	if err != nil {
		return time.Time{}, err
	}
	if value != "" {
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse %s: %w", key, err)
		}
		return parsed, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if err := s.setString(key, now.Format(time.RFC3339Nano)); err != nil {
		return time.Time{}, err
	}
	return now, nil
}

func (s *Store) getInt64(key string) (int64, error) {
	value, err := s.getString(key)
	if err != nil || value == "" {
		return 0, err
	}
	var result int64
	_, err = fmt.Sscan(value, &result)
	if err != nil {
		return 0, err
	}
	return result, nil
}

func (s *Store) getString(key string) (string, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM kv WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return value, nil
}

func (s *Store) setInt64(key string, value int64) error {
	return s.setString(key, fmt.Sprintf("%d", value))
}

func (s *Store) setString(key string, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO kv (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key,
		value,
	)
	return err
}
