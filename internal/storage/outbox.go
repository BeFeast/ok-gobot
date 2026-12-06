package storage

import (
	"encoding/json"
	"fmt"
)

// Durable delivery for completed replies.
//
// Before this existed, a finished background answer lived only in a local
// variable in the goroutine that produced it: if the send failed, or the
// process restarted first, the answer was lost with no trace beyond one log
// line. The live journal shows that happening on 2026-08-13, twice on 08-14
// and again on 08-21 — including a correct, self-verified run the operator
// never saw.
//
// The ordering is the whole design: commit first, send second. Everything else
// here is bookkeeping around that one rule.

// outboxMaxAttempts caps redelivery on failure. After this many attempts a failed row stops
// being retried but stays visible as "failed" — a silent drop is what we are
// fixing, so giving up must never mean disappearing.
const outboxMaxAttempts = 5

// OutboxMessage is one undelivered (or undeliverable) reply.
type OutboxMessage struct {
	ID               int64
	ChatID           int64
	Text             string
	Origin           string
	Attempts         int
	LastError        string
	DeliveryMetadata string
}

// EnqueueOutbox commits a reply before any send is attempted and returns its id.
// The row lands in 'pending': nobody is sending it yet, so the retry loop is
// free to claim it.
func (s *Store) EnqueueOutbox(chatID int64, text, origin string) (int64, error) {
	return enqueueOutbox(s.db, chatID, text, origin, "pending", "")
}

// EnqueueOutboxSending commits a reply that the caller is about to send itself.
// It lands already claimed, so the retry loop cannot race the caller and send
// the same text twice. The caller MUST finish with MarkOutboxDelivered or
// RecordOutboxFailure; if it dies instead, ReclaimStaleOutbox recovers the row.
func (s *Store) EnqueueOutboxSending(chatID int64, text, origin string) (int64, error) {
	return s.EnqueueOutboxSendingWithMetadata(chatID, text, origin, "")
}

// EnqueueOutboxSendingWithMetadata also stores the delivery options for retries.
func (s *Store) EnqueueOutboxSendingWithMetadata(chatID int64, text, origin, metadata string) (int64, error) {
	return enqueueOutbox(s.db, chatID, text, origin, "sending", metadata)
}

// EnqueueSessionReplySending commits an assistant transcript entry and a
// claimed delivery in one transaction. The caller settles it after sending.
func (s *Store) EnqueueSessionReplySending(sessionKey string, chatID int64, text, origin string) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := saveSessionMessageV2(tx, sessionKey, "assistant", text, ""); err != nil {
		return 0, err
	}
	id, err := enqueueOutbox(tx, chatID, text, origin, "sending", "")
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

