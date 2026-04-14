# MailWire

MailWire is a small Go service that watches one or more IMAP inboxes, forwards new mail to a Telegram bot, and lets you send or reply to mail from Telegram through SMTP.

## Features

- Multiple upstream accounts
- IMAP IDLE-based receive loop with reconnects
- SMTP send and reply commands from Telegram
- SQLite state store for IMAP UID tracking and reply references
- Global or per-account SOCKS5 proxy support
- Pretty terminal logging inspired by your existing zap-based logger style

## Commands

```text
/accounts
/send <account> | <to> | <subject> | <body>
/reply <ref-id> | <body>
```

Incoming mails are forwarded with a short reference id like `[#12]`, which can be used by `/reply`.

## Config

Copy `configs/config.example.yaml` to `configs/config.yaml` and fill in:

- `telegram.bot_token`
- `telegram.allowed_chat_ids`
- `upstreams[*].imap`
- `upstreams[*].smtp`

Use app passwords for Gmail and Zoho when required.

## Run

```bash
go run ./cmd/mailwire -config configs/config.yaml
```

## Notes

- Telegram access is restricted to `allowed_chat_ids`
- The first enabled upstream chat id is also used as the default notification target for that account
- Replies keep `In-Reply-To` and `References` when the original message exposed a `Message-ID`
