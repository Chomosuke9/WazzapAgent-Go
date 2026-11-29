package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Chomosuke9/WazzapAgent-Go/internal/agent"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/command"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/conversation"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/identity"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/inbound"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/mention"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/policy"
)

const ignoredTurnState = -1

func (store *InboundStore) ClaimAndResolveSender(
	ctx context.Context,
	candidate conversation.IncomingCandidate,
) (inbound.ClaimedMessage, error) {
	if err := candidate.Validate(); err != nil {
		return inbound.ClaimedMessage{}, agent.NewError(agent.ErrorInvalidArgument, "claim incoming message", err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return inbound.ClaimedMessage{}, storageError("begin incoming claim", err)
	}
	defer tx.Rollback()
	nowMS := candidate.ReceivedAt.UTC().UnixMilli()
	if err := ensureAccount(ctx, tx, candidate.TenantID, candidate.AccountID, nowMS); err != nil {
		return inbound.ClaimedMessage{}, err
	}
	chatID, err := resolveChat(ctx, tx, candidate, nowMS)
	if err != nil {
		return inbound.ClaimedMessage{}, err
	}
	participantID, err := resolveParticipant(ctx, tx, candidate, nowMS)
	if err != nil {
		return inbound.ClaimedMessage{}, err
	}
	senderRef, err := resolveSenderRef(ctx, tx, candidate.TenantID, candidate.AccountID, chatID, participantID, store.senderRefs, nowMS)
	if err != nil {
		return inbound.ClaimedMessage{}, err
	}
	if err := updateSenderDisplayName(ctx, tx, candidate.TenantID, candidate.AccountID, chatID, senderRef, candidate.SenderName, false); err != nil {
		return inbound.ClaimedMessage{}, err
	}
	message, state, err := loadInboundByProvider(ctx, tx, candidate.TenantID, candidate.AccountID, chatID, candidate.ProviderMessageID)
	if err == nil {
		if message.SenderLID != candidate.SenderLID || message.SenderID != participantID || message.SenderRef != senderRef {
			return inbound.ClaimedMessage{}, agent.NewError(agent.ErrorIntegrityFailure, "verify duplicate sender identity", errors.New("provider message ID was replayed with a different sender identity"))
		}
		message.Owner = candidate.Owner
		message.Allowlisted = candidate.Allowlisted
		if err := tx.Commit(); err != nil {
			return inbound.ClaimedMessage{}, storageError("commit duplicate incoming claim", err)
		}
		return inbound.ClaimedMessage{Message: message, Duplicate: true, Handled: isHandledState(state)}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return inbound.ClaimedMessage{}, storageError("look up incoming dedup key", err)
	}
	resolvedMentions, err := resolveIncomingMentions(ctx, tx, candidate, chatID, store.senderRefs, nowMS)
	if err != nil {
		return inbound.ClaimedMessage{}, err
	}
	quote, err := resolveQuotedMessage(ctx, tx, candidate.TenantID, candidate.AccountID, chatID, candidate.ProviderQuotedMessageID)
	if err != nil {
		return inbound.ClaimedMessage{}, err
	}
	messageID, err := identity.NewMessageID()
	if err != nil {
		return inbound.ClaimedMessage{}, agent.NewError(agent.ErrorInternal, "create incoming message ID", err)
	}
	invocationID, err := identity.NewInvocationID()
	if err != nil {
		return inbound.ClaimedMessage{}, agent.NewError(agent.ErrorInternal, "create incoming invocation ID", err)
	}
	causationID, err := identity.NewCausationID()
	if err != nil {
		return inbound.ClaimedMessage{}, agent.NewError(agent.ErrorInternal, "create incoming causation ID", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO inbound_events(
		tenant_id, account_id, chat_id, invocation_id, message_id, causation_id,
		provider_message_id, participant_id, sender_ref, sender_name,
		sender_is_admin, sender_is_super_admin, input_text,
		quoted_message_id, quoted_sequence, quoted_role, quoted_sender_ref, quoted_text,
		quoted_sender_is_admin, quoted_sender_is_super_admin, replied_to_bot,
		chat_kind, mentions_bot, from_me, owner, allowlisted, occurred_at_ms,
		received_at_ms, turn_state, updated_at_ms
	  ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
		candidate.TenantID.String(), candidate.AccountID.String(), chatID.String(), invocationID.String(), messageID.String(), causationID.String(),
		candidate.ProviderMessageID, participantID.String(), senderRef.String(), candidate.SenderName,
		boolInt(candidate.SenderIsAdmin), boolInt(candidate.SenderIsSuperAdmin), candidate.Text,
		quotedID(quote), quotedSequence(quote), quotedRole(quote), quotedSenderRef(quote), quotedText(quote),
		boolInt(quote != nil && quote.SenderIsAdmin), boolInt(quote != nil && quote.SenderIsSuperAdmin), boolInt(quote != nil && quote.Role == conversation.QuoteAssistant),
		uint8(candidate.ChatKind), boolInt(candidate.MentionsBot), boolInt(candidate.FromMe), boolInt(candidate.Owner), boolInt(candidate.Allowlisted),
		candidate.OccurredAt.UTC().UnixMilli(), nowMS, nowMS,
	)
	if err != nil {
		return inbound.ClaimedMessage{}, storageError("insert incoming event", err)
	}
	if len(candidate.ProviderQuotedMessageJSON) > 0 {
		var fromMe any
		if candidate.ProviderQuotedFromMe != nil {
			fromMe = boolInt(*candidate.ProviderQuotedFromMe)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO catch_raw_quotes(
			tenant_id, account_id, chat_id, invocation_id, provider_message_id, from_me, message_json
		  ) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			candidate.TenantID.String(), candidate.AccountID.String(), chatID.String(), invocationID.String(),
			candidate.ProviderQuotedMessageID, fromMe, candidate.ProviderQuotedMessageJSON,
		)
		if err != nil {
			return inbound.ClaimedMessage{}, storageError("persist /catch quoted message", err)
		}
	}
	if len(candidate.ProviderMediaJSON) > 0 {
		_, err = tx.ExecContext(ctx, `INSERT INTO command_media(tenant_id, account_id, chat_id, invocation_id, message_json)
		  VALUES (?, ?, ?, ?, ?)`,
			candidate.TenantID.String(), candidate.AccountID.String(), chatID.String(), invocationID.String(), candidate.ProviderMediaJSON,
		)
		if err != nil {
			return inbound.ClaimedMessage{}, storageError("persist command media", err)
		}
	}
	if err := persistInboundMentions(ctx, tx, candidate.TenantID, candidate.AccountID, chatID, messageID, resolvedMentions); err != nil {
		return inbound.ClaimedMessage{}, err
	}
	// A managed chat has one canonical transcript. Recording happens before
	// trigger checks: group traffic that does not mention or reply to the bot is
	// still useful context for the next eligible invocation, but never becomes a
	// reason to send a response on its own.
	shouldRecord, err := shouldRecordInboundHistory(ctx, tx, candidate.TenantID, candidate.AccountID, chatID, candidate.ReceivedAt.UTC().UnixMilli())
	if err != nil {
		return inbound.ClaimedMessage{}, err
	}
	if shouldRecord && candidate.Allowlisted && candidate.ChatKind != conversation.ChatStatus && !candidate.FromMe {
		key := agent.Key{TenantID: candidate.TenantID, AccountID: candidate.AccountID, ChatID: chatID}
		if err := store.Store.appendHistoryEntryTx(ctx, tx, key, inboundTranscriptEntry(
			messageID, invocationID, causationID, participantID, senderRef, candidate, resolvedMentions, quote,
		), nowMS); err != nil {
			return inbound.ClaimedMessage{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return inbound.ClaimedMessage{}, storageError("commit incoming claim", err)
	}
	handled := !shouldRecord && candidate.Allowlisted && candidate.ChatKind != conversation.ChatStatus && !candidate.FromMe
	return inbound.ClaimedMessage{Message: conversation.IncomingMessage{
		ID:            messageID,
		InvocationID:  invocationID,
		CausationID:   causationID,
		TenantID:      candidate.TenantID,
		AccountID:     candidate.AccountID,
		ChatID:        chatID,
		SenderID:      participantID,
		SenderLID:     candidate.SenderLID,
		SenderRef:     senderRef,
		SenderName:    candidate.SenderName,
		SenderIsAdmin: candidate.SenderIsAdmin, SenderIsSuperAdmin: candidate.SenderIsSuperAdmin,
		ChatKind:     candidate.ChatKind,
		Text:         candidate.Text,
		Mentions:     resolvedMentions,
		Quote:        quote,
		RepliedToBot: quote != nil && quote.Role == conversation.QuoteAssistant,
		MentionsBot:  candidate.MentionsBot,
		FromMe:       candidate.FromMe,
		Owner:        candidate.Owner,
		Allowlisted:  candidate.Allowlisted,
		OccurredAt:   candidate.OccurredAt.UTC(),
		ReceivedAt:   candidate.ReceivedAt.UTC(),
	}, Handled: handled}, nil
}

// ReadRawQuotedMessage returns the provider snapshot captured with this /catch
// invocation. Sender origin comes from the resolved quote when available, with
// the provider participant identity as a fallback for messages absent from the
// normal text transcript.
func (store *InboundStore) ReadRawQuotedMessage(
	ctx context.Context,
	message conversation.IncomingMessage,
) (command.RawQuotedMessage, error) {
	if message.TenantID.IsZero() || message.AccountID.IsZero() || message.ChatID.IsZero() || message.InvocationID.IsZero() {
		return command.RawQuotedMessage{}, agent.NewError(agent.ErrorInvalidArgument, "read /catch quoted message", errors.New("valid inbound message identity is required"))
	}
	var result command.RawQuotedMessage
	var capturedFromMe, quoteRole sql.NullInt64
	err := store.read.QueryRowContext(ctx, `SELECT
		q.provider_message_id, c.provider_address, q.from_me, e.quoted_role, q.message_json
	  FROM catch_raw_quotes q
	  JOIN inbound_events e ON e.tenant_id = q.tenant_id AND e.account_id = q.account_id
		AND e.chat_id = q.chat_id AND e.invocation_id = q.invocation_id
	  JOIN chats c ON c.tenant_id = q.tenant_id AND c.account_id = q.account_id AND c.id = q.chat_id
	  WHERE q.tenant_id = ? AND q.account_id = ? AND q.chat_id = ? AND q.invocation_id = ?`,
		message.TenantID.String(), message.AccountID.String(), message.ChatID.String(), message.InvocationID.String(),
	).Scan(&result.ProviderMessageID, &result.RemoteJID, &capturedFromMe, &quoteRole, &result.MessageJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return command.RawQuotedMessage{}, agent.NewError(agent.ErrorNotFound, "read /catch quoted message", err)
	}
	if err != nil {
		return command.RawQuotedMessage{}, storageError("read /catch quoted message", err)
	}
	if result.ProviderMessageID == "" || result.RemoteJID == "" || len(result.MessageJSON) == 0 {
		return command.RawQuotedMessage{}, agent.NewError(agent.ErrorIntegrityFailure, "read /catch quoted message", errors.New("captured provider payload is incomplete"))
	}
	switch {
	case quoteRole.Valid && quoteRole.Int64 == int64(conversation.QuoteAssistant):
		result.FromMe = true
	case quoteRole.Valid && quoteRole.Int64 == int64(conversation.QuoteUser):
		result.FromMe = false
	case quoteRole.Valid:
		return command.RawQuotedMessage{}, agent.NewError(agent.ErrorIntegrityFailure, "read /catch quoted message", errors.New("quoted message role is invalid"))
	case capturedFromMe.Valid && (capturedFromMe.Int64 == 0 || capturedFromMe.Int64 == 1):
		result.FromMe = capturedFromMe.Int64 == 1
	default:
		return command.RawQuotedMessage{}, agent.NewError(agent.ErrorNotFound, "read /catch quoted message", errors.New("quoted message sender could not be determined"))
	}
	return result, nil
}

func shouldRecordInboundHistory(
	ctx context.Context,
	tx *sql.Tx,
	tenantID identity.TenantID,
	accountID identity.AccountID,
	chatID identity.ChatID,
	receivedAtMS int64,
) (bool, error) {
	var resetAtMS sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT reset_at_ms FROM history_resets
      WHERE tenant_id = ? AND account_id = ? AND chat_id = ?`,
		tenantID.String(), accountID.String(), chatID.String(),
	).Scan(&resetAtMS)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, storageError("check inbound history reset", err)
	}
	return !resetAtMS.Valid || receivedAtMS > resetAtMS.Int64, nil
}

func inboundTranscriptEntry(
	messageID identity.MessageID,
	invocationID identity.InvocationID,
	causationID identity.CausationID,
	participantID identity.ParticipantID,
	senderRef identity.SenderRef,
	candidate conversation.IncomingCandidate,
	mentions []conversation.MentionBinding,
	quote *conversation.QuotedMessage,
) agent.HistoryEntry {
	var historyQuote *agent.QuoteContext
	if quote != nil {
		role := agent.HistoryUser
		if quote.Role == conversation.QuoteAssistant {
			role = agent.HistoryAssistant
		}
		historyQuote = &agent.QuoteContext{
			Sequence: quote.Sequence, MessageID: quote.ID, Role: role, SenderRef: quote.SenderRef, Text: quote.Text,
			SenderIsAdmin: quote.SenderIsAdmin, SenderIsSuperAdmin: quote.SenderIsSuperAdmin,
			Mentions: agentMentionContexts(quote.Mentions),
		}
	}
	return agent.HistoryEntry{
		MessageID: messageID, InvocationID: invocationID,
		Causation: agent.CausationRef{Kind: agent.CausationMessage, ID: causationID},
		Role:      agent.HistoryUser,
		Sender: &agent.SenderContext{
			ParticipantID: participantID, Ref: senderRef, DisplayName: candidate.SenderName,
			IsAdmin: candidate.SenderIsAdmin, IsSuperAdmin: candidate.SenderIsSuperAdmin,
		},
		Quote:    historyQuote,
		Content:  []agent.ContentPart{agent.TextPart{Text: candidate.Text}},
		Mentions: agentMentionContexts(mentions),
		Delivery: agent.DeliveryNotStarted, CreatedAt: candidate.OccurredAt.UTC(),
	}
}

func agentMentionContexts(bindings []conversation.MentionBinding) []agent.MentionContext {
	mentions := make([]agent.MentionContext, len(bindings))
	for index, binding := range bindings {
		mentions[index] = agent.MentionContext{Token: binding.Token, SenderRef: binding.SenderRef, Bot: binding.Bot}
	}
	return mentions
}

// IdleCount returns the chat's idle count: allowlisted group messages
// recorded since the Agent's last reply that woke none of the chat's
// triggers. A chat without a row has never counted one.
func (store *InboundStore) IdleCount(ctx context.Context, key agent.Key) (int, error) {
	if err := key.Validate(); err != nil {
		return 0, agent.NewError(agent.ErrorInvalidArgument, "read idle count", err)
	}
	var count int
	err := store.read.QueryRowContext(ctx, `SELECT message_count FROM chat_idle_state
      WHERE tenant_id = ? AND account_id = ? AND chat_id = ?`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(),
	).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, storageError("read idle count", err)
	}
	return count, nil
}

// NoteIdleMessage counts one more group message that woke no trigger.
func (store *InboundStore) NoteIdleMessage(ctx context.Context, key agent.Key) error {
	if err := key.Validate(); err != nil {
		return agent.NewError(agent.ErrorInvalidArgument, "count idle message", err)
	}
	_, err := store.db.ExecContext(ctx, `INSERT INTO chat_idle_state(
        tenant_id, account_id, chat_id, message_count, updated_at_ms
      ) VALUES (?, ?, ?, 1, ?)
      ON CONFLICT(tenant_id, account_id, chat_id) DO UPDATE SET
        message_count = message_count + 1, updated_at_ms = excluded.updated_at_ms`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), store.clock.Now().UnixMilli(),
	)
	return storageError("count idle message", err)
}

// ResetIdleCount starts the chat's idle count over.
func (store *InboundStore) ResetIdleCount(ctx context.Context, key agent.Key) error {
	if err := key.Validate(); err != nil {
		return agent.NewError(agent.ErrorInvalidArgument, "reset idle count", err)
	}
	_, err := store.db.ExecContext(ctx, `INSERT INTO chat_idle_state(
        tenant_id, account_id, chat_id, message_count, updated_at_ms
      ) VALUES (?, ?, ?, 0, ?)
      ON CONFLICT(tenant_id, account_id, chat_id) DO UPDATE SET
        message_count = 0, updated_at_ms = excluded.updated_at_ms`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), store.clock.Now().UnixMilli(),
	)
	return storageError("reset idle count", err)
}

// ClaimDispatch records a turn the chat's settings asked for, and reports
// whether another worker recorded it first. Every ClaimDispatch of the same
// candidate returns the first claim's message.
func (store *InboundStore) ClaimDispatch(ctx context.Context, candidate conversation.DispatchCandidate) (inbound.ClaimedMessage, error) {
	if err := candidate.Validate(); err != nil {
		return inbound.ClaimedMessage{}, agent.NewError(agent.ErrorInvalidArgument, "claim dispatch", err)
	}
	providerMessageID := dispatchProviderMessageID(candidate)
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return inbound.ClaimedMessage{}, storageError("begin dispatch claim", err)
	}
	defer tx.Rollback()
	nowMS := candidate.LoadedAt.UTC().UnixMilli()
	if err := ensureAccount(ctx, tx, candidate.TenantID, candidate.AccountID, nowMS); err != nil {
		return inbound.ClaimedMessage{}, err
	}
	var allowlisted int64
	err = tx.QueryRowContext(ctx, `SELECT allowlisted FROM chats
      WHERE tenant_id = ? AND account_id = ? AND id = ?`,
		candidate.TenantID.String(), candidate.AccountID.String(), candidate.ChatID.String(),
	).Scan(&allowlisted)
	if errors.Is(err, sql.ErrNoRows) {
		return inbound.ClaimedMessage{}, agent.NewError(agent.ErrorNotFound, "claim dispatch", errors.New("chat does not exist"))
	}
	if err != nil {
		return inbound.ClaimedMessage{}, storageError("load dispatch chat", err)
	}
	message, state, err := loadDispatch(ctx, tx, candidate, providerMessageID, allowlisted == 1)
	if err == nil {
		if err := tx.Commit(); err != nil {
			return inbound.ClaimedMessage{}, storageError("commit duplicate dispatch claim", err)
		}
		return inbound.ClaimedMessage{Message: message, Duplicate: true, Handled: isHandledState(state)}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return inbound.ClaimedMessage{}, storageError("look up dispatch dedup key", err)
	}
	messageID, err := identity.NewMessageID()
	if err != nil {
		return inbound.ClaimedMessage{}, agent.NewError(agent.ErrorInternal, "create dispatch message ID", err)
	}
	invocationID, err := identity.NewInvocationID()
	if err != nil {
		return inbound.ClaimedMessage{}, agent.NewError(agent.ErrorInternal, "create dispatch invocation ID", err)
	}
	causationID, err := identity.NewCausationID()
	if err != nil {
		return inbound.ClaimedMessage{}, agent.NewError(agent.ErrorInternal, "create dispatch causation ID", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO inbound_events(
		tenant_id, account_id, chat_id, invocation_id, message_id, causation_id,
		invocation_cause, causation_kind, provider_message_id, sender_name, input_text, chat_kind,
		from_me, owner, allowlisted, occurred_at_ms, received_at_ms, turn_state, updated_at_ms
	  ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, 0, 0, ?, ?, ?, 0, ?)`,
		candidate.TenantID.String(), candidate.AccountID.String(), candidate.ChatID.String(),
		invocationID.String(), messageID.String(), causationID.String(),
		uint8(agent.CauseIdleTrigger), uint8(agent.CausationRequest), providerMessageID,
		candidate.Text, uint8(candidate.Kind), boolInt(allowlisted == 1),
		candidate.OccurredAt.UTC().UnixMilli(), nowMS, nowMS,
	)
	if err != nil {
		return inbound.ClaimedMessage{}, storageError("insert dispatch event", err)
	}
	if err := tx.Commit(); err != nil {
		return inbound.ClaimedMessage{}, storageError("commit dispatch claim", err)
	}
	return inbound.ClaimedMessage{Message: conversation.IncomingMessage{
		ID: messageID, InvocationID: invocationID, CausationID: causationID,
		TenantID: candidate.TenantID, AccountID: candidate.AccountID, ChatID: candidate.ChatID,
		ChatKind: candidate.Kind, Text: candidate.Text,
		Allowlisted: allowlisted == 1,
		OccurredAt:  candidate.OccurredAt.UTC(), ReceivedAt: candidate.LoadedAt.UTC(),
	}}, nil
}

// dispatchProviderMessageID is a dispatch candidate's idempotency key: one
// idle turn per chat per batch of counted messages.
func dispatchProviderMessageID(candidate conversation.DispatchCandidate) string {
	return "idle-trigger:" + candidate.ChatID.String() + ":" + strconv.FormatInt(candidate.OccurredAt.UTC().UnixMilli(), 10)
}

// loadDispatch reads a dispatch turn by its dedup key. A dispatch row has no
// sender, so unlike loadInboundByProvider it does not join participants.
func loadDispatch(
	ctx context.Context,
	query actionQuerier,
	candidate conversation.DispatchCandidate,
	providerMessageID string,
	allowlisted bool,
) (conversation.IncomingMessage, int64, error) {
	var (
		messageValue, invocationValue, causationValue, text string
		chatKind, occurredAt, receivedAt, state             int64
	)
	err := query.QueryRowContext(ctx, `SELECT message_id, invocation_id, causation_id, input_text, chat_kind,
        occurred_at_ms, received_at_ms, turn_state
      FROM inbound_events
      WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND provider_message_id = ?`,
		candidate.TenantID.String(), candidate.AccountID.String(), candidate.ChatID.String(), providerMessageID,
	).Scan(&messageValue, &invocationValue, &causationValue, &text, &chatKind, &occurredAt, &receivedAt, &state)
	if err != nil {
		return conversation.IncomingMessage{}, 0, err
	}
	messageID, err := identity.ParseMessageID(messageValue)
	if err != nil {
		return conversation.IncomingMessage{}, 0, agent.NewError(agent.ErrorIntegrityFailure, "decode dispatch message", err)
	}
	invocationID, err := identity.ParseInvocationID(invocationValue)
	if err != nil {
		return conversation.IncomingMessage{}, 0, agent.NewError(agent.ErrorIntegrityFailure, "decode dispatch invocation", err)
	}
	causationID, err := identity.ParseCausationID(causationValue)
	if err != nil {
		return conversation.IncomingMessage{}, 0, agent.NewError(agent.ErrorIntegrityFailure, "decode dispatch causation", err)
	}
	return conversation.IncomingMessage{
		ID: messageID, InvocationID: invocationID, CausationID: causationID,
		TenantID: candidate.TenantID, AccountID: candidate.AccountID, ChatID: candidate.ChatID,
		ChatKind: conversation.ChatKind(chatKind), Text: text, Allowlisted: allowlisted,
		OccurredAt: time.UnixMilli(occurredAt).UTC(), ReceivedAt: time.UnixMilli(receivedAt).UTC(),
	}, state, nil
}

func (store *InboundStore) MarkIgnored(ctx context.Context, message conversation.IncomingMessage, reason inbound.IgnoreReason) error {
	if !reason.Valid() {
		return agent.NewError(agent.ErrorInvalidArgument, "mark incoming message ignored", errors.New("ignore reason is required"))
	}
	result, err := store.db.ExecContext(ctx, `UPDATE inbound_events SET turn_state = ?, ignored_reason = ?, updated_at_ms = ?
      WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND invocation_id = ?
        AND turn_state = 0 AND turn_claimed = 0`,
		ignoredTurnState, string(reason), store.clock.Now().UnixMilli(), message.TenantID.String(), message.AccountID.String(),
		message.ChatID.String(), message.InvocationID.String(),
	)
	if err != nil {
		return storageError("mark incoming message ignored", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return storageError("inspect ignored incoming message", err)
	}
	if changed == 0 {
		// Repeated ignore is idempotent; a planned turn must never be overwritten.
		var state int64
		if err := store.read.QueryRowContext(ctx, `SELECT turn_state FROM inbound_events
          WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND invocation_id = ?`,
			message.TenantID.String(), message.AccountID.String(), message.ChatID.String(), message.InvocationID.String(),
		).Scan(&state); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return agent.NewError(agent.ErrorNotFound, "mark incoming message ignored", errors.New("message does not exist"))
			}
			return storageError("inspect ignored incoming state", err)
		}
		if state != ignoredTurnState {
			return agent.NewError(agent.ErrorConflict, "mark incoming message ignored", errors.New("message already entered processing"))
		}
	}
	return nil
}

func (store *InboundStore) MarkCommandHandled(ctx context.Context, message conversation.IncomingMessage) error {
	result, err := store.db.ExecContext(ctx, `UPDATE inbound_events SET turn_state = ?, updated_at_ms = ?
      WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND invocation_id = ?
        AND turn_state = 0 AND turn_claimed = 0`,
		uint8(agent.TurnSucceeded), store.clock.Now().UnixMilli(), message.TenantID.String(), message.AccountID.String(),
		message.ChatID.String(), message.InvocationID.String(),
	)
	if err != nil {
		return storageError("mark command handled", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return storageError("inspect handled command", err)
	}
	if changed != 0 {
		return nil
	}
	var state int64
	if err := store.read.QueryRowContext(ctx, `SELECT turn_state FROM inbound_events
      WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND invocation_id = ?`,
		message.TenantID.String(), message.AccountID.String(), message.ChatID.String(), message.InvocationID.String(),
	).Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return agent.NewError(agent.ErrorNotFound, "mark command handled", errors.New("message does not exist"))
		}
		return storageError("inspect handled command", err)
	}
	if state != int64(agent.TurnSucceeded) {
		return agent.NewError(agent.ErrorConflict, "mark command handled", errors.New("message is owned by another execution state"))
	}
	return nil
}

func (store *InboundStore) IsChatAllowlisted(ctx context.Context, key agent.Key) (bool, error) {
	if err := key.Validate(); err != nil {
		return false, err
	}
	var allowed int
	err := store.read.QueryRowContext(ctx, `SELECT allowlisted FROM chats
      WHERE tenant_id = ? AND account_id = ? AND id = ?`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(),
	).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, agent.NewError(agent.ErrorNotFound, "read chat policy", errors.New("chat does not exist"))
	}
	if err != nil {
		return false, storageError("read chat policy", err)
	}
	return allowed == 1, nil
}

func (store *InboundStore) ReconcileAccountPolicy(
	ctx context.Context,
	tenantID identity.TenantID,
	accountID identity.AccountID,
	ownerAddress string,
	allowlist []string,
) error {
	if tenantID.IsZero() || accountID.IsZero() || strings.TrimSpace(ownerAddress) == "" || len(ownerAddress) > 512 || len(allowlist) == 0 || len(allowlist) > 1024 {
		return agent.NewError(agent.ErrorInvalidArgument, "reconcile account policy", errors.New("valid identity, owner, and bounded allowlist are required"))
	}
	for _, address := range allowlist {
		if strings.TrimSpace(address) == "" || len(address) > 512 {
			return agent.NewError(agent.ErrorInvalidArgument, "reconcile account policy", errors.New("allowlist address is invalid"))
		}
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return storageError("begin account policy reconciliation", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE chats SET allowlisted = 0
      WHERE tenant_id = ? AND account_id = ?`, tenantID.String(), accountID.String()); err != nil {
		return storageError("clear durable chat allowlist", err)
	}
	for _, address := range allowlist {
		query := `UPDATE chats SET allowlisted = 1
          WHERE tenant_id = ? AND account_id = ? AND provider_address = ?`
		args := []any{tenantID.String(), accountID.String(), address}
		switch address {
		case policy.ChatAllowlistAll:
			query = `UPDATE chats SET allowlisted = 1 WHERE tenant_id = ? AND account_id = ? AND kind IN (?, ?)`
			args = []any{tenantID.String(), accountID.String(), uint8(conversation.ChatDirect), uint8(conversation.ChatGroup)}
		case policy.ChatAllowlistDirect:
			query = `UPDATE chats SET allowlisted = 1 WHERE tenant_id = ? AND account_id = ? AND kind = ?`
			args = []any{tenantID.String(), accountID.String(), uint8(conversation.ChatDirect)}
		case policy.ChatAllowlistGroup:
			query = `UPDATE chats SET allowlisted = 1 WHERE tenant_id = ? AND account_id = ? AND kind = ?`
			args = []any{tenantID.String(), accountID.String(), uint8(conversation.ChatGroup)}
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return storageError("apply durable chat allowlist", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE participants SET owner = CASE WHEN lid = ? OR phone_address = ? THEN 1 ELSE 0 END
	  WHERE tenant_id = ? AND account_id = ?`, ownerAddress, ownerAddress, tenantID.String(), accountID.String()); err != nil {
		return storageError("apply durable owner policy", err)
	}
	if err := tx.Commit(); err != nil {
		return storageError("commit account policy reconciliation", err)
	}
	return nil
}

func (store *InboundStore) ResolveChatAddress(ctx context.Context, key agent.Key) (string, error) {
	if err := key.Validate(); err != nil {
		return "", err
	}
	var address sql.NullString
	err := store.read.QueryRowContext(ctx, `SELECT provider_address FROM chats
      WHERE tenant_id = ? AND account_id = ? AND id = ?`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(),
	).Scan(&address)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !address.Valid) {
		return "", agent.NewError(agent.ErrorNotFound, "resolve chat target", errors.New("provider target does not exist"))
	}
	if err != nil {
		return "", storageError("resolve chat target", err)
	}
	return address.String, nil
}

// ResolveChatByAddress finds the chat of this account whose provider address
// is address. It reports ErrorNotFound for a chat the account has never seen.
func (store *InboundStore) ResolveChatByAddress(ctx context.Context, tenantID identity.TenantID, accountID identity.AccountID, address string) (identity.ChatID, error) {
	if tenantID.IsZero() || accountID.IsZero() || strings.TrimSpace(address) == "" || len(address) > 512 {
		return identity.ChatID{}, agent.NewError(agent.ErrorInvalidArgument, "resolve chat by address", errors.New("identity and a bounded address are required"))
	}
	var id string
	err := store.read.QueryRowContext(ctx, `SELECT id FROM chats
      WHERE tenant_id = ? AND account_id = ? AND provider_address = ?`,
		tenantID.String(), accountID.String(), address,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.ChatID{}, agent.NewError(agent.ErrorNotFound, "resolve chat by address", errors.New("no such chat"))
	}
	if err != nil {
		return identity.ChatID{}, storageError("resolve chat by address", err)
	}
	chatID, err := identity.ParseChatID(id)
	if err != nil {
		return identity.ChatID{}, agent.NewError(agent.ErrorIntegrityFailure, "resolve chat by address", err)
	}
	return chatID, nil
}

// EnsureChat returns the chat of this account at address, creating it when
// no message has ever arrived from it. An existing chat is left untouched:
// only the kind and allowlist flag of a new one are set here.
func (store *InboundStore) EnsureChat(ctx context.Context, tenantID identity.TenantID, accountID identity.AccountID, address string, kind conversation.ChatKind, allowlisted bool, now time.Time) (identity.ChatID, error) {
	if tenantID.IsZero() || accountID.IsZero() || strings.TrimSpace(address) == "" || len(address) > 512 ||
		(kind != conversation.ChatDirect && kind != conversation.ChatGroup) {
		return identity.ChatID{}, agent.NewError(agent.ErrorInvalidArgument, "ensure chat", errors.New("identity, a bounded address, and a chat kind are required"))
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return identity.ChatID{}, storageError("begin ensure chat", err)
	}
	defer tx.Rollback()
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT id FROM chats
      WHERE tenant_id = ? AND account_id = ? AND provider_address = ?`,
		tenantID.String(), accountID.String(), address,
	).Scan(&existing)
	if err == nil {
		chatID, parseErr := identity.ParseChatID(existing)
		if parseErr != nil {
			return identity.ChatID{}, agent.NewError(agent.ErrorIntegrityFailure, "ensure chat", parseErr)
		}
		return chatID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return identity.ChatID{}, storageError("ensure chat", err)
	}
	chatID, err := identity.NewChatID()
	if err != nil {
		return identity.ChatID{}, agent.NewError(agent.ErrorInternal, "create chat ID", err)
	}
	nowMS := now.UnixMilli()
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{"INSERT OR IGNORE INTO tenants(id, created_at_ms) VALUES (?, ?)", []any{tenantID.String(), nowMS}},
		{"INSERT OR IGNORE INTO accounts(tenant_id, id, created_at_ms) VALUES (?, ?, ?)", []any{tenantID.String(), accountID.String(), nowMS}},
		{`INSERT INTO chats(tenant_id, account_id, id, provider_address, kind, allowlisted, created_at_ms)
          VALUES (?, ?, ?, ?, ?, ?, ?)`, []any{tenantID.String(), accountID.String(), chatID.String(), address, uint8(kind), boolInt(allowlisted), nowMS}},
	} {
		if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
			return identity.ChatID{}, storageError("create chat", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return identity.ChatID{}, storageError("commit ensure chat", err)
	}
	return chatID, nil
}

// ResolveMessageTarget is an adapter-edge lookup. Its raw provider values
// never enter the Agent, policy, effect, or model contracts.
func (store *InboundStore) ResolveMessageTarget(
	ctx context.Context,
	key agent.Key,
	targetID identity.MessageID,
) (chatAddress, providerMessageID, senderAddress string, occurredAt time.Time, resultErr error) {
	if err := key.Validate(); err != nil || targetID.IsZero() {
		return "", "", "", time.Time{}, agent.NewError(agent.ErrorInvalidArgument, "resolve message target", errors.New("key and target message are required"))
	}
	var occurredAtMS int64
	err := store.read.QueryRowContext(ctx, `SELECT c.provider_address, e.provider_message_id, p.lid, e.occurred_at_ms
      FROM inbound_events e
      JOIN chats c ON c.tenant_id = e.tenant_id AND c.account_id = e.account_id AND c.id = e.chat_id
      JOIN participants p ON p.tenant_id = e.tenant_id AND p.account_id = e.account_id AND p.id = e.participant_id
      WHERE e.tenant_id = ? AND e.account_id = ? AND e.chat_id = ? AND e.message_id = ?`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), targetID.String(),
	).Scan(&chatAddress, &providerMessageID, &senderAddress, &occurredAtMS)
	if err == nil {
		if chatAddress == "" || providerMessageID == "" || senderAddress == "" || occurredAtMS <= 0 {
			return "", "", "", time.Time{}, agent.NewError(agent.ErrorIntegrityFailure, "resolve message target", errors.New("incoming target mapping is incomplete"))
		}
		return chatAddress, providerMessageID, senderAddress, time.UnixMilli(occurredAtMS).UTC(), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", "", time.Time{}, storageError("resolve incoming message target", err)
	}
	err = store.read.QueryRowContext(ctx, `SELECT c.provider_address, a.provider_receipt, a.completed_at_ms
      FROM outbound_actions a
      JOIN chats c ON c.tenant_id = a.tenant_id AND c.account_id = a.account_id AND c.id = a.chat_id
      WHERE a.tenant_id = ? AND a.account_id = ? AND a.chat_id = ? AND a.response_id = ?
        AND a.provider_receipt IS NOT NULL AND a.completed_at_ms IS NOT NULL`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), targetID.String(),
	).Scan(&chatAddress, &providerMessageID, &occurredAtMS)
	if errors.Is(err, sql.ErrNoRows) {
		err = store.read.QueryRowContext(ctx, `SELECT c.provider_address, m.provider_receipt, m.created_at_ms
          FROM manual_message_targets m
          JOIN chats c ON c.tenant_id = m.tenant_id AND c.account_id = m.account_id AND c.id = m.chat_id
          WHERE m.tenant_id = ? AND m.account_id = ? AND m.chat_id = ? AND m.message_id = ?`,
			key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), targetID.String(),
		).Scan(&chatAddress, &providerMessageID, &occurredAtMS)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", time.Time{}, agent.NewError(agent.ErrorNotFound, "resolve message target", errors.New("target message is not natively addressable"))
		}
	}
	if err != nil {
		return "", "", "", time.Time{}, storageError("resolve assistant message target", err)
	}
	if chatAddress == "" || providerMessageID == "" || occurredAtMS <= 0 {
		return "", "", "", time.Time{}, agent.NewError(agent.ErrorIntegrityFailure, "resolve message target", errors.New("assistant target mapping is incomplete"))
	}
	return chatAddress, providerMessageID, "", time.UnixMilli(occurredAtMS).UTC(), nil
}

// noOutboundAction is true when the inbound row aliased as alias has no reply
// planned for it yet.
func noOutboundAction(alias string) string {
	return `NOT EXISTS (SELECT 1 FROM outbound_actions a WHERE a.tenant_id = ` + alias + `.tenant_id
        AND a.account_id = ` + alias + `.account_id AND a.chat_id = ` + alias + `.chat_id
        AND a.invocation_id = ` + alias + `.invocation_id)`
}

// ReadHumanAccess resolves current command authority with the composite
// participant-ID/LID identity. The LID predicate is deliberately redundant:
// it prevents a stale internal surrogate from becoming sufficient authority.
func (store *InboundStore) ReadHumanAccess(ctx context.Context, principal policy.Principal) (policy.HumanAccess, error) {
	if err := principal.Validate(); err != nil || principal.Kind != policy.PrincipalHuman {
		return policy.HumanAccess{}, agent.NewError(agent.ErrorInvalidArgument, "read human access", errors.New("valid human principal is required"))
	}
	var kind, allowlisted, owner int64
	err := store.read.QueryRowContext(ctx, `SELECT c.kind, c.allowlisted, p.owner
	  FROM chats c
	  JOIN participants p ON p.tenant_id = c.tenant_id AND p.account_id = c.account_id
	  WHERE c.tenant_id = ? AND c.account_id = ? AND c.id = ?
	    AND p.id = ? AND p.lid = ?`,
		principal.TenantID.String(), principal.AccountID.String(), principal.ChatID.String(),
		principal.ParticipantID.String(), principal.LID.String(),
	).Scan(&kind, &allowlisted, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return policy.HumanAccess{}, agent.NewError(agent.ErrorNotFound, "read human access", errors.New("principal is not current"))
	}
	if err != nil {
		return policy.HumanAccess{}, storageError("read human access", err)
	}
	access := policy.HumanAccess{
		ChatKind: conversation.ChatKind(kind), Allowlisted: allowlisted == 1, ConfiguredOwner: owner == 1,
	}
	if err := access.Validate(); err != nil {
		return policy.HumanAccess{}, agent.NewError(agent.ErrorIntegrityFailure, "read human access", err)
	}
	return access, nil
}

// ListUnfinished returns up to limit messages the last run accepted but
// never answered or ignored, oldest first, starting after the message after
// (nil: from the start). A limit of zero or less means all of them.
func (store *InboundStore) ListUnfinished(
	ctx context.Context,
	tenantID identity.TenantID,
	after *conversation.IncomingMessage,
	limit int,
) ([]conversation.IncomingMessage, error) {
	if tenantID.IsZero() {
		return nil, agent.NewError(agent.ErrorInvalidArgument, "list unfinished inbound", errors.New("tenant is required"))
	}
	if limit <= 0 {
		limit = -1
	}
	if after == nil {
		return store.listUnfinished(ctx, tenantID, "", nil, limit)
	}
	return store.listUnfinished(ctx, tenantID, ` AND e.rowid > (SELECT rowid FROM inbound_events
        WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND invocation_id = ?)`,
		[]any{tenantID.String(), after.AccountID.String(), after.ChatID.String(), after.InvocationID.String()}, limit)
}

// ListUnfinishedInChat returns up to limit unfinished messages of one chat,
// oldest first.
func (store *InboundStore) ListUnfinishedInChat(
	ctx context.Context,
	key agent.Key,
	limit int,
) ([]conversation.IncomingMessage, error) {
	if err := key.Validate(); err != nil || limit <= 0 {
		return nil, agent.NewError(agent.ErrorInvalidArgument, "list unfinished inbound", errors.New("chat and a positive limit are required"))
	}
	return store.listUnfinished(ctx, key.TenantID, " AND e.account_id = ? AND e.chat_id = ?",
		[]any{key.AccountID.String(), key.ChatID.String()}, limit)
}

// listUnfinished lists unfinished messages matching where (an extra AND
// clause on e, with its args), oldest first; a negative limit means all.
func (store *InboundStore) listUnfinished(
	ctx context.Context,
	tenantID identity.TenantID,
	where string,
	whereArgs []any,
	limit int,
) ([]conversation.IncomingMessage, error) {
	args := append([]any{tenantID.String()}, whereArgs...)
	args = append(args, uint8(agent.TurnGenerating), uint8(agent.TurnFailedRetryable), limit)
	rows, err := store.read.QueryContext(ctx, `SELECT
        e.message_id, e.invocation_id, e.causation_id, e.account_id, e.chat_id,
		e.participant_id, p.lid, e.sender_ref, e.sender_name, e.sender_is_admin, e.sender_is_super_admin, e.input_text,
		e.quoted_message_id, e.quoted_sequence, e.quoted_role, e.quoted_sender_ref, e.quoted_text,
		e.quoted_sender_is_admin, e.quoted_sender_is_super_admin, e.replied_to_bot, e.chat_kind,
        e.mentions_bot, e.from_me, p.owner, c.allowlisted, e.occurred_at_ms, e.received_at_ms
      FROM inbound_events e
      JOIN chats c ON c.tenant_id = e.tenant_id AND c.account_id = e.account_id AND c.id = e.chat_id
      JOIN participants p ON p.tenant_id = e.tenant_id AND p.account_id = e.account_id AND p.id = e.participant_id
	  WHERE e.tenant_id = ?`+where+` AND p.lid IS NOT NULL AND `+noOutboundAction("e")+`
        AND e.turn_state IN (0, ?, ?)
      ORDER BY e.rowid LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, storageError("list unfinished inbound", err)
	}
	defer rows.Close()
	messages := make([]conversation.IncomingMessage, 0)
	for rows.Next() {
		var (
			messageValue, invocationValue, causationValue, accountValue, chatValue           string
			participantValue, senderLIDValue, senderRefValue, senderName, text               string
			quotedMessage, quotedSender, quotedTextValue                                     sql.NullString
			quotedSequenceValue, quotedRoleValue                                             sql.NullInt64
			senderIsAdmin, senderIsSuperAdmin, quotedSenderIsAdmin, quotedSenderIsSuperAdmin int64
			repliedToBot, chatKind, mentionsBot, fromMe, owner, allowlisted                  int64
			occurredAt, receivedAt                                                           int64
		)
		if err := rows.Scan(&messageValue, &invocationValue, &causationValue, &accountValue, &chatValue,
			&participantValue, &senderLIDValue, &senderRefValue, &senderName,
			&senderIsAdmin, &senderIsSuperAdmin, &text,
			&quotedMessage, &quotedSequenceValue, &quotedRoleValue, &quotedSender, &quotedTextValue,
			&quotedSenderIsAdmin, &quotedSenderIsSuperAdmin, &repliedToBot, &chatKind, &mentionsBot,
			&fromMe, &owner, &allowlisted, &occurredAt, &receivedAt); err != nil {
			return nil, storageError("scan unfinished inbound", err)
		}
		messageID, err := identity.ParseMessageID(messageValue)
		if err != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode unfinished inbound", err)
		}
		invocationID, err := identity.ParseInvocationID(invocationValue)
		if err != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode unfinished inbound", err)
		}
		causationID, err := identity.ParseCausationID(causationValue)
		if err != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode unfinished inbound", err)
		}
		accountID, err := identity.ParseAccountID(accountValue)
		if err != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode unfinished inbound", err)
		}
		chatID, err := identity.ParseChatID(chatValue)
		if err != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode unfinished inbound", err)
		}
		participantID, err := identity.ParseParticipantID(participantValue)
		if err != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode unfinished inbound", err)
		}
		senderLID, err := identity.ParseLID(senderLIDValue)
		if err != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode recoverable sender LID", err)
		}
		senderRef, err := identity.ParseSenderRef(senderRefValue)
		if err != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode unfinished inbound", err)
		}
		quote, err := decodeQuotedMessage(quotedMessage, quotedSequenceValue, quotedRoleValue, quotedSender, quotedTextValue,
			quotedSenderIsAdmin == 1, quotedSenderIsSuperAdmin == 1)
		if err != nil {
			return nil, err
		}
		messages = append(messages, conversation.IncomingMessage{
			ID: messageID, InvocationID: invocationID, CausationID: causationID,
			TenantID: tenantID, AccountID: accountID, ChatID: chatID,
			SenderID: participantID, SenderLID: senderLID, SenderRef: senderRef, SenderName: senderName,
			SenderIsAdmin: senderIsAdmin == 1, SenderIsSuperAdmin: senderIsSuperAdmin == 1,
			ChatKind: conversation.ChatKind(chatKind), Text: text,
			Quote: quote, RepliedToBot: repliedToBot == 1,
			MentionsBot: mentionsBot == 1, FromMe: fromMe == 1, Owner: owner == 1, Allowlisted: allowlisted == 1,
			OccurredAt: time.UnixMilli(occurredAt).UTC(), ReceivedAt: time.UnixMilli(receivedAt).UTC(),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("iterate unfinished inbound", err)
	}
	if err := rows.Close(); err != nil {
		return nil, storageError("close unfinished inbound", err)
	}
	for index := range messages {
		message := &messages[index]
		message.Mentions, err = loadMentionBindings(ctx, store.read, message.TenantID, message.AccountID, message.ChatID, message.ID, message.Text, true)
		if err != nil {
			return nil, err
		}
		if message.Quote != nil && message.Quote.Role == conversation.QuoteUser {
			message.Quote.Mentions, err = loadMentionBindings(ctx, store.read, message.TenantID, message.AccountID, message.ChatID, message.Quote.ID, message.Quote.Text, false)
			if err != nil {
				return nil, err
			}
		}
	}
	return messages, nil
}

