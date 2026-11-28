package parser

import (
	"strings"
	"testing"
)

// --- fix: an over-cap JSONL line aborted the whole session --------------------
//
// ParseReader used a bufio.Scanner with a 64 MiB cap and turned its error into a
// fatal one ("scan jsonl: bufio.Scanner: token too long"), so a single line over
// the cap discarded every other turn in the file. Claude Code writes a whole
// tool_result — including base64 image/PDF payloads — into one line, so the cap
// is reachable in practice. An over-cap line is the same class of unparseable
// line that ParseReader already skips and counts for invalid JSON; it must be
// skipped and counted too, not end the parse.
//
// These tests drive the unexported parseReader with a small cap so the over-cap
// path is exercised without building a 64 MiB fixture.
func TestParseReader_SkipsOverCapLineAndKeepsTheRest(t *testing.T) {
	first := `{"sessionId":"cap","message":{"role":"assistant","usage":{"input_tokens":1000,"output_tokens":500,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"text","text":"before"}]}}`
	// A single line well over the 1024-byte cap, still valid JSON.
	huge := `{"sessionId":"cap","message":{"role":"assistant","usage":{"input_tokens":70000,"output_tokens":1000,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"text","text":"` + strings.Repeat("x", 4096) + `"}]}}`
	last := `{"sessionId":"cap","message":{"role":"assistant","usage":{"input_tokens":2000,"output_tokens":700,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"text","text":"after"}]}}`
	jsonl := first + "\n" + huge + "\n" + last + "\n"

	sess, err := parseReader(strings.NewReader(jsonl), 1024)
	if err != nil {
		t.Fatalf("parseReader: %v (an over-cap line must not fail the parse)", err)
	}

	// Pre-fix the whole call failed, so both flanking turns were lost.
	if len(sess.Turns) != 2 {
		t.Fatalf("Turns = %d, want 2 (the turns around the over-cap line must survive)", len(sess.Turns))
	}
	if got := sess.Turns[0].Usage.Total(); got != 1500 {
		t.Errorf("turn 0 total = %d, want 1500", got)
	}
	if got := sess.Turns[1].Usage.Total(); got != 2700 {
		t.Errorf("turn 1 total = %d, want 2700 (the over-cap line must not be counted)", got)
	}

	// The skip must be reported through the same counters the CLI warns from.
	if sess.MalformedLines != 1 {
		t.Errorf("MalformedLines = %d, want 1", sess.MalformedLines)
	}
	if sess.FirstMalformedLine != 2 {
		t.Errorf("FirstMalformedLine = %d, want 2 (the over-cap line)", sess.FirstMalformedLine)
	}

	// Precondition (revert-verified): the offending line must be longer than the
	// cap but still valid JSON, so the case exercises the cap and not the
	// invalid-JSON guard.
	if len(huge) <= 1024 {
		t.Fatalf("fixture line is %d bytes, must exceed the 1024-byte cap", len(huge))
	}
}

// TestParseReader_UnderCapAndBlankLinesUnaffected pins the behavior the cap must
// not change: short lines parse normally, blank lines do not inflate the
// malformed count, and a final line without a trailing newline is still read.
func TestParseReader_UnderCapAndBlankLinesUnaffected(t *testing.T) {
	jsonl := "\n" +
		`{"sessionId":"ok","message":{"role":"user","content":"hi"}}` + "\n" +
		"\n" +
		`{"sessionId":"ok","message":{"role":"assistant","usage":{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":3,"cache_creation_input_tokens":4},"content":[{"type":"text","text":"hello"}]}}`

	sess, err := parseReader(strings.NewReader(jsonl), 1024)
	if err != nil {
		t.Fatalf("parseReader: %v", err)
	}
	if len(sess.Turns) != 2 {
		t.Fatalf("Turns = %d, want 2", len(sess.Turns))
	}
	if sess.MalformedLines != 0 {
		t.Errorf("MalformedLines = %d, want 0 (blank lines are not malformed)", sess.MalformedLines)
	}
	if sess.Turns[1].Usage == nil || sess.Turns[1].Usage.Total() != 10 {
		t.Errorf("last turn (no trailing newline) usage = %v, want total 10", sess.Turns[1].Usage)
	}
}
