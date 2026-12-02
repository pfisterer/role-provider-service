package common

import (
	"slices"
	"strings"
	"testing"
)

func TestKinds(t *testing.T) {
	k, err := NewKinds(DefaultGroupKinds)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(k.List(), DefaultGroupKinds) {
		t.Errorf("List() = %v", k.List())
	}
	for in, want := range map[string]string{"kurs": "kurs", " Studiengang ": "studiengang", "": ""} {
		if got, err := k.Check(in); err != nil || got != want {
			t.Errorf("Check(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := k.Check("studiengnag"); err == nil || !strings.Contains(err.Error(), "studiengnag") || !strings.Contains(err.Error(), "kurs") {
		t.Errorf("a misspelt kind must be refused naming the allowed ones, got %v", err)
	}
	if _, err := NewKinds([]string{"Kurs Gruppe"}); err == nil {
		t.Error("a kind that is not token-safe must be refused")
	}
	none, _ := NewKinds(nil)
	if _, err := none.Check("kurs"); err == nil {
		t.Error("without kinds configured every kind but none is unknown")
	}
}
