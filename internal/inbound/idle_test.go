package inbound_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Chomosuke9/WazzapAgent-Go/internal/agent"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/conversation"
)

// setIdleTrigger stores the chat's idle trigger range. The first inbound
// message of a chat creates its config, so a message must have been handled.
func setIdleTrigger(t *testing.T, fixture *fixture, key agent.Key, min, max int) {
	t.Helper()
	snapshot, err := fixture.store.Configs().Load(context.Background(), key)
	if err != nil {
		t.Fatalf("load chat config: %v", err)
	}
	values := snapshot.Values()
	values.Triggers.IdleMin, values.Triggers.IdleMax = min, max
	if _, err := fixture.store.Configs().CompareAndSwap(context.Background(), key, snapshot.Version, values); err != nil {
		t.Fatalf("set idle trigger: %v", err)
	}
}

func chatKey(t *testing.T, fixture *fixture, chat string) agent.Key {
	t.Helper()
	claimed, err := fixture.store.Inbound().ClaimAndResolveSender(context.Background(), fixture.candidate("key-"+chat, chat, conversation.ChatGroup, "?"))
	if err != nil {
		t.Fatalf("resolve chat key: %v", err)
	}
	return agent.Key{TenantID: claimed.Message.TenantID, AccountID: claimed.Message.AccountID, ChatID: claimed.Message.ChatID}
}

func TestIdleTriggerNeverFiresByDefault(t *testing.T) {
	fixtureChatKind = "group"
	defer func() { fixtureChatKind = "" }()
	fixture := newFixture(t)
	chat := "120363000000000201@g.us"
	for index := range 4 {
		candidate := fixture.candidate("idle-off-"+string(rune('a'+index)), chat, conversation.ChatGroup, "hello everyone")
		if err := fixture.handler.Handle(context.Background(), candidate); err != nil {
			t.Fatalf("handle message: %v", err)
		}
	}
	if fixture.model.calls.Load() != 0 || fixture.sender.count() != 0 {
		t.Fatalf("untriggered chatter reached the model: calls=%d sends=%d", fixture.model.calls.Load(), fixture.sender.count())
	}
}

func TestIdleTriggerJoinsAfterTheConfiguredMessages(t *testing.T) {
	fixtureChatKind = "group"
	defer func() { fixtureChatKind = "" }()
	fixture := newFixture(t)
	chat := "120363000000000202@g.us"
	first := fixture.candidate("idle-a", chat, conversation.ChatGroup, "hello everyone")
	if err := fixture.handler.Handle(context.Background(), first); err != nil {
		t.Fatalf("handle first message: %v", err)
	}
	key := chatKey(t, fixture, chat)
	setIdleTrigger(t, fixture, key, 3, 3)
	// Handling the first message already counted it; the threshold is reached
	// by the two messages below.
	if count, err := fixture.store.Inbound().IdleCount(context.Background(), key); err != nil || count != 1 {
		t.Fatalf("idle count = %d, err=%v; want 1", count, err)
	}

	// Two more messages bring the count to three with no reply.
	for _, id := range []string{"idle-b", "idle-c"} {
		if err := fixture.handler.Handle(context.Background(), fixture.candidate(id, chat, conversation.ChatGroup, "chatter")); err != nil {
			t.Fatalf("handle message: %v", err)
		}
	}
	if fixture.model.calls.Load() != 1 || fixture.sender.count() != 1 {
		t.Fatalf("idle trigger model/sender calls = %d/%d, want 1/1", fixture.model.calls.Load(), fixture.sender.count())
	}
	// The idle turn's context carries the block, and the transcript keeps
	// the chat's messages but not a fake one of its own.
	request := fixture.model.lastRequest()
	var idleBlock bool
	for _, message := range request.Messages {
		if message.Provenance == agent.ProvenanceIdle {
			idleBlock = strings.Contains(message.Content, agent.IdleInstruction)
		}
	}
	if !idleBlock {
		t.Fatalf("idle turn had no <idle_trigger> block: %#v", request.Messages)
	}
	// A reply starts the count over: one message is below min again.
	if err := fixture.handler.Handle(context.Background(), fixture.candidate("idle-d", chat, conversation.ChatGroup, "chatter")); err != nil {
		t.Fatalf("handle post-reply message: %v", err)
	}
	if fixture.model.calls.Load() != 1 {
		t.Fatalf("idle fired again after a reply: calls=%d", fixture.model.calls.Load())
	}
}

