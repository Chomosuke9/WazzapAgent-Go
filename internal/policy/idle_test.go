package policy_test

import (
	"context"
	"testing"

	"github.com/Chomosuke9/WazzapAgent-Go/internal/agent"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/conversation"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/identity"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/policy"
)

func TestIdleTurnIsAuthorizedWithoutAMessage(t *testing.T) {
	policyID, _ := identity.ParsePolicyID("part3-effects.v1")
	gate, err := policy.NewFixedGate(policyID, 1, &fixedConfigReader{}, fixedChatAccess{}, &fixedAuthority{}, "Vivy", true)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := agent.ConfigSnapshot{Version: 1, Permission: agent.PermissionConfig{PolicyID: policyID, Revision: 1}}
	if err := gate.AuthorizeInvocation(context.Background(), nil, snapshot); err != nil {
		t.Fatalf("idle turn was denied: %v", err)
	}
	gate.SetEnabled(false)
	if err := gate.AuthorizeInvocation(context.Background(), nil, snapshot); err == nil {
		t.Fatal("the kill switch did not deny an idle turn")
	}
}

func TestNeedsDispatchFiresIdleOnlyInGroups(t *testing.T) {
	key := fixedEffectKey(t)
	policyID, _ := identity.ParsePolicyID("part3-effects.v1")
	gate, err := policy.NewFixedGate(policyID, 1, &fixedConfigReader{}, fixedChatAccess{}, &fixedAuthority{}, "Vivy", true)
	if err != nil {
		t.Fatal(err)
	}
	// A roll of 0 never wins a chance, so only the exact counts fire.
	gate.SetIdleRoll(func() float64 { return 0 })
	snapshot := agent.ConfigSnapshot{Version: 1, Permission: agent.PermissionConfig{PolicyID: policyID, Revision: 1},
		Triggers: agent.TriggerConfig{IdleMin: 3, IdleMax: 3}}
	group := fixedInvocationMessage(t, key, conversation.ChatGroup, "chatter")

	for count := 1; count <= 2; count++ {
		if _, wants := gate.NeedsDispatch(group, snapshot, count); wants {
			t.Fatalf("idle fired below min at count %d", count)
		}
	}
	instruction, wants := gate.NeedsDispatch(group, snapshot, 3)
	if !wants || instruction != agent.IdleInstruction {
		t.Fatalf("idle did not fire at min: wants=%v instruction=%q", wants, instruction)
	}
	direct := group
	direct.ChatKind = conversation.ChatDirect
	if _, wants := gate.NeedsDispatch(direct, snapshot, 3); wants {
		t.Fatal("idle fired in a direct chat")
	}
	fromMe := group
	fromMe.FromMe = true
	if _, wants := gate.NeedsDispatch(fromMe, snapshot, 3); wants {
		t.Fatal("idle fired for the bot's own message")
	}
	off := agent.ConfigSnapshot{Version: 1, Permission: snapshot.Permission}
	if _, wants := gate.NeedsDispatch(group, off, 100); wants {
		t.Fatal("idle fired while disabled")
	}
}

func TestNeedsDispatchUsesTheChanceInARange(t *testing.T) {
	key := fixedEffectKey(t)
	policyID, _ := identity.ParsePolicyID("part3-effects.v1")
	gate, err := policy.NewFixedGate(policyID, 1, &fixedConfigReader{}, fixedChatAccess{}, &fixedAuthority{}, "Vivy", true)
	if err != nil {
		t.Fatal(err)
	}
	gate.SetIdleRoll(func() float64 { return 0.3 })
	snapshot := agent.ConfigSnapshot{Version: 1, Permission: agent.PermissionConfig{PolicyID: policyID, Revision: 1},
		Triggers: agent.TriggerConfig{IdleMin: 3, IdleMax: 6}}
	group := fixedInvocationMessage(t, key, conversation.ChatGroup, "chatter")
	if _, wants := gate.NeedsDispatch(group, snapshot, 3); wants {
		t.Fatal("fired at min on a 0.3 roll")
	}
	if _, wants := gate.NeedsDispatch(group, snapshot, 5); !wants {
		t.Fatal("did not fire just below max on a 0.3 roll")
	}
}
