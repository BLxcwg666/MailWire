package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestMailRefNotificationState(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer st.Close()

	refID, inserted, err := st.SaveMailRef(MailRef{
		Upstream:    "test",
		MessageUID:  1,
		MessageID:   "<1@test>",
		ReplyToAddr: "reply@example.com",
		Attachments: []string{"one.pdf", "two.png"},
		FromAddr:    "from@example.com",
		FromHeader:  "From Example <from@example.com>",
		Subject:     "hello",
		ReceivedAt:  time.Now(),
	})
	if err != nil {
		t.Fatalf("SaveMailRef(): %v", err)
	}
	if !inserted {
		t.Fatal("SaveMailRef() should insert first mail ref")
	}

	ref, err := st.GetMailRef(refID)
	if err != nil {
		t.Fatalf("GetMailRef(): %v", err)
	}
	if ref.ReplyToAddr != "reply@example.com" {
		t.Fatalf("ReplyToAddr = %q, want %q", ref.ReplyToAddr, "reply@example.com")
	}
	if len(ref.Attachments) != 2 || ref.Attachments[0] != "one.pdf" || ref.Attachments[1] != "two.png" {
		t.Fatalf("Attachments = %#v", ref.Attachments)
	}

	notified, err := st.IsMailRefNotified(refID)
	if err != nil {
		t.Fatalf("IsMailRefNotified(): %v", err)
	}
	if notified {
		t.Fatal("mail ref should start unnotified")
	}

	if err := st.MarkMailRefNotified(refID); err != nil {
		t.Fatalf("MarkMailRefNotified(): %v", err)
	}

	notified, err = st.IsMailRefNotified(refID)
	if err != nil {
		t.Fatalf("IsMailRefNotified(): %v", err)
	}
	if !notified {
		t.Fatal("mail ref should be marked notified")
	}
}

func TestOpenMigratesExistingMailRefSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}

	legacyStatements := []string{
		`CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);`,
		`CREATE TABLE upstream_state (upstream TEXT PRIMARY KEY, last_uid INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP);`,
		`CREATE TABLE mail_refs (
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
		`CREATE TABLE mail_previews (mail_ref_id INTEGER PRIMARY KEY, preview_text TEXT NOT NULL, preview_html TEXT NOT NULL);`,
		`CREATE TABLE telegram_message_refs (chat_id INTEGER NOT NULL, message_id INTEGER NOT NULL, mail_ref_id INTEGER NOT NULL, PRIMARY KEY (chat_id, message_id));`,
	}
	for _, stmt := range legacyStatements {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("Exec(%q): %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close(): %v", err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer st.Close()

	if _, _, err := st.SaveMailRef(MailRef{
		Upstream:    "test",
		MessageUID:  2,
		MessageID:   "<2@test>",
		ReplyToAddr: "reply@example.com",
		Attachments: []string{"one.pdf"},
		FromAddr:    "from@example.com",
		FromHeader:  "From Example <from@example.com>",
		Subject:     "hello",
		ReceivedAt:  time.Now(),
	}); err != nil {
		t.Fatalf("SaveMailRef() after migration: %v", err)
	}
}

func TestExpandedTelegramMessageLifecycle(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer st.Close()

	if err := st.SaveTelegramMessageRef(1, 100, 9); err != nil {
		t.Fatalf("SaveTelegramMessageRef(): %v", err)
	}
	if err := st.SetExpandedTelegramMessage(1, 100, 101); err != nil {
		t.Fatalf("SetExpandedTelegramMessage(): %v", err)
	}
	got, err := st.GetExpandedTelegramMessage(1, 100)
	if err != nil {
		t.Fatalf("GetExpandedTelegramMessage(): %v", err)
	}
	if got != 101 {
		t.Fatalf("GetExpandedTelegramMessage() = %d, want 101", got)
	}
	if err := st.DeleteTelegramMessageRef(1, 101); err != nil {
		t.Fatalf("DeleteTelegramMessageRef(): %v", err)
	}
	if err := st.ClearExpandedTelegramMessage(1, 100); err != nil {
		t.Fatalf("ClearExpandedTelegramMessage(): %v", err)
	}
	got, err = st.GetExpandedTelegramMessage(1, 100)
	if err != nil {
		t.Fatalf("GetExpandedTelegramMessage(): %v", err)
	}
	if got != 0 {
		t.Fatalf("GetExpandedTelegramMessage() = %d, want 0", got)
	}
}