func ensureAccount(ctx context.Context, tx *sql.Tx, tenantID identity.TenantID, accountID identity.AccountID, nowMS int64) error {
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO tenants(id, created_at_ms) VALUES (?, ?)", tenantID.String(), nowMS); err != nil {
		return storageError("ensure inbound tenant", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO accounts(tenant_id, id, created_at_ms) VALUES (?, ?, ?)", tenantID.String(), accountID.String(), nowMS); err != nil {
		return storageError("ensure inbound account", err)
	}
	return nil
}

func resolveChat(ctx context.Context, tx *sql.Tx, candidate conversation.IncomingCandidate, nowMS int64) (identity.ChatID, error) {
	var value string
	err := tx.QueryRowContext(ctx, `SELECT id FROM chats
      WHERE tenant_id = ? AND account_id = ? AND provider_address = ?`,
		candidate.TenantID.String(), candidate.AccountID.String(), candidate.ProviderChatAddress,
	).Scan(&value)
	if err == nil {
		chatID, parseErr := identity.ParseChatID(value)
		if parseErr != nil {
			return identity.ChatID{}, agent.NewError(agent.ErrorIntegrityFailure, "decode chat mapping", parseErr)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE chats SET kind = ?, allowlisted = ?
          WHERE tenant_id = ? AND account_id = ? AND id = ?`,
			uint8(candidate.ChatKind), boolInt(candidate.Allowlisted), candidate.TenantID.String(), candidate.AccountID.String(), chatID.String(),
		); err != nil {
			return identity.ChatID{}, storageError("refresh chat mapping", err)
		}
		return chatID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return identity.ChatID{}, storageError("resolve chat mapping", err)
	}
	chatID, err := identity.NewChatID()
	if err != nil {
		return identity.ChatID{}, agent.NewError(agent.ErrorInternal, "create chat ID", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chats(
        tenant_id, account_id, id, provider_address, kind, allowlisted, created_at_ms
      ) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		candidate.TenantID.String(), candidate.AccountID.String(), chatID.String(), candidate.ProviderChatAddress,
		uint8(candidate.ChatKind), boolInt(candidate.Allowlisted), nowMS,
	); err != nil {
		return identity.ChatID{}, storageError("create chat mapping", err)
	}
	return chatID, nil
}

func resolveParticipant(ctx context.Context, tx *sql.Tx, candidate conversation.IncomingCandidate, nowMS int64) (identity.ParticipantID, error) {
	var value string
	err := tx.QueryRowContext(ctx, `SELECT id FROM participants
      WHERE tenant_id = ? AND account_id = ? AND lid = ?`,
		candidate.TenantID.String(), candidate.AccountID.String(), candidate.SenderLID.String(),
	).Scan(&value)
	if err == nil {
		participantID, parseErr := identity.ParseParticipantID(value)
		if parseErr != nil {
			return identity.ParticipantID{}, agent.NewError(agent.ErrorIntegrityFailure, "decode participant mapping", parseErr)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE participants SET owner = ?, phone_address = COALESCE(NULLIF(?, ''), phone_address)
          WHERE tenant_id = ? AND account_id = ? AND id = ?`,
			boolInt(candidate.Owner), candidate.ProviderSenderPhone, candidate.TenantID.String(), candidate.AccountID.String(), participantID.String(),
		); err != nil {
			return identity.ParticipantID{}, storageError("refresh participant mapping", err)
		}
		return participantID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return identity.ParticipantID{}, storageError("resolve participant mapping", err)
	}
	participantID, err := identity.NewParticipantID()
	if err != nil {
		return identity.ParticipantID{}, agent.NewError(agent.ErrorInternal, "create participant ID", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO participants(
        tenant_id, account_id, id, lid, phone_address, owner, created_at_ms
      ) VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, ?)`,
		candidate.TenantID.String(), candidate.AccountID.String(), participantID.String(), candidate.SenderLID.String(),
		candidate.ProviderSenderPhone, boolInt(candidate.Owner), nowMS,
	); err != nil {
		if candidate.ProviderSenderPhone != "" && isUniqueConstraint(err) {
			return identity.ParticipantID{}, agent.NewError(agent.ErrorIntegrityFailure, "create participant mapping", errors.New("phone alias is already bound to another LID"))
		}
		return identity.ParticipantID{}, storageError("create participant mapping", err)
	}
	return participantID, nil
}

func resolveMentionParticipant(
	ctx context.Context,
	tx *sql.Tx,
	tenantID identity.TenantID,
	accountID identity.AccountID,
	lid identity.LID,
	nowMS int64,
) (identity.ParticipantID, error) {
	var value string
	err := tx.QueryRowContext(ctx, `SELECT id FROM participants
      WHERE tenant_id = ? AND account_id = ? AND lid = ?`,
		tenantID.String(), accountID.String(), lid.String(),
	).Scan(&value)
	if err == nil {
		participantID, parseErr := identity.ParseParticipantID(value)
		if parseErr != nil {
			return identity.ParticipantID{}, agent.NewError(agent.ErrorIntegrityFailure, "decode mentioned participant", parseErr)
		}
		return participantID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return identity.ParticipantID{}, storageError("resolve mentioned participant", err)
	}
	participantID, err := identity.NewParticipantID()
	if err != nil {
		return identity.ParticipantID{}, agent.NewError(agent.ErrorInternal, "create mentioned participant", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO participants(
        tenant_id, account_id, id, lid, owner, created_at_ms
      ) VALUES (?, ?, ?, ?, 0, ?)`,
		tenantID.String(), accountID.String(), participantID.String(), lid.String(), nowMS,
	); err != nil {
		return identity.ParticipantID{}, storageError("create mentioned participant", err)
	}
	return participantID, nil
}

