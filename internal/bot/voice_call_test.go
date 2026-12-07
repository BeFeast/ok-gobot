package bot

import "testing"

func TestParseCallCommandArgs(t *testing.T) {
	to, text, ok := parseCallCommandArgs("  redmi   Hey Oleg, press 1 to confirm  ")
	if !ok || to != "redmi" || text != "Hey Oleg, press 1 to confirm" {
		t.Fatalf("unexpected parse: ok=%v to=%q text=%q", ok, to, text)
	}

	if _, _, ok := parseCallCommandArgs("redmi"); ok {
		t.Fatal("expected false when text is missing")
	}
	if _, _, ok := parseCallCommandArgs("   "); ok {
		t.Fatal("expected false on empty payload")
	}
}
