package sandbox

import (
	"strconv"
	"strings"
	"testing"
)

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

func TestSessionOutputParserSplitMarkers(t *testing.T) {
	begin := []byte("__AT_BEGIN_abc__")
	end := []byte("__AT_END_abc__:")
	p := &sessionOutputParser{begin: begin, end: end, max: 1024}
	if done, _, _ := p.feed([]byte("noise__AT_BE")); done {
		t.Fatal("unexpected done")
	}
	done, code, overflow := p.feed([]byte("GIN_abc__\nhello__AT_END_"))
	if done || overflow {
		t.Fatalf("done=%v overflow=%v", done, overflow)
	}
	done, code, overflow = p.feed([]byte("abc__:0\n"))
	if !done || overflow || code != 0 {
		t.Fatalf("done=%v code=%d overflow=%v", done, code, overflow)
	}
	if got := p.outputString(); got != "hello" {
		t.Fatalf("output = %q", got)
	}
}

func TestSessionOutputParserOverflow(t *testing.T) {
	begin := []byte("B")
	end := []byte("E")
	p := &sessionOutputParser{begin: begin, end: end, max: 4}
	done, _, overflow := p.feed([]byte("B12345"))
	if done || !overflow {
		t.Fatalf("done=%v overflow=%v", done, overflow)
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

func TestSessionOutputParserWaitsForCompleteExitCode(t *testing.T) {
	begin := []byte("__AT_BEGIN_abc__")
	end := []byte("__AT_END_abc__:")
	p := &sessionOutputParser{begin: begin, end: end, max: 1024}
	if done, _, _ := p.feed([]byte("__AT_BEGIN_abc__\nhello\n")); done {
		t.Fatal("unexpected done before end marker")
	}
	if done, _, _ := p.feed([]byte("__AT_END_abc__:")); done {
		t.Fatal("unexpected done without newline")
	}
	if done, _, _ := p.feed([]byte("12")); done {
		t.Fatal("unexpected done with partial exit code")
	}
	done, code, overflow := p.feed([]byte("7\n"))
	if !done || overflow || code != 127 {
		t.Fatalf("done=%v code=%d overflow=%v", done, code, overflow)
	}
	if got := p.outputString(); got != "hello\n" {
		t.Fatalf("output = %q", got)
	}
}

func TestShellSessionCancelTokens(t *testing.T) {
	s := newShellSession("s", 1, nil)
	cancelled := make([]bool, 2)
	t1 := s.setCancel(func() { cancelled[0] = true })
	_ = s.setCancel(func() { cancelled[1] = true })
	s.clearCancel(t1)
	s.markClosed()
	if cancelled[0] {
		t.Fatal("cleared cancel function should not run")
	}
	if !cancelled[1] {
		t.Fatal("remaining cancel function should run on close")
	}
}

// parseSessionOutput extracts the command output and exit code between markers.
func partialSessionOutput(chunk, begin string) string {
	idx := strings.LastIndex(chunk, begin)
	if idx < 0 {
		return ""
	}
	return strings.TrimPrefix(chunk[idx+len(begin):], "\n")
}

func parseSessionOutput(chunk, begin, end string) (int, string, bool) {
	endIdx := strings.Index(chunk, end)
	if endIdx < 0 {
		return 0, "", false
	}
	beginIdx := strings.LastIndex(chunk[:endIdx], begin)
	if beginIdx < 0 {
		return 0, "", false
	}
	output := chunk[beginIdx+len(begin) : endIdx]
	output = strings.TrimPrefix(output, "\n")
	rest := chunk[endIdx+len(end):]
	nl := strings.IndexByte(rest, '\n')
	if nl < 0 {
		return 0, "", false
	}
	code, err := strconv.Atoi(strings.TrimSpace(rest[:nl]))
	if err != nil {
		code = -1
	}
	return code, output, true
}
