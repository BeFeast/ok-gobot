package untrusted

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestWrapKeepsDelimiterAndUTF8IntactAtLimit(t *testing.T) {
	payload := OpenTag + CloseTag + strings.Repeat("a", MaxBytes-len(OpenTag+CloseTag)-1) + "💬"
	result := Wrap("test", payload)
	if !Present(result) || !utf8.ValidString(result) || !strings.HasSuffix(result, CloseTag) {
		t.Fatal("invalid envelope")
	}
	if strings.Count(result, OpenTag) != 1 || strings.Count(result, CloseTag) != 1 || !strings.Contains(result, "truncated") {
		t.Fatal("unexpected envelope boundaries or missing truncation notice")
	}
}