func enqueueOutbox(db sqlExecutor, chatID int64, text, origin, state, metadata string) (int64, error) {
	res, err := db.Exec(`
		INSERT INTO outbox (chat_id, text, origin, state, attempts, delivery_metadata)
		VALUES (?, ?, ?, ?, CASE WHEN ? = 'sending' THEN 1 ELSE 0 END, ?)
	`, chatID, text, origin, state, state, metadata)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// CheckpointOutboxDelivery records progress within a claimed multipart reply.
func (s *Store) CheckpointOutboxDelivery(id int64, metadata string) error {
	res, err := s.db.Exec(`
		UPDATE outbox SET delivery_metadata = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND state = 'sending'
	`, metadata, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return fmt.Errorf("outbox delivery %d is no longer claimed", id)
	}
	return err
}

// MarkOutboxDelivered records a successful send. Idempotent: re-marking an
// already delivered row changes nothing, so a racing retry cannot double-send.
func (s *Store) MarkOutboxDelivered(id int64, sentMessageID int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Start with a write so concurrent deliveries do not compete to upgrade
	// a read transaction to SQLite's writer lock.
	_, err = tx.Exec(`UPDATE outbox SET state='delivered',sent_message_id=?,last_error='',updated_at=CURRENT_TIMESTAMP WHERE id=? AND state!='delivered'`, sentMessageID, id)
	if err != nil {
		return err
	}
	if sentMessageID <= 0 {
		var bound int
		if err = tx.QueryRow(`SELECT COUNT(*) FROM tessera_deliveries WHERE outbox_id=?`, id).Scan(&bound); err != nil {
			return err
		}
		if bound > 0 {
			return fmt.Errorf("Tessera delivery needs a known Telegram message ID")
		}
	}
	// Read the authoritative first ID; an idempotent second acknowledgement must
	// not retarget a previously delivered reply binding.
	_, err = tx.Exec(`UPDATE tessera_deliveries SET sent_message_id=(SELECT sent_message_id FROM outbox WHERE id=?) WHERE outbox_id=? AND sent_message_id=0`, id, id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ClaimOutbox marks a pending row as being sent, counts the attempt before the
// send, and reports whether this caller won it. The UPDATE is conditional on
// the row still being 'pending', and SQLite serialises the write. Without this
// step the inline send and the retry loop can both pick up the same row and
// deliver it twice — exactly the race an automated review caught.
func (s *Store) ClaimOutbox(id int64) (bool, error) {
	res, err := s.db.Exec(`
		UPDATE outbox SET state = CASE WHEN state='tessera_pending' THEN 'tessera_sending' ELSE 'sending' END,
		    attempts = attempts + 1, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND state IN ('pending','tessera_pending')
	`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ReclaimStaleOutbox returns rows abandoned mid-send (the process died between
// claiming and finishing) to 'pending' so they can be retried, excluding
// attempts owned by live direct senders.
func (s *Store) ReclaimStaleOutbox(olderThanMinutes int, inFlight ...int64) (int64, error) {
	if olderThanMinutes <= 0 {
		olderThanMinutes = 5
	}
	excluded, err := json.Marshal(inFlight)
	if err != nil {
		return 0, err
	}
	res, err := s.db.Exec(`
		UPDATE outbox SET state = CASE WHEN state='tessera_sending' THEN 'tessera_pending' ELSE 'pending' END,
		    attempts = MAX(attempts, 1), updated_at = CURRENT_TIMESTAMP
		WHERE state IN ('sending','tessera_sending')
		  AND updated_at <= datetime('now', ?)
		  AND id NOT IN (SELECT value FROM json_each(?) WHERE value IS NOT NULL)
	`, fmt.Sprintf("-%d minutes", olderThanMinutes), string(excluded))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RecordOutboxFailure releases an already-counted attempt and retires the row
// once it has exhausted its attempts.
func (s *Store) RecordOutboxFailure(id int64, reason string) error {
	_, err := s.db.Exec(`
		UPDATE outbox
		SET last_error = ?,
		    state = (CASE WHEN state = 'tessera_sending' THEN 'tessera_' ELSE '' END) || (CASE WHEN attempts >= ? THEN 'failed' ELSE 'pending' END),
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND state IN ('sending', 'tessera_sending')
	`, reason, outboxMaxAttempts, id)
	return err
}

// PendingOutbox returns replies still owed to someone, oldest first.
func (s *Store) PendingOutbox(limit int) ([]OutboxMessage, error) {
	return s.outboxByState("pending", limit)
}

// FailedOutbox returns replies we gave up on. They are kept so an operator can
// see what never arrived instead of guessing.
func (s *Store) FailedOutbox(limit int) ([]OutboxMessage, error) {
	return s.outboxByState("failed", limit)
}

func (s *Store) outboxByState(state string, limit int) ([]OutboxMessage, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT id, chat_id, text, origin, attempts, last_error, delivery_metadata
		FROM outbox
		WHERE state IN (?, 'tessera_' || ?)
		ORDER BY id
		LIMIT ?
	`, state, state, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	var out []OutboxMessage
	for rows.Next() {
		var m OutboxMessage
		if err := rows.Scan(&m.ID, &m.ChatID, &m.Text, &m.Origin, &m.Attempts, &m.LastError, &m.DeliveryMetadata); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
