package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"

	"github.com/Chomosuke9/WazzapAgent-Go/internal/agent"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/identity"
)

func (store *ConfigStore) LoadOrCreate(ctx context.Context, key agent.Key, defaults agent.ConfigValues) (agent.ConfigSnapshot, error) {
	if err := key.Validate(); err != nil {
		return agent.ConfigSnapshot{}, err
	}
	if err := agent.ValidateConfigValues(defaults); err != nil {
		return agent.ConfigSnapshot{}, err
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return agent.ConfigSnapshot{}, storageError("begin config load", err)
	}
	defer tx.Rollback()
	if err := ensureScope(ctx, tx, key, store.clock.Now().UnixMilli()); err != nil {
		return agent.ConfigSnapshot{}, err
	}
	snapshot, err := loadConfig(ctx, tx, key)
	if err == nil {
		if err := tx.Commit(); err != nil {
			return agent.ConfigSnapshot{}, storageError("commit config load", err)
		}
		return snapshot, nil
	}
	if !agent.IsCode(err, agent.ErrorNotFound) {
		return agent.ConfigSnapshot{}, err
	}
	mode, text := nullableOverride(defaults.PromptOverride)
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_configs(
        tenant_id, account_id, chat_id, version, provider_id, model,
        max_output_tokens, prompt, prompt_override_mode, prompt_override_text,
		policy_id, policy_revision, model_capabilities, moderation_level,
		trigger_mention, trigger_name, trigger_reply, trigger_name_regex, trigger_name_pattern, trigger_smart, trigger_smart_rules,
		trigger_idle_min, trigger_idle_max, updated_at_ms
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), uint64(agent.InitialConfigVersion),
		defaults.Model.ProviderID.String(), defaults.Model.Model, defaults.Model.MaxOutputTokens, defaults.Prompt,
		mode, text, defaults.Permission.PolicyID.String(), defaults.Permission.Revision, "[]", uint8(defaults.Permission.ModerationLevel),
		boolInt(defaults.Triggers.Mention), boolInt(defaults.Triggers.Name), boolInt(defaults.Triggers.Reply), boolInt(defaults.Triggers.NameRegex), defaults.Triggers.NamePattern, boolInt(defaults.Triggers.Smart), defaults.Triggers.SmartRules,
		defaults.Triggers.IdleMin, defaults.Triggers.IdleMax,
		store.clock.Now().UnixMilli(),
	)
	if err != nil {
		return agent.ConfigSnapshot{}, storageError("create agent config", err)
	}
	snapshot, err = loadConfig(ctx, tx, key)
	if err != nil {
		return agent.ConfigSnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return agent.ConfigSnapshot{}, storageError("commit config create", err)
	}
	return snapshot, nil
}

func (store *ConfigStore) Load(ctx context.Context, key agent.Key) (agent.ConfigSnapshot, error) {
	if err := key.Validate(); err != nil {
		return agent.ConfigSnapshot{}, err
	}
	return loadConfig(ctx, store.read, key)
}

