package sqlite

import (
	"context"
	"testing"
)

func TestResetAccountChatSettingsAppliesIdleDefaultsAndClearsCounts(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	key := testKey(t)
	created, err := store.Configs().LoadOrCreate(ctx, key, testDefaults(t))
	if err != nil {
		t.Fatalf("create chat config: %v", err)
	}
	if err := store.Inbound().NoteIdleMessage(ctx, key); err != nil {
		t.Fatalf("count an idle message: %v", err)
	}
	if count, err := store.Inbound().IdleCount(ctx, key); err != nil || count != 1 {
		t.Fatalf("idle count = %d err = %v, want 1", count, err)
	}

	defaults := testDefaults(t)
	defaults.Triggers.IdleMin, defaults.Triggers.IdleMax = 5, 12
	changed, err := store.Configs().ResetAccountChatSettings(ctx, key.TenantID, key.AccountID, defaults, ResetChatIdle)
	if err != nil || changed != 1 {
		t.Fatalf("reset idle changed=%d err=%v, want one chat", changed, err)
	}
	updated, err := store.Configs().Load(ctx, key)
	if err != nil {
		t.Fatalf("load reset config: %v", err)
	}
	if min, max, ok := updated.Triggers.IdleTrigger(); !ok || min != 5 || max != 12 {
		t.Fatalf("idle thresholds = %d-%d ok=%v, want 5-12", min, max, ok)
	}
	if updated.Version != created.Version+1 {
		t.Fatalf("version = %d, want %d", updated.Version, created.Version+1)
	}
	// The chat's count is meaningless against new thresholds, so it starts over.
	if count, err := store.Inbound().IdleCount(ctx, key); err != nil || count != 0 {
		t.Fatalf("idle count after reset = %d err = %v, want 0", count, err)
	}

	// Other categories leave the idle thresholds and count alone.
	if err := store.Inbound().NoteIdleMessage(ctx, key); err != nil {
		t.Fatalf("count an idle message: %v", err)
	}
	other := testDefaults(t)
	other.Triggers.IdleMin, other.Triggers.IdleMax = 1, 1
	if _, err := store.Configs().ResetAccountChatSettings(ctx, key.TenantID, key.AccountID, other, ResetChatModeration); err != nil {
		t.Fatalf("reset moderation: %v", err)
	}
	after, err := store.Configs().Load(ctx, key)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if min, max, _ := after.Triggers.IdleTrigger(); min != 5 || max != 12 {
		t.Fatalf("moderation reset changed idle thresholds: %d-%d", min, max)
	}
	if count, err := store.Inbound().IdleCount(ctx, key); err != nil || count != 1 {
		t.Fatalf("moderation reset changed the idle count: %d err = %v", count, err)
	}
}
