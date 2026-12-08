package bot

import "testing"

func TestParseCallCommandArgs(t *testing.T) {
	to, text, noConfirm, ok := parseCallCommandArgs("  redmi   Hey Oleg, press 1 to confirm  ")
	if !ok || noConfirm || to != "redmi" || text != "Hey Oleg, press 1 to confirm" {
		t.Fatalf("unexpected parse: ok=%v noConfirm=%v to=%q text=%q", ok, noConfirm, to, text)
	}

	to, text, noConfirm, ok = parseCallCommandArgs("--no-confirm oleg Good morning!")
	if !ok || !noConfirm || to != "oleg" || text != "Good morning!" {
		t.Fatalf("unexpected parse with leading --no-confirm: ok=%v noConfirm=%v to=%q text=%q", ok, noConfirm, to, text)
	}

	to, text, noConfirm, ok = parseCallCommandArgs("oleg --no-confirm Good morning!")
	if !ok || !noConfirm || to != "oleg" || text != "Good morning!" {
		t.Fatalf("unexpected parse with target-first --no-confirm: ok=%v noConfirm=%v to=%q text=%q", ok, noConfirm, to, text)
	}

	if _, _, _, ok := parseCallCommandArgs("redmi"); ok {
		t.Fatal("expected false when text is missing")
	}
	if _, _, _, ok := parseCallCommandArgs("--no-confirm redmi"); ok {
		t.Fatal("expected false when text is missing after --no-confirm")
	}
}