func (store *ConfigStore) CompareAndSwap(
	ctx context.Context,
	key agent.Key,
	expected agent.ConfigVersion,
	values agent.ConfigValues,
) (agent.ConfigSnapshot, error) {
	if err := key.Validate(); err != nil {
		return agent.ConfigSnapshot{}, err
	}
	if err := agent.ValidateConfigValues(values); err != nil {
		return agent.ConfigSnapshot{}, err
	}
	if expected == 0 {
		return agent.ConfigSnapshot{}, agent.NewError(agent.ErrorInvalidArgument, "compare and swap config", errors.New("expected version is required"))
	}
	if uint64(expected) >= math.MaxInt64 {
		return agent.ConfigSnapshot{}, agent.NewError(agent.ErrorIntegrityFailure, "compare and swap config", errors.New("config version exhausted"))
	}
	mode, text := nullableOverride(values.PromptOverride)
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return agent.ConfigSnapshot{}, storageError("begin config update", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE agent_configs SET
        version = version + 1,
        provider_id = ?, model = ?, max_output_tokens = ?, prompt = ?,
        prompt_override_mode = ?, prompt_override_text = ?,
		policy_id = ?, policy_revision = ?, model_capabilities = '[]', moderation_level = ?,
		trigger_mention = ?, trigger_name = ?, trigger_reply = ?, trigger_name_regex = ?, trigger_name_pattern = ?, trigger_smart = ?, trigger_smart_rules = ?,
		trigger_idle_min = ?, trigger_idle_max = ?, updated_at_ms = ?
      WHERE tenant_id = ? AND account_id = ? AND chat_id = ? AND version = ?`,
		values.Model.ProviderID.String(), values.Model.Model, values.Model.MaxOutputTokens, values.Prompt,
		mode, text, values.Permission.PolicyID.String(), values.Permission.Revision, uint8(values.Permission.ModerationLevel),
		boolInt(values.Triggers.Mention), boolInt(values.Triggers.Name), boolInt(values.Triggers.Reply), boolInt(values.Triggers.NameRegex), values.Triggers.NamePattern, boolInt(values.Triggers.Smart), values.Triggers.SmartRules,
		values.Triggers.IdleMin, values.Triggers.IdleMax, store.clock.Now().UnixMilli(),
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), uint64(expected),
	)
	if err != nil {
		return agent.ConfigSnapshot{}, storageError("update agent config", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return agent.ConfigSnapshot{}, storageError("inspect config update", err)
	}
	if rows != 1 {
		var count int
		if queryErr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_configs
            WHERE tenant_id = ? AND account_id = ? AND chat_id = ?`,
			key.TenantID.String(), key.AccountID.String(), key.ChatID.String()).Scan(&count); queryErr != nil {
			return agent.ConfigSnapshot{}, storageError("inspect config conflict", queryErr)
		}
		if count == 0 {
			return agent.ConfigSnapshot{}, agent.NewError(agent.ErrorNotFound, "compare and swap config", errors.New("config does not exist"))
		}
		return agent.ConfigSnapshot{}, agent.NewError(agent.ErrorConflict, "compare and swap config", errors.New("stale config version"))
	}
	snapshot, err := loadConfig(ctx, tx, key)
	if err != nil {
		return agent.ConfigSnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return agent.ConfigSnapshot{}, storageError("commit config update", err)
	}
	return snapshot, nil
}

