package sandbox

import "testing"

func TestParseSessionOutput(t *testing.T) {
	begin := "__AT_BEGIN_abc__"
	end := "__AT_END_abc__:"
	chunk := begin + "\nhello\nworld\n" + end + "0\n"
	code, out, ok := parseSessionOutput(chunk, begin, end)
	if !ok {
		t.Fatal("expected marker")
	}
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	if out != "hello\nworld\n" {
		t.Fatalf("out = %q", out)
	}
}

func TestParseSessionOutputNonZero(t *testing.T) {
	begin := "__AT_BEGIN_abc__"
	end := "__AT_END_abc__:"
	chunk := "noise\n" + begin + "\nfail\n" + end + "42\n"
	code, out, ok := parseSessionOutput(chunk, begin, end)
	if !ok || code != 42 || out != "fail\n" {
		t.Fatalf("code=%d out=%q ok=%v", code, out, ok)
	}
}

func TestParseSessionOutputMissingEnd(t *testing.T) {
	begin := "__AT_BEGIN_abc__"
	end := "__AT_END_abc__:"
	chunk := begin + "\npartial"
	if _, _, ok := parseSessionOutput(chunk, begin, end); ok {
		t.Fatal("should not be done")
	}
	if got := partialSessionOutput(chunk, begin); got != "partial" {
		t.Fatalf("partial = %q", got)
	}
}

func TestSessionIDPattern(t *testing.T) {
	valid := []string{"a", "job-1", "A_b-9", "0123456789abcdef"}
	for _, id := range valid {
		if !sessionIDPattern.MatchString(id) {
			t.Errorf("valid id rejected: %q", id)
		}
	}
	invalid := []string{"", "../x", "a/b", "a b", "a.b", "x;rm"}
	for _, id := range invalid {
		if sessionIDPattern.MatchString(id) {
			t.Errorf("invalid id accepted: %q", id)
		}
	}
}