func TestIdleTriggerSkipsMessagesThatWakeIt(t *testing.T) {
	fixtureChatKind = "group"
	defer func() { fixtureChatKind = "" }()
	fixture := newFixture(t)
	chat := "120363000000000203@g.us"
	base := fixture.candidate("idle-awake-a", chat, conversation.ChatGroup, "hello")
	if err := fixture.handler.Handle(context.Background(), base); err != nil {
		t.Fatalf("handle base: %v", err)
	}
	setIdleTrigger(t, fixture, chatKey(t, fixture, chat), 2, 2)
	// A mention wakes the Agent and is not counted; the next message is the
	// first of a fresh count, so with min 2 nothing fires.
	mention := fixture.candidate("idle-awake-b", chat, conversation.ChatGroup, "are you there")
	mention.MentionsBot = true
	if err := fixture.handler.Handle(context.Background(), mention); err != nil {
		t.Fatalf("handle mention: %v", err)
	}
	if fixture.model.calls.Load() != 1 || fixture.sender.count() != 1 {
		t.Fatalf("mention model/sender calls = %d/%d, want 1/1", fixture.model.calls.Load(), fixture.sender.count())
	}
	if err := fixture.handler.Handle(context.Background(), fixture.candidate("idle-awake-c", chat, conversation.ChatGroup, "chatter")); err != nil {
		t.Fatalf("handle chatter: %v", err)
	}
	if fixture.model.calls.Load() != 1 {
		t.Fatalf("idle fired after a reply reset: calls=%d", fixture.model.calls.Load())
	}
}

func TestIdleTriggerResetsAfterTheIdleTurn(t *testing.T) {
	fixtureChatKind = "group"
	defer func() { fixtureChatKind = "" }()
	fixture := newFixture(t)
	chat := "120363000000000204@g.us"
	if err := fixture.handler.Handle(context.Background(), fixture.candidate("idle-restart-a", chat, conversation.ChatGroup, "hello")); err != nil {
		t.Fatalf("handle base: %v", err)
	}
	key := chatKey(t, fixture, chat)
	setIdleTrigger(t, fixture, key, 2, 2)
	// The first message is already counted; one more reaches the threshold.
	if err := fixture.handler.Handle(context.Background(), fixture.candidate("idle-restart-b", chat, conversation.ChatGroup, "chatter")); err != nil {
		t.Fatalf("handle chatter: %v", err)
	}
	if fixture.model.calls.Load() != 1 {
		t.Fatalf("idle trigger calls = %d, want 1", fixture.model.calls.Load())
	}
	// The reply started the count over, and the idle instruction is not
	// itself counted: the stored count is zero until a new message arrives.
	count, err := fixture.store.Inbound().IdleCount(context.Background(), key)
	if err != nil || count != 0 {
		t.Fatalf("idle count after the idle turn = %d, err=%v; want 0", count, err)
	}
}

func TestClaimDispatchIsIdempotent(t *testing.T) {
	fixtureChatKind = "group"
	defer func() { fixtureChatKind = "" }()
	fixture := newFixture(t)
	chat := "120363000000000205@g.us"
	if err := fixture.handler.Handle(context.Background(), fixture.candidate("idle-claim-a", chat, conversation.ChatGroup, "hello")); err != nil {
		t.Fatalf("handle base: %v", err)
	}
	key := chatKey(t, fixture, chat)
	now := time.Now().UTC()
	candidate := conversation.DispatchCandidate{
		TenantID: key.TenantID, AccountID: key.AccountID, ChatID: key.ChatID, Kind: conversation.ChatGroup,
		LoadedAt: now, OccurredAt: now.Add(-time.Second), Text: agent.IdleInstruction,
	}
	first, err := fixture.store.Inbound().ClaimDispatch(context.Background(), candidate)
	if err != nil || !first.Message.ID.IsZero() == false {
		if err != nil {
			t.Fatalf("first claim: %v", err)
		}
	}
	if first.Duplicate || first.Handled {
		t.Fatalf("first claim = %+v", first)
	}
	second, err := fixture.store.Inbound().ClaimDispatch(context.Background(), candidate)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if !second.Duplicate || second.Message.InvocationID != first.Message.InvocationID {
		t.Fatalf("second claim = %+v, want duplicate of first %+v", second, first)
	}
}