func resolveIncomingMentions(
	ctx context.Context,
	tx *sql.Tx,
	candidate conversation.IncomingCandidate,
	chatID identity.ChatID,
	factory func() (identity.SenderRef, error),
	nowMS int64,
) ([]conversation.MentionBinding, error) {
	bindings := make([]conversation.MentionBinding, 0, len(candidate.Mentions))
	for _, incoming := range candidate.Mentions {
		if incoming.Bot {
			bindings = append(bindings, conversation.MentionBinding{Token: incoming.Token, Bot: true})
			continue
		}
		participantID, err := resolveMentionParticipant(ctx, tx, candidate.TenantID, candidate.AccountID, incoming.TargetLID, nowMS)
		if err != nil {
			return nil, err
		}
		ref, err := resolveSenderRef(ctx, tx, candidate.TenantID, candidate.AccountID, chatID, participantID, factory, nowMS)
		if err != nil {
			return nil, err
		}
		if err := updateSenderDisplayName(ctx, tx, candidate.TenantID, candidate.AccountID, chatID, ref, incoming.DisplayName, true); err != nil {
			return nil, err
		}
		bindings = append(bindings, conversation.MentionBinding{Token: incoming.Token, SenderRef: ref})
	}
	return bindings, nil
}

func updateSenderDisplayName(
	ctx context.Context,
	tx *sql.Tx,
	tenantID identity.TenantID,
	accountID identity.AccountID,
	chatID identity.ChatID,
	ref identity.SenderRef,
	name string,
	onlyIfEmpty bool,
) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	predicate := ""
	if onlyIfEmpty {
		predicate = " AND trim(display_name) = ''"
	}
	result, err := tx.ExecContext(ctx, `UPDATE sender_refs SET display_name = ?
      WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND sender_ref = ?`+predicate,
		name, tenantID.String(), accountID.String(), chatID.String(), ref.String(),
	)
	if err != nil {
		return storageError("update sender display name", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return storageError("inspect sender display name update", err)
	}
	if !onlyIfEmpty && changed != 1 {
		return agent.NewError(agent.ErrorIntegrityFailure, "update sender display name", errors.New("sender reference does not exist"))
	}
	return nil
}