// ReconcileAccountDefaults updates the global model, token limit, prompt, and
// policy projection for existing chats in one transaction. Per-chat prompt
// overrides, moderation levels, and invocation triggers remain untouched. Rows
// are versioned only when a projected value actually changes, so a repeated
// Apply is idempotent.
func (store *ConfigStore) ReconcileAccountDefaults(
	ctx context.Context,
	tenantID identity.TenantID,
	accountID identity.AccountID,
	defaults agent.ConfigValues,
) (int64, error) {
	if tenantID.IsZero() || accountID.IsZero() {
		return 0, agent.NewError(agent.ErrorInvalidArgument, "reconcile account defaults", errors.New("tenant and account identity are required"))
	}
	if defaults.PromptOverride != nil || defaults.Permission.ModerationLevel != agent.ModerationNone {
		return 0, agent.NewError(agent.ErrorInvalidArgument, "reconcile account defaults", errors.New("global defaults cannot include per-chat overrides or moderation"))
	}
	if err := agent.ValidateConfigValues(defaults); err != nil {
		return 0, err
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, storageError("begin account defaults reconciliation", err)
	}
	defer tx.Rollback()

	providerID := defaults.Model.ProviderID.String()
	policyID := defaults.Permission.PolicyID.String()
	var exhausted int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_configs
	  WHERE tenant_id = ? AND account_id = ? AND version >= ? AND (
	    provider_id <> ? OR model <> ? OR max_output_tokens <> ? OR prompt <> ? OR policy_id <> ? OR policy_revision <> ?
	  )`, tenantID.String(), accountID.String(), int64(math.MaxInt64),
		providerID, defaults.Model.Model, defaults.Model.MaxOutputTokens, defaults.Prompt,
		policyID, defaults.Permission.Revision,
	).Scan(&exhausted); err != nil {
		return 0, storageError("check account config versions", err)
	}
	if exhausted != 0 {
		return 0, agent.NewError(agent.ErrorIntegrityFailure, "reconcile account defaults", errors.New("a chat config version is exhausted"))
	}
	result, err := tx.ExecContext(ctx, `UPDATE agent_configs SET
	    version = version + 1, provider_id = ?, model = ?, max_output_tokens = ?, prompt = ?,
	    policy_id = ?, policy_revision = ?, updated_at_ms = ?
	  WHERE tenant_id = ? AND account_id = ? AND (
	    provider_id <> ? OR model <> ? OR max_output_tokens <> ? OR prompt <> ? OR policy_id <> ? OR policy_revision <> ?
	  )`,
		providerID, defaults.Model.Model, defaults.Model.MaxOutputTokens, defaults.Prompt,
		policyID, defaults.Permission.Revision, store.clock.Now().UnixMilli(),
		tenantID.String(), accountID.String(),
		providerID, defaults.Model.Model, defaults.Model.MaxOutputTokens, defaults.Prompt,
		policyID, defaults.Permission.Revision,
	)
	if err != nil {
		return 0, storageError("apply account defaults", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return 0, storageError("inspect account defaults reconciliation", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, storageError("commit account defaults reconciliation", err)
	}
	return changed, nil
}

// ChatSettingsResetMask selects the per-chat override categories to reset.
type ChatSettingsResetMask uint8

const (
	ResetChatModeration ChatSettingsResetMask = 1 << iota
	ResetChatTriggers
	ResetChatPromptOverride
	ResetChatIdle
)

const resetAllChatSettings = ResetChatModeration | ResetChatTriggers | ResetChatPromptOverride | ResetChatIdle

// ResetAccountChatSettings applies the selected chat defaults to every saved
// chat configuration for an account in one transaction. Only selected
// per-chat fields change; global model, prompt, and policy values are preserved.
func (store *ConfigStore) ResetAccountChatSettings(
	ctx context.Context,
	tenantID identity.TenantID,
	accountID identity.AccountID,
	defaults agent.ConfigValues,
	categories ChatSettingsResetMask,
) (int64, error) {
	if tenantID.IsZero() || accountID.IsZero() {
		return 0, agent.NewError(agent.ErrorInvalidArgument, "reset account chat settings", errors.New("tenant and account identity are required"))
	}
	if categories == 0 || categories&^resetAllChatSettings != 0 {
		return 0, agent.NewError(agent.ErrorInvalidArgument, "reset account chat settings", errors.New("one or more valid chat setting categories are required"))
	}
	if err := agent.ValidateConfigValues(defaults); err != nil {
		return 0, err
	}

	sets := []string{}
	setArgs := []any{}
	conditions := []string{}
	conditionArgs := []any{}
	if categories&ResetChatModeration != 0 {
		value := uint8(defaults.Permission.ModerationLevel)
		sets = append(sets, "moderation_level = ?")
		setArgs = append(setArgs, value)
		conditions = append(conditions, "moderation_level <> ?")
		conditionArgs = append(conditionArgs, value)
	}
	if categories&ResetChatTriggers != 0 {
		triggerValues := []struct {
			column string
			value  any
		}{
			{"trigger_mention", boolInt(defaults.Triggers.Mention)},
			{"trigger_name", boolInt(defaults.Triggers.Name)},
			{"trigger_reply", boolInt(defaults.Triggers.Reply)},
			{"trigger_name_regex", boolInt(defaults.Triggers.NameRegex)},
			{"trigger_name_pattern", defaults.Triggers.NamePattern},
			{"trigger_smart", boolInt(defaults.Triggers.Smart)},
			{"trigger_smart_rules", defaults.Triggers.SmartRules},
		}
		changed := make([]string, 0, len(triggerValues))
		for _, item := range triggerValues {
			sets = append(sets, item.column+" = ?")
			setArgs = append(setArgs, item.value)
			changed = append(changed, item.column+" <> ?")
			conditionArgs = append(conditionArgs, item.value)
		}
		conditions = append(conditions, "("+strings.Join(changed, " OR ")+")")
	}
	if categories&ResetChatIdle != 0 {
		// The idle count only means something against a chat's own thresholds;
		// a chat that takes the defaults starts counting fresh.
		sets = append(sets, "trigger_idle_min = ?", "trigger_idle_max = ?")
		setArgs = append(setArgs, defaults.Triggers.IdleMin, defaults.Triggers.IdleMax)
		conditions = append(conditions, "(trigger_idle_min <> ? OR trigger_idle_max <> ?)")
		conditionArgs = append(conditionArgs, defaults.Triggers.IdleMin, defaults.Triggers.IdleMax)
	}
	if categories&ResetChatPromptOverride != 0 {
		mode, text := nullableOverride(defaults.PromptOverride)
		sets = append(sets, "prompt_override_mode = ?", "prompt_override_text = ?")
		setArgs = append(setArgs, mode, text)
		conditions = append(conditions, "(prompt_override_mode IS NOT ? OR prompt_override_text IS NOT ?)")
		conditionArgs = append(conditionArgs, mode, text)
	}
	where := strings.Join(conditions, " OR ")

	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, storageError("begin account chat settings reset", err)
	}
	defer tx.Rollback()
	var exhausted int
	countQuery := "SELECT COUNT(*) FROM agent_configs WHERE tenant_id = ? AND account_id = ? AND version >= ? AND (" + where + ")"
	if err := tx.QueryRowContext(ctx, countQuery,
		append([]any{tenantID.String(), accountID.String(), int64(math.MaxInt64)}, conditionArgs...)...,
	).Scan(&exhausted); err != nil {
		return 0, storageError("check account chat config versions", err)
	}
	if exhausted != 0 {
		return 0, agent.NewError(agent.ErrorIntegrityFailure, "reset account chat settings", errors.New("a chat config version is exhausted"))
	}
	args := append(setArgs, store.clock.Now().UnixMilli(), tenantID.String(), accountID.String(), int64(math.MaxInt64))
	args = append(args, conditionArgs...)
	updateQuery := "UPDATE agent_configs SET version = version + 1, " + strings.Join(sets, ", ") +
		", updated_at_ms = ? WHERE tenant_id = ? AND account_id = ? AND version < ? AND (" + where + ")"
	result, err := tx.ExecContext(ctx, updateQuery, args...)
	if err != nil {
		return 0, storageError("reset account chat settings", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return 0, storageError("inspect account chat settings reset", err)
	}
	if categories&ResetChatIdle != 0 {
		// The idle count only means something against a chat's own thresholds,
		// so every chat that now takes the default starts counting fresh. This
		// runs in the same transaction as the thresholds.
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM chat_idle_state WHERE tenant_id = ? AND account_id = ?",
			tenantID.String(), accountID.String()); err != nil {
			return 0, storageError("reset account idle counts", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, storageError("commit account chat settings reset", err)
	}
	return changed, nil
}

type configQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func loadConfig(ctx context.Context, query configQuerier, key agent.Key) (agent.ConfigSnapshot, error) {
	var (
		version         uint64
		providerValue   string
		model           string
		maxOutputTokens uint32
		prompt          string
		overrideMode    sql.NullInt64
		overrideText    sql.NullString
		policyValue     string
		policyRevision  uint64
		moderationLevel uint8
		triggerMention  int
		triggerName     int
		triggerReply    int
		triggerRegex    int
		triggerPattern  string
		triggerSmart    int
		smartRules      string
		idleMin         int
		idleMax         int
	)
	err := query.QueryRowContext(ctx, `SELECT version, provider_id, model, max_output_tokens,
        prompt, prompt_override_mode, prompt_override_text, policy_id, policy_revision, moderation_level,
		trigger_mention, trigger_name, trigger_reply, trigger_name_regex, trigger_name_pattern, trigger_smart, trigger_smart_rules,
		trigger_idle_min, trigger_idle_max
      FROM agent_configs WHERE tenant_id = ? AND account_id = ? AND chat_id = ?`,
		key.TenantID.String(), key.AccountID.String(), key.ChatID.String(),
	).Scan(&version, &providerValue, &model, &maxOutputTokens, &prompt, &overrideMode, &overrideText, &policyValue, &policyRevision, &moderationLevel,
		&triggerMention, &triggerName, &triggerReply, &triggerRegex, &triggerPattern, &triggerSmart, &smartRules,
		&idleMin, &idleMax)
	if errors.Is(err, sql.ErrNoRows) {
		return agent.ConfigSnapshot{}, agent.NewError(agent.ErrorNotFound, "load agent config", errors.New("config does not exist"))
	}
	if err != nil {
		return agent.ConfigSnapshot{}, storageError("load agent config", err)
	}
	providerID, err := identity.ParseProviderID(providerValue)
	if err != nil {
		return agent.ConfigSnapshot{}, agent.NewError(agent.ErrorIntegrityFailure, "decode agent config", err)
	}
	policyID, err := identity.ParsePolicyID(policyValue)
	if err != nil {
		return agent.ConfigSnapshot{}, agent.NewError(agent.ErrorIntegrityFailure, "decode agent config", err)
	}
	var override *agent.PromptOverride
	if overrideMode.Valid != overrideText.Valid {
		return agent.ConfigSnapshot{}, agent.NewError(agent.ErrorIntegrityFailure, "decode agent config", errors.New("partial prompt override"))
	}
	if overrideMode.Valid {
		override = &agent.PromptOverride{Mode: agent.PromptOverrideMode(overrideMode.Int64), Text: overrideText.String}
	}
	return agent.ConfigSnapshot{
		Version: agent.ConfigVersion(version),
		Model: agent.ModelConfig{
			ProviderID:      providerID,
			Model:           model,
			MaxOutputTokens: maxOutputTokens,
		},
		Prompt:         prompt,
		PromptOverride: override,
		Permission: agent.PermissionConfig{
			PolicyID:        policyID,
			Revision:        policyRevision,
			ModerationLevel: agent.ModerationLevel(moderationLevel),
		},
		Triggers: agent.TriggerConfig{
			Mention: triggerMention != 0, Name: triggerName != 0, Reply: triggerReply != 0,
			NameRegex: triggerRegex != 0, NamePattern: triggerPattern, Smart: triggerSmart != 0, SmartRules: smartRules,
			IdleMin: idleMin, IdleMax: idleMax,
		},
	}, nil
}

func nullableOverride(value *agent.PromptOverride) (any, any) {
	if value == nil {
		return nil, nil
	}
	return uint8(value.Mode), value.Text
}

func ensureScope(ctx context.Context, tx *sql.Tx, key agent.Key, nowMS int64) error {
	statements := []struct {
		query string
		args  []any
	}{
		{"INSERT OR IGNORE INTO tenants(id, created_at_ms) VALUES (?, ?)", []any{key.TenantID.String(), nowMS}},
		{"INSERT OR IGNORE INTO accounts(tenant_id, id, created_at_ms) VALUES (?, ?, ?)", []any{key.TenantID.String(), key.AccountID.String(), nowMS}},
		{"INSERT OR IGNORE INTO chats(tenant_id, account_id, id, created_at_ms) VALUES (?, ?, ?, ?)", []any{key.TenantID.String(), key.AccountID.String(), key.ChatID.String(), nowMS}},
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
			return storageError("ensure tenant scope", err)
		}
	}
	return nil
}

func storageError(operation string, err error) error {
	if agent.CodeOf(err) != agent.ErrorInternal {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return agent.NewError(agent.ErrorTimeout, operation, err)
	}
	if errors.Is(err, context.Canceled) {
		return agent.NewError(agent.ErrorCancelled, operation, err)
	}
	return agent.NewError(agent.ErrorStorageFailure, operation, err)
}
