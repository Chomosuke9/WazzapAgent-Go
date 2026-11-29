package agent

import (
	"strings"
	"testing"
)

func TestIdleTriggerOffByDefault(t *testing.T) {
	triggers := DefaultTriggerConfig()
	if _, _, on := triggers.IdleTrigger(); on {
		t.Fatal("the idle trigger must be off by default")
	}
	if due, _ := triggers.IdleDue(100, 0.99); due {
		t.Fatal("a disabled idle trigger fired")
	}
}

func TestIdleTriggerValidation(t *testing.T) {
	valid := []TriggerConfig{
		{},
		{IdleMin: 5, IdleMax: 5},
		{IdleMin: 3, IdleMax: 10},
		{IdleMin: MaxIdleTriggerMessages, IdleMax: MaxIdleTriggerMessages},
	}
	for _, triggers := range valid {
		if err := triggers.Validate(); err != nil {
			t.Fatalf("rejected %+v: %v", triggers, err)
		}
	}
	invalid := []TriggerConfig{
		{IdleMin: 5, IdleMax: 0},
		{IdleMin: 0, IdleMax: 5},
		{IdleMin: 10, IdleMax: 5},
		{IdleMin: -1, IdleMax: 5},
		{IdleMin: 1, IdleMax: MaxIdleTriggerMessages + 1},
	}
	for _, triggers := range invalid {
		if err := triggers.Validate(); err == nil {
			t.Fatalf("accepted %+v", triggers)
		}
	}
}

func TestIdleDueFiresAtMaxAndUsesARisingChance(t *testing.T) {
	// An exact count always fires, and only at that count.
	exact := TriggerConfig{IdleMin: 5, IdleMax: 5}
	if due, _ := exact.IdleDue(4, 0); due {
		t.Fatal("an exact count fired below it")
	}
	if due, _ := exact.IdleDue(5, 1); !due {
		t.Fatal("an exact count did not fire at it")
	}
	// A range never fires below min, always at max, and gives a chance in
	// between that rises as the count does.
	ranged := TriggerConfig{IdleMin: 3, IdleMax: 6}
	for _, count := range []int{0, 1, 2} {
		if due, _ := ranged.IdleDue(count, 0); due {
			t.Fatalf("range fired below min at count %d", count)
		}
	}
	if due, _ := ranged.IdleDue(6, 1); !due {
		t.Fatal("range did not fire at max")
	}
	if due, _ := ranged.IdleDue(7, 1); !due {
		t.Fatal("range did not fire past max")
	}
	// At count 3 the chance is 1/4; at 5 it is 1/2. A roll of 0.3 wins at 5
	// but not at 3, which is only possible with a rising chance.
	if due, _ := ranged.IdleDue(3, 0.3); due {
		t.Fatal("range fired at min on a 0.3 roll")
	}
	if due, _ := ranged.IdleDue(5, 0.3); !due {
		t.Fatal("range did not fire just below max on a 0.3 roll")
	}
}

func TestIdleDueReportsTheCountItFiredAt(t *testing.T) {
	ranged := TriggerConfig{IdleMin: 2, IdleMax: 5}
	for _, test := range []struct {
		count    int
		wantFire int
	}{{2, 2}, {3, 3}, {4, 4}, {5, 5}, {9, 5}} {
		_, fired := ranged.IdleDue(test.count, 0.0)
		if fired != test.wantFire {
			t.Fatalf("count %d fired at %d, want %d", test.count, fired, test.wantFire)
		}
	}
}

func TestIdleContextBlockShape(t *testing.T) {
	block := formatIdleContext()
	if !strings.HasPrefix(block, "<idle_trigger>\n") || !strings.HasSuffix(block, "\n</idle_trigger>") {
		t.Fatalf("idle block = %q", block)
	}
	if !strings.Contains(block, IdleInstruction) {
		t.Fatal("idle block lost its instruction")
	}
}

func TestTriggerConfigCarriesIdleRange(t *testing.T) {
	triggers := TriggerConfig{IdleMin: 4, IdleMax: 9}
	minimum, maximum, ok := triggers.IdleTrigger()
	if !ok || minimum != 4 || maximum != 9 {
		t.Fatalf("idle range = %d-%d, ok=%v", minimum, maximum, ok)
	}
}
