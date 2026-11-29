package ui

import (
	"testing"

	"github.com/Chomosuke9/WazzapAgent-Go/internal/control"
)

func TestParseChatDefaultsCategoriesRejectsEmptyAndUnknown(t *testing.T) {
	if _, err := parseChatDefaultsCategories(nil); err == nil {
		t.Fatal("an empty category list was accepted")
	}
	if _, err := parseChatDefaultsCategories([]string{"triggers", "nonsense"}); err == nil {
		t.Fatal("an unknown category was accepted")
	}
	categories, err := parseChatDefaultsCategories([]string{"idle", "all", "idle"})
	if err != nil {
		t.Fatalf("parse categories: %v", err)
	}
	if len(categories) != 2 || categories[0] != control.ChatSettingsResetIdle || categories[1] != control.ChatSettingsResetAll {
		t.Fatalf("categories = %#v", categories)
	}
}
