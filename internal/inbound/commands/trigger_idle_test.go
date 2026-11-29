package commands

import (
	"strings"
	"testing"

	"github.com/Chomosuke9/WazzapAgent-Go/internal/agent"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/command"
)

func TestTriggerIdleShowsRangeInTheView(t *testing.T) {
	registry := builtinRegistry(t)
	text := &recordingText{}
	request, _, _ := registry.Parse("/trigger")
	err := registry.Dispatch(t.Context(), request, command.Invocation{
		Facts: command.PermissionFacts{IsGroup: true, IsAdmin: true}, Platform: command.Platform{Text: text},
		Config: agent.ConfigSnapshot{Triggers: agent.TriggerConfig{Mention: true, IdleMin: 6, IdleMax: 10}},
	})
	if err != nil || len(text.sent) != 1 {
		t.Fatalf("/trigger = %v, texts %q", err, text.sent)
	}
	if view := text.sent[0]; !strings.Contains(view, "✅ Idle: I join on my own after 6-10 messages without a reply") {
		t.Fatalf("view = %q", view)
	}
}

func TestTriggerIdleParsesExactCountRangeAndOff(t *testing.T) {
	for _, test := range []struct {
		args string
		min  int
		max  int
		done string
	}{
		{"idle 5", 5, 5, "exactly 5 messages"},
		{"idle 6-10", 6, 10, "6-10 messages"},
		{"idle off", 0, 0, "Idle trigger is off."},
	} {
		change, done, ok := parseTriggerArgs(test.args)
		if !ok || !strings.Contains(done, test.done) {
			t.Fatalf("%q = %q, ok=%v", test.args, done, ok)
		}
		triggers := agent.TriggerConfig{IdleMin: 1, IdleMax: 2}
		change(&triggers)
		if triggers.IdleMin != test.min || triggers.IdleMax != test.max {
			t.Fatalf("%q set %d-%d, want %d-%d", test.args, triggers.IdleMin, triggers.IdleMax, test.min, test.max)
		}
		if err := triggers.Validate(); err != nil {
			t.Fatalf("%q produced an invalid config: %v", test.args, err)
		}
	}
}

func TestTriggerIdleRejectsImpossibleRanges(t *testing.T) {
	for _, args := range []string{"idle", "idle 0", "idle -3", "idle 10-5", "idle 5-0", "idle 1-1001"} {
		if _, _, ok := parseTriggerArgs(args); ok {
			t.Fatalf("accepted %q", args)
		}
	}
	if help := triggerHelp("idle"); !strings.Contains(help, "/trigger idle <n>") {
		t.Fatalf("idle help = %q", help)
	}
}