func persistInboundMentions(
	ctx context.Context,
	tx *sql.Tx,
	tenantID identity.TenantID,
	accountID identity.AccountID,
	chatID identity.ChatID,
	messageID identity.MessageID,
	bindings []conversation.MentionBinding,
) error {
	for ordinal, binding := range bindings {
		var senderRef any
		if !binding.SenderRef.IsZero() {
			senderRef = binding.SenderRef.String()
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO message_mentions(
          tenant_id, account_id, chat_id, message_id, ordinal, token, sender_ref, is_bot
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			tenantID.String(), accountID.String(), chatID.String(), messageID.String(), ordinal,
			binding.Token, senderRef, boolInt(binding.Bot),
		); err != nil {
			return storageError("persist inbound mention", err)
		}
	}
	return nil
}

// resolveSenderRef returns the chat-scoped handle the model sees for a
// participant, creating a random one on first sight.
func resolveSenderRef(
	ctx context.Context,
	tx *sql.Tx,
	tenantID identity.TenantID,
	accountID identity.AccountID,
	chatID identity.ChatID,
	participantID identity.ParticipantID,
	factory func() (identity.SenderRef, error),
	nowMS int64,
) (identity.SenderRef, error) {
	var value string
	err := tx.QueryRowContext(ctx, `SELECT sender_ref FROM sender_refs
      WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND participant_id = ?`,
		tenantID.String(), accountID.String(), chatID.String(), participantID.String(),
	).Scan(&value)
	if err == nil {
		parsed, parseErr := identity.ParseSenderRef(value)
		if parseErr != nil {
			return identity.SenderRef{}, agent.NewError(agent.ErrorIntegrityFailure, "decode sender ref", parseErr)
		}
		return parsed, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return identity.SenderRef{}, storageError("resolve sender ref", err)
	}
	// Refs are six random base36 characters, unique per chat; a collision is
	// rare enough that a few retries always settle it.
	for attempt := 0; attempt < 8; attempt++ {
		ref, err := factory()
		if err != nil {
			return identity.SenderRef{}, agent.NewError(agent.ErrorInternal, "create sender ref", err)
		}
		if ref.IsZero() {
			return identity.SenderRef{}, agent.NewError(agent.ErrorIntegrityFailure, "create sender ref", errors.New("factory returned an empty reference"))
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO sender_refs(
          tenant_id, account_id, chat_id, participant_id, sender_ref, created_at_ms
        ) VALUES (?, ?, ?, ?, ?, ?)`,
			tenantID.String(), accountID.String(), chatID.String(), participantID.String(), ref.String(), nowMS,
		)
		if err == nil {
			return ref, nil
		}
		if !isUniqueConstraint(err) {
			return identity.SenderRef{}, storageError("persist sender ref", err)
		}
	}
	return identity.SenderRef{}, agent.NewError(agent.ErrorResourceExhausted, "create sender ref", errors.New("collision retry limit reached"))
}

func loadInboundByProvider(
	ctx context.Context,
	query actionQuerier,
	tenantID identity.TenantID,
	accountID identity.AccountID,
	chatID identity.ChatID,
	providerMessageID string,
) (conversation.IncomingMessage, int64, error) {
	var (
		messageValue, invocationValue, causationValue, participantValue, senderLIDValue, senderRefValue string
		senderName, text                                                                                string
		quotedMessage, quotedSender, quotedTextValue                                                    sql.NullString
		quotedSequenceValue, quotedRoleValue                                                            sql.NullInt64
		senderIsAdmin, senderIsSuperAdmin, quotedSenderIsAdmin, quotedSenderIsSuperAdmin                int64
		chatKind, mentionsBot, fromMe, owner, allowlisted, occurredAt, receivedAt                       int64
		repliedToBot                                                                                    int64
		state                                                                                           int64
	)
	err := query.QueryRowContext(ctx, `SELECT e.message_id, e.invocation_id, e.causation_id,
		e.participant_id, p.lid, e.sender_ref, e.sender_name, e.sender_is_admin, e.sender_is_super_admin, e.input_text,
        e.quoted_message_id, e.quoted_sequence, e.quoted_role, e.quoted_sender_ref, e.quoted_text,
        e.quoted_sender_is_admin, e.quoted_sender_is_super_admin, e.replied_to_bot,
        e.chat_kind, e.mentions_bot,
        e.from_me, e.owner, e.allowlisted, e.occurred_at_ms, e.received_at_ms, e.turn_state
      FROM inbound_events e
      JOIN participants p ON p.tenant_id = e.tenant_id AND p.account_id = e.account_id AND p.id = e.participant_id
      WHERE e.tenant_id = ? AND e.account_id = ? AND e.chat_id = ? AND e.provider_message_id = ?`,
		tenantID.String(), accountID.String(), chatID.String(), providerMessageID,
	).Scan(&messageValue, &invocationValue, &causationValue, &participantValue, &senderLIDValue, &senderRefValue,
		&senderName, &senderIsAdmin, &senderIsSuperAdmin, &text,
		&quotedMessage, &quotedSequenceValue, &quotedRoleValue, &quotedSender, &quotedTextValue,
		&quotedSenderIsAdmin, &quotedSenderIsSuperAdmin, &repliedToBot,
		&chatKind, &mentionsBot, &fromMe, &owner, &allowlisted, &occurredAt, &receivedAt, &state)
	if err != nil {
		return conversation.IncomingMessage{}, 0, err
	}
	messageID, err := identity.ParseMessageID(messageValue)
	if err != nil {
		return conversation.IncomingMessage{}, 0, agent.NewError(agent.ErrorIntegrityFailure, "decode inbound message", err)
	}
	invocationID, err := identity.ParseInvocationID(invocationValue)
	if err != nil {
		return conversation.IncomingMessage{}, 0, agent.NewError(agent.ErrorIntegrityFailure, "decode inbound invocation", err)
	}
	causationID, err := identity.ParseCausationID(causationValue)
	if err != nil {
		return conversation.IncomingMessage{}, 0, agent.NewError(agent.ErrorIntegrityFailure, "decode inbound causation", err)
	}
	participantID, err := identity.ParseParticipantID(participantValue)
	if err != nil {
		return conversation.IncomingMessage{}, 0, agent.NewError(agent.ErrorIntegrityFailure, "decode inbound participant", err)
	}
	senderLID, err := identity.ParseLID(senderLIDValue)
	if err != nil {
		return conversation.IncomingMessage{}, 0, agent.NewError(agent.ErrorIntegrityFailure, "decode inbound sender LID", err)
	}
	senderRef, err := identity.ParseSenderRef(senderRefValue)
	if err != nil {
		return conversation.IncomingMessage{}, 0, agent.NewError(agent.ErrorIntegrityFailure, "decode inbound sender ref", err)
	}
	quote, err := decodeQuotedMessage(quotedMessage, quotedSequenceValue, quotedRoleValue, quotedSender, quotedTextValue,
		quotedSenderIsAdmin == 1, quotedSenderIsSuperAdmin == 1)
	if err != nil {
		return conversation.IncomingMessage{}, 0, err
	}
	bindings, err := loadMentionBindings(ctx, query, tenantID, accountID, chatID, messageID, text, true)
	if err != nil {
		return conversation.IncomingMessage{}, 0, err
	}
	if quote != nil && quote.Role == conversation.QuoteUser {
		quote.Mentions, err = loadMentionBindings(ctx, query, tenantID, accountID, chatID, quote.ID, quote.Text, false)
		if err != nil {
			return conversation.IncomingMessage{}, 0, err
		}
	}
	return conversation.IncomingMessage{
		ID:            messageID,
		InvocationID:  invocationID,
		CausationID:   causationID,
		TenantID:      tenantID,
		AccountID:     accountID,
		ChatID:        chatID,
		SenderID:      participantID,
		SenderLID:     senderLID,
		SenderRef:     senderRef,
		SenderName:    senderName,
		SenderIsAdmin: senderIsAdmin == 1, SenderIsSuperAdmin: senderIsSuperAdmin == 1,
		ChatKind:     conversation.ChatKind(chatKind),
		Text:         text,
		Mentions:     bindings,
		Quote:        quote,
		RepliedToBot: repliedToBot == 1,
		MentionsBot:  mentionsBot == 1,
		FromMe:       fromMe == 1,
		Owner:        owner == 1,
		Allowlisted:  allowlisted == 1,
		OccurredAt:   time.UnixMilli(occurredAt).UTC(),
		ReceivedAt:   time.UnixMilli(receivedAt).UTC(),
	}, state, nil
}

// ResolveLID performs the public senderRef -> LID half of the identity contract.
func (store *InboundStore) ResolveLID(ctx context.Context, key agent.Key, ref identity.SenderRef) (identity.LID, error) {
	if err := key.Validate(); err != nil || ref.IsZero() {
		return identity.LID{}, agent.NewError(agent.ErrorInvalidArgument, "resolve senderRef to LID", errors.New("valid key and senderRef are required"))
	}
	var value string
	if err := store.read.QueryRowContext(ctx, `SELECT p.lid FROM sender_refs r
	  JOIN participants p ON p.tenant_id = r.tenant_id AND p.account_id = r.account_id AND p.id = r.participant_id
	  WHERE r.tenant_id = ? AND r.account_id = ? AND r.chat_id = ? AND r.sender_ref = ? AND p.lid IS NOT NULL`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), ref.String()).Scan(&value); errors.Is(err, sql.ErrNoRows) {
		return identity.LID{}, agent.NewError(agent.ErrorNotFound, "resolve senderRef to LID", err)
	} else if err != nil {
		return identity.LID{}, storageError("resolve senderRef to LID", err)
	}
	lid, err := identity.ParseLID(value)
	if err != nil {
		return identity.LID{}, agent.NewError(agent.ErrorIntegrityFailure, "resolve senderRef to LID", err)
	}
	return lid, nil
}

func (store *InboundStore) SetChatMute(ctx context.Context, key agent.Key, ref identity.SenderRef, durationMinutes uint32, now time.Time) error {
	if err := key.Validate(); err != nil || ref.IsZero() || now.IsZero() || durationMinutes > 43200 {
		return agent.NewError(agent.ErrorInvalidArgument, "set chat mute", errors.New("valid scope, senderRef, time, and bounded duration are required"))
	}
	if durationMinutes == 0 {
		_, err := store.db.ExecContext(ctx, `DELETE FROM chat_mutes WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND sender_ref = ?`,
			key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), ref.String())
		return storageError("remove chat mute", err)
	}
	until := now.Add(time.Duration(durationMinutes) * time.Minute).UnixMilli()
	result, err := store.db.ExecContext(ctx, `INSERT INTO chat_mutes(tenant_id, account_id, chat_id, sender_ref, muted_until_ms, updated_at_ms)
		SELECT ?, ?, ?, ?, ?, ? WHERE EXISTS (
			SELECT 1 FROM sender_refs WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND sender_ref = ?
		) ON CONFLICT(tenant_id, account_id, chat_id, sender_ref) DO UPDATE SET muted_until_ms = excluded.muted_until_ms, updated_at_ms = excluded.updated_at_ms`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), ref.String(), until, now.UnixMilli(),
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), ref.String())
	if err := requireOne(result, err, "persist chat mute"); err != nil {
		return err
	}
	return nil
}

func (store *InboundStore) IsChatMuted(ctx context.Context, key agent.Key, ref identity.SenderRef, now time.Time) (bool, error) {
	if err := key.Validate(); err != nil || ref.IsZero() || now.IsZero() {
		return false, agent.NewError(agent.ErrorInvalidArgument, "read chat mute", errors.New("valid scope, senderRef, and time are required"))
	}
	var until int64
	err := store.read.QueryRowContext(ctx, `SELECT muted_until_ms FROM chat_mutes WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND sender_ref = ?`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), ref.String()).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, storageError("read chat mute", err)
	}
	if until <= now.UnixMilli() {
		_, _ = store.db.ExecContext(ctx, `DELETE FROM chat_mutes WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND sender_ref = ?`,
			key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), ref.String())
		return false, nil
	}
	return true, nil
}

// ResolveSenderRef performs the public LID -> senderRef half of the identity contract.
func (store *InboundStore) ResolveSenderRef(ctx context.Context, key agent.Key, lid identity.LID) (identity.SenderRef, error) {
	if err := key.Validate(); err != nil || lid.IsZero() {
		return identity.SenderRef{}, agent.NewError(agent.ErrorInvalidArgument, "resolve LID to senderRef", errors.New("valid key and LID are required"))
	}
	var value string
	if err := store.read.QueryRowContext(ctx, `SELECT r.sender_ref FROM sender_refs r
	  JOIN participants p ON p.tenant_id = r.tenant_id AND p.account_id = r.account_id AND p.id = r.participant_id
	  WHERE r.tenant_id = ? AND r.account_id = ? AND r.chat_id = ? AND p.lid = ?`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), lid.String()).Scan(&value); errors.Is(err, sql.ErrNoRows) {
		return identity.SenderRef{}, agent.NewError(agent.ErrorNotFound, "resolve LID to senderRef", err)
	} else if err != nil {
		return identity.SenderRef{}, storageError("resolve LID to senderRef", err)
	}
	ref, err := identity.ParseSenderRef(value)
	if err != nil {
		return identity.SenderRef{}, agent.NewError(agent.ErrorIntegrityFailure, "resolve LID to senderRef", err)
	}
	return ref, nil
}

func resolveQuotedMessage(
	ctx context.Context,
	query actionQuerier,
	tenantID identity.TenantID,
	accountID identity.AccountID,
	chatID identity.ChatID,
	providerMessageID string,
) (*conversation.QuotedMessage, error) {
	if providerMessageID == "" {
		return nil, nil
	}
	var responseValue, text string
	var responseSequence sql.NullInt64
	err := query.QueryRowContext(ctx, `SELECT a.response_id, h.sequence,
        CASE
          WHEN r.reset_at_ms IS NOT NULL AND e.received_at_ms <= r.reset_at_ms
            THEN '[konten balasan sebelum reset tidak disertakan]'
          ELSE COALESCE(NULLIF(h.content_text, ''), NULLIF(a.text, ''), '[konten balasan lama tidak lagi disimpan]')
        END
      FROM outbound_actions a
      JOIN inbound_events e ON e.tenant_id = a.tenant_id AND e.account_id = a.account_id
        AND e.chat_id = a.chat_id AND e.invocation_id = a.invocation_id
      LEFT JOIN history_resets r ON r.tenant_id = a.tenant_id AND r.account_id = a.account_id AND r.chat_id = a.chat_id
      LEFT JOIN history_entries h ON h.tenant_id = a.tenant_id AND h.account_id = a.account_id
        AND h.chat_id = a.chat_id AND h.message_id = a.response_id
      WHERE a.tenant_id = ? AND a.account_id = ? AND a.chat_id = ? AND a.provider_receipt = ?
      ORDER BY a.created_at_ms DESC LIMIT 1`,
		tenantID.String(), accountID.String(), chatID.String(), providerMessageID,
	).Scan(&responseValue, &responseSequence, &text)
	if err == nil {
		messageID, parseErr := identity.ParseMessageID(responseValue)
		if parseErr != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "resolve quoted assistant", parseErr)
		}
		if text == "" {
			return nil, nil
		}
		quote := &conversation.QuotedMessage{ID: messageID, Role: conversation.QuoteAssistant, Text: text}
		if responseSequence.Valid && responseSequence.Int64 > 0 {
			quote.Sequence = uint64(responseSequence.Int64)
		}
		return quote, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, storageError("resolve quoted assistant", err)
	}
	var stickerName string
	var beforeReset bool
	err = query.QueryRowContext(ctx, `SELECT s.message_id, s.name,
        r.reset_at_ms IS NOT NULL AND s.sent_at_ms <= r.reset_at_ms
      FROM sent_stickers s
      LEFT JOIN history_resets r ON r.tenant_id = s.tenant_id AND r.account_id = s.account_id AND r.chat_id = s.chat_id
      WHERE s.tenant_id = ? AND s.account_id = ? AND s.chat_id = ? AND s.provider_receipt = ?`,
		tenantID.String(), accountID.String(), chatID.String(), providerMessageID,
	).Scan(&responseValue, &stickerName, &beforeReset)
	if err == nil {
		messageID, parseErr := identity.ParseMessageID(responseValue)
		if parseErr != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "resolve quoted sticker", parseErr)
		}
		switch {
		case beforeReset:
			text = "[konten balasan sebelum reset tidak disertakan]"
		case stickerName != "":
			text = "[sticker: " + stickerName + "]"
		default:
			text = "[sticker]"
		}
		return &conversation.QuotedMessage{ID: messageID, Role: conversation.QuoteAssistant, Text: text}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, storageError("resolve quoted sticker", err)
	}
	// A file the bot sent for a sub-agent task.
	var fileSequence sql.NullInt64
	err = query.QueryRowContext(ctx, `SELECT f.message_id, h.sequence, h.content_text
      FROM subagent_files f
      JOIN history_entries h ON h.tenant_id = f.tenant_id AND h.account_id = f.account_id
        AND h.chat_id = f.chat_id AND h.message_id = f.message_id
      WHERE f.tenant_id = ? AND f.account_id = ? AND f.chat_id = ? AND f.provider_receipt = ?
      ORDER BY f.created_at_ms DESC LIMIT 1`,
		tenantID.String(), accountID.String(), chatID.String(), providerMessageID,
	).Scan(&responseValue, &fileSequence, &text)
	if err == nil {
		messageID, parseErr := identity.ParseMessageID(responseValue)
		if parseErr != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "resolve quoted file", parseErr)
		}
		quote := &conversation.QuotedMessage{ID: messageID, Role: conversation.QuoteAssistant, Text: text}
		if fileSequence.Valid && fileSequence.Int64 > 0 {
			quote.Sequence = uint64(fileSequence.Int64)
		}
		return quote, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, storageError("resolve quoted file", err)
	}
	var messageValue, senderRefValue string
	var messageSequence sql.NullInt64
	var senderIsAdmin, senderIsSuperAdmin int64
	err = query.QueryRowContext(ctx, `SELECT e.message_id, h.sequence, e.sender_ref,
        COALESCE(h.sender_is_admin, e.sender_is_admin, 0),
        COALESCE(h.sender_is_super_admin, e.sender_is_super_admin, 0),
        CASE
          WHEN r.reset_at_ms IS NOT NULL AND e.received_at_ms <= r.reset_at_ms
            THEN '[konten pesan sebelum reset tidak disertakan]'
          ELSE COALESCE(NULLIF(h.content_text, ''), NULLIF(e.input_text, ''), '[konten pesan lama tidak lagi disimpan]')
        END
      FROM inbound_events e
      LEFT JOIN history_resets r ON r.tenant_id = e.tenant_id AND r.account_id = e.account_id AND r.chat_id = e.chat_id
      LEFT JOIN history_entries h ON h.tenant_id = e.tenant_id AND h.account_id = e.account_id
        AND h.chat_id = e.chat_id AND h.message_id = e.message_id
      WHERE e.tenant_id = ? AND e.account_id = ? AND e.chat_id = ? AND e.provider_message_id = ?
        AND e.sender_ref IS NOT NULL
      ORDER BY e.received_at_ms DESC LIMIT 1`,
		tenantID.String(), accountID.String(), chatID.String(), providerMessageID,
	).Scan(&messageValue, &messageSequence, &senderRefValue, &senderIsAdmin, &senderIsSuperAdmin, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, storageError("resolve quoted user", err)
	}
	messageID, err := identity.ParseMessageID(messageValue)
	if err != nil {
		return nil, agent.NewError(agent.ErrorIntegrityFailure, "resolve quoted user", err)
	}
	senderRef, err := identity.ParseSenderRef(senderRefValue)
	if err != nil {
		return nil, agent.NewError(agent.ErrorIntegrityFailure, "resolve quoted user", err)
	}
	if text == "" {
		return nil, nil
	}
	quote := &conversation.QuotedMessage{
		ID: messageID, Role: conversation.QuoteUser, SenderRef: senderRef, Text: text,
		SenderIsAdmin: senderIsAdmin == 1, SenderIsSuperAdmin: senderIsSuperAdmin == 1,
	}
	if messageSequence.Valid && messageSequence.Int64 > 0 {
		quote.Sequence = uint64(messageSequence.Int64)
	}
	quote.Mentions, err = loadMentionBindings(ctx, query, tenantID, accountID, chatID, messageID, text, false)
	if err != nil {
		return nil, err
	}
	return quote, nil
}

func loadMentionBindings(
	ctx context.Context,
	query actionQuerier,
	tenantID identity.TenantID,
	accountID identity.AccountID,
	chatID identity.ChatID,
	messageID identity.MessageID,
	text string,
	requireAll bool,
) ([]conversation.MentionBinding, error) {
	rows, err := query.QueryContext(ctx, `SELECT token, sender_ref, is_bot
      FROM message_mentions
      WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND message_id = ?
      ORDER BY ordinal`,
		tenantID.String(), accountID.String(), chatID.String(), messageID.String(),
	)
	if err != nil {
		return nil, storageError("load inbound mentions", err)
	}
	defer rows.Close()
	bindings := make([]conversation.MentionBinding, 0)
	for rows.Next() {
		var token string
		var senderRefValue sql.NullString
		var isBot int64
		if err := rows.Scan(&token, &senderRefValue, &isBot); err != nil {
			return nil, storageError("decode inbound mention", err)
		}
		if !mention.ValidToken(token) || (isBot != 0 && isBot != 1) || (isBot == 1) != !senderRefValue.Valid {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode inbound mention", errors.New("mention metadata is invalid"))
		}
		if !mention.Contains(text, token) {
			if requireAll {
				return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode inbound mention", errors.New("mention token is absent from raw text"))
			}
			continue
		}
		binding := conversation.MentionBinding{Token: token, Bot: isBot == 1}
		if senderRefValue.Valid {
			ref, parseErr := identity.ParseSenderRef(senderRefValue.String)
			if parseErr != nil {
				return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode inbound mention", parseErr)
			}
			binding.SenderRef = ref
		}
		bindings = append(bindings, binding)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("iterate inbound mentions", err)
	}
	return bindings, nil
}

func decodeQuotedMessage(
	message sql.NullString,
	sequence sql.NullInt64,
	role sql.NullInt64,
	sender sql.NullString,
	text sql.NullString,
	senderIsAdmin bool,
	senderIsSuperAdmin bool,
) (*conversation.QuotedMessage, error) {
	if !message.Valid && !role.Valid && !sender.Valid && !text.Valid && !senderIsAdmin && !senderIsSuperAdmin {
		return nil, nil
	}
	if !message.Valid || !role.Valid || !text.Valid {
		return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode quoted message", errors.New("partial quote metadata"))
	}
	messageID, err := identity.ParseMessageID(message.String)
	if err != nil {
		return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode quoted message", err)
	}
	quote := &conversation.QuotedMessage{
		ID: messageID, Role: conversation.QuoteRole(role.Int64), Text: text.String,
		SenderIsAdmin: senderIsAdmin, SenderIsSuperAdmin: senderIsSuperAdmin,
	}
	if sequence.Valid && sequence.Int64 > 0 {
		quote.Sequence = uint64(sequence.Int64)
	}
	if sender.Valid {
		ref, err := identity.ParseSenderRef(sender.String)
		if err != nil {
			return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode quoted message", err)
		}
		quote.SenderRef = ref
	}
	if (quote.Role == conversation.QuoteUser) != sender.Valid ||
		(quote.Role != conversation.QuoteUser && quote.Role != conversation.QuoteAssistant) {
		return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode quoted message", errors.New("quote role and sender do not match"))
	}
	if quote.SenderIsSuperAdmin && !quote.SenderIsAdmin ||
		(quote.Role == conversation.QuoteAssistant && (quote.SenderIsAdmin || quote.SenderIsSuperAdmin)) {
		return nil, agent.NewError(agent.ErrorIntegrityFailure, "decode quoted message", errors.New("quote role and group admin flags do not match"))
	}
	return quote, nil
}

func quotedID(quote *conversation.QuotedMessage) any {
	if quote == nil {
		return nil
	}
	return quote.ID.String()
}

func quotedSequence(quote *conversation.QuotedMessage) any {
	if quote == nil || quote.Sequence == 0 {
		return nil
	}
	return quote.Sequence
}

func quotedRole(quote *conversation.QuotedMessage) any {
	if quote == nil {
		return nil
	}
	return uint8(quote.Role)
}

func quotedSenderRef(quote *conversation.QuotedMessage) any {
	if quote == nil || quote.SenderRef.IsZero() {
		return nil
	}
	return quote.SenderRef.String()
}

func quotedText(quote *conversation.QuotedMessage) any {
	if quote == nil {
		return nil
	}
	return quote.Text
}

func isHandledState(state int64) bool {
	return state == ignoredTurnState || state == batchedTurnState || state == int64(agent.TurnSucceeded) ||
		state == int64(agent.TurnFailedTerminal) || state == int64(agent.TurnUnknownOutcome)
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func isUniqueConstraint(err error) bool {
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "unique constraint") || strings.Contains(text, "constraint failed")
}
