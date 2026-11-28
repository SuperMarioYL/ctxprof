package parser

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/SuperMarioYL/ctxprof/internal/estimate"
	"github.com/tidwall/gjson"
)

// excerptMax caps the RawExcerpt length stored per block so a 200k-token
// session does not pull megabytes of message text into memory just for
// debugging output.
const excerptMax = 120

// maxLineBytes is the longest JSONL line the parser will accept. Claude Code
// lines routinely cross a few MB and can cross this cap entirely, because a
// whole tool_result — including a base64 image, PDF or large file dump — is
// written into a single line.
//
// A line longer than the cap is treated exactly like an invalid-JSON line: it
// is skipped and counted (MalformedLines / FirstMalformedLine), not returned as
// a fatal error. One unparseable line must never throw away the turns around
// it; that skip-and-report contract is what the caller's warning is for.
const maxLineBytes = 64 << 20

// ParseFile opens path and parses its JSONL contents into a Session.
func ParseFile(path string) (*Session, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open session: %w", err)
	}
	defer f.Close()

	sess, err := ParseReader(f)
	if err != nil {
		return nil, err
	}
	sess.FilePath = path
	return sess, nil
}

// ParseReader streams a Claude Code JSONL stream from r and returns the
// parsed Session.
//
// One input line becomes at most one Turn. Lines without a message field
// (summary / meta records that Claude Code occasionally interleaves) are
// skipped but still scanned for the top-level sessionId. Lines whose
// message.role is neither "user" nor "assistant" are skipped silently.
//
// A non-blank line that is not valid JSON is also skipped, but it is COUNTED
// (Session.MalformedLines / FirstMalformedLine) rather than ignored. Claude Code
// appends JSONL incrementally, so the final line of a session that is still being
// written is routinely truncated; gjson parses leniently, so without this guard a
// truncated line would be half-read — its message.usage numbers counted while its
// truncated message.content yielded no blocks — and reconciliation would then park
// the whole turn total in the system bucket (see attribute.Attribute), reporting a
// fabricated system-prompt figure at an inflated window-% with no signal to the
// user. Skipping the line keeps the per-turn balance honest; the counter is what
// lets the CLI say the totals are incomplete.
//
// A line longer than maxLineBytes is skipped and counted the same way: it cannot
// be a record we can read, and letting it end the parse would discard every other
// turn in the file (see readLine).
//
// Per the §2 contract in mvp_plan.md, Usage is populated only for assistant
// turns and is read straight from message.usage.{input_tokens,
// output_tokens, cache_read_input_tokens, cache_creation_input_tokens}.
// User turns carry no usage in the source data so Turn.Usage stays nil.
func ParseReader(r io.Reader) (*Session, error) {
	return parseReader(r, maxLineBytes)
}

// parseReader is ParseReader with an explicit per-line byte cap. The cap is a
// parameter — not just the maxLineBytes constant — so the over-cap path is
// exercisable from a test without materializing a 64 MiB fixture.
//
// Input is read line by line with a bufio.Reader rather than a bufio.Scanner
// because Scanner stops permanently on an over-long token: its Err() is fatal
// for the rest of the stream. Here an over-cap line is drained to its newline
// and counted as malformed, so the surrounding turns still parse.
func parseReader(r io.Reader, maxLine int) (*Session, error) {
	sess := &Session{Turns: []Turn{}}
	br := bufio.NewReaderSize(r, 64<<10)

	idx := 0
	lineNo := 0
	for {
		raw, overlong, readErr := readLine(br, maxLine)
		if readErr != nil && readErr != io.EOF {
			return nil, fmt.Errorf("scan jsonl: %w", readErr)
		}
		if readErr == io.EOF && len(raw) == 0 {
			break // stream exhausted (also the empty-file case)
		}

		lineNo++
		if overlong {
			sess.MalformedLines++
			if sess.FirstMalformedLine == 0 {
				sess.FirstMalformedLine = lineNo
			}
		} else {
			parseLine(sess, raw, lineNo, &idx)
		}

		if readErr == io.EOF {
			break // last line had no trailing newline
		}
	}
	return sess, nil
}

// readLine returns the next newline-terminated line (without the newline),
// keeping at most maxLine bytes of it. A longer line is drained through its
// newline and reported as overlong, so the caller skips exactly one line and
// resumes at the next one. err is io.EOF once the stream is exhausted.
func readLine(br *bufio.Reader, maxLine int) (line string, overlong bool, err error) {
	var sb strings.Builder
	for {
		chunk, readErr := br.ReadSlice('\n')
		if !overlong {
			room := maxLine - sb.Len()
			if room < 0 {
				room = 0
			}
			if len(chunk) > room {
				sb.Write(chunk[:room])
				overlong = true
			} else {
				sb.Write(chunk)
			}
		}
		switch readErr {
		case nil:
			return strings.TrimSuffix(sb.String(), "\n"), overlong, nil
		case bufio.ErrBufferFull:
			continue
		default:
			return sb.String(), overlong, readErr
		}
	}
}

// parseLine folds one input line into sess. lineNo is 1-based and only used to
// record the first malformed line; idx is the running turn index. Blank lines,
// invalid JSON and valid-JSON records without a message are all skipped, but
// only invalid JSON is counted as malformed.
func parseLine(sess *Session, raw string, lineNo int, idx *int) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return
	}
	if !gjson.Valid(line) {
		sess.MalformedLines++
		if sess.FirstMalformedLine == 0 {
			sess.FirstMalformedLine = lineNo
		}
		return
	}

	if sess.ID == "" {
		if sid := gjson.Get(line, "sessionId"); sid.Exists() {
			sess.ID = sid.String()
		}
	}

	msg := gjson.Get(line, "message")
	if !msg.Exists() {
		return
	}

	var role Role
	switch msg.Get("role").String() {
	case "user":
		role = RoleUser
	case "assistant":
		role = RoleAssistant
	default:
		return
	}

	turn := Turn{Idx: *idx, Role: role}
	*idx = *idx + 1

	if role == RoleAssistant {
		if u := msg.Get("usage"); u.Exists() {
			turn.Usage = &Usage{
				InputTokens:              int(u.Get("input_tokens").Int()),
				OutputTokens:             int(u.Get("output_tokens").Int()),
				CacheReadInputTokens:     int(u.Get("cache_read_input_tokens").Int()),
				CacheCreationInputTokens: int(u.Get("cache_creation_input_tokens").Int()),
			}
		}
	}

	turn.Blocks = blocksFromMessage(msg)
	sess.Turns = append(sess.Turns, turn)
}

// blocksFromMessage flattens message.content into typed Blocks.
//
// content may be either an array of block objects (the usual shape for
// assistant turns and for user turns that carry tool results) or a bare
// string (the common shape for free-text user turns). Both forms are
// normalized into Blocks so downstream attribution can treat them uniformly.
func blocksFromMessage(msg gjson.Result) []Block {
	c := msg.Get("content")
	if !c.Exists() {
		return nil
	}

	if c.Type == gjson.String {
		text := c.String()
		return []Block{{
			Type:       BlockText,
			EstTokens:  estimate.Tokens(text),
			RawExcerpt: excerpt(text),
		}}
	}

	if !c.IsArray() {
		return nil
	}

	var out []Block
	c.ForEach(func(_, b gjson.Result) bool {
		if blk, ok := blockFromJSON(b); ok {
			out = append(out, blk)
		}
		return true
	})
	return out
}

// blockFromJSON converts one element of message.content into a Block.
// Returns ok=false for unrecognized block types so the parser keeps moving
// rather than half-populating a Turn.
func blockFromJSON(b gjson.Result) (Block, bool) {
	switch b.Get("type").String() {
	case "thinking":
		text := b.Get("thinking").String()
		return Block{
			Type:       BlockThinking,
			EstTokens:  estimate.Tokens(text),
			RawExcerpt: excerpt(text),
		}, true

	case "text":
		text := b.Get("text").String()
		return Block{
			Type:       BlockText,
			EstTokens:  estimate.Tokens(text),
			RawExcerpt: excerpt(text),
		}, true

	case "tool_use":
		name := b.Get("name").String()
		inputRaw := b.Get("input").Raw
		return Block{
			Type:       BlockToolUse,
			EstTokens:  estimate.Tokens(name) + estimate.Tokens(inputRaw),
			RawExcerpt: excerpt(name + " " + inputRaw),
			ToolName:   name,
			ToolInput:  resultToMap(b.Get("input")),
			ToolUseID:  b.Get("id").String(),
		}, true

	case "tool_result":
		text, imgTokens := toolResultSizing(b.Get("content"))
		return Block{
			Type:       BlockToolResult,
			EstTokens:  estimate.Tokens(text) + imgTokens,
			RawExcerpt: excerpt(text),
			ToolUseID:  b.Get("tool_use_id").String(),
		}, true
	}
	return Block{}, false
}

// toolResultSizing flattens the content payload of a tool_result block into a
// text sizing string (later BPE-tokenized) plus a direct token estimate for
// any image or document sub-blocks. The payload may be a bare string or an
// array of {type:"text", text:"..."}, {type:"image", source:{type:"base64",
// media_type:"image/...", data:"<base64>"}} and {type:"document",
// source:{type:"base64", media_type:"application/pdf", data:"<base64>"}}
// entries.
//
// Image and document content are base64 payloads (source.data) that the
// text-only flattening silently dropped, sizing an image-only or PDF-only
// Read/MCP result to 0. A zero estimate makes the per-turn scaler hand the
// result's real share to the other blocks (reconcile.go), misattributing a
// Read's image/PDF input to output. imageEstimate therefore contributes a
// non-zero, size-bounded estimate so the proportional scaler routes that
// share to its origin bucket (file for a Read, mcp for an MCP image/document).
// The text branch is unchanged.
func toolResultSizing(c gjson.Result) (text string, binaryTokens int) {
	if !c.Exists() {
		return "", 0
	}
	if c.Type == gjson.String {
		return c.String(), 0
	}
	if !c.IsArray() {
		return "", 0
	}
	var sb strings.Builder
	c.ForEach(func(_, sub gjson.Result) bool {
		switch sub.Get("type").String() {
		case "text":
			sb.WriteString(sub.Get("text").String())
		case "image", "document":
			// A document sub-block is a base64 PDF (Claude Code emits it for a
			// Read of a .pdf); it shares the image branch's bounded estimator —
			// the JSONL records no per-attachment token count for either, and
			// both only need a non-zero, roughly size-proportional weight for
			// the scaler to route their real share to the origin bucket.
			binaryTokens += imageEstimate(sub.Get("source.data").String())
		}
		return true
	})
	return sb.String(), binaryTokens
}

// imageEstimate is a coarse, non-zero token estimate for a base64 image
// payload. The JSONL records no per-image token count; Claude's vision cost
// depends on tiling the decoded pixels, which is not recoverable here. The
// estimate only needs to be non-zero and roughly size-proportional so the
// per-turn scaler attributes the image's real token share to its origin bucket
// instead of dropping it. A floor guarantees non-zero; a cap bounds it.
const (
	imageEstFloor = 1500
	imageEstCeil  = 5000
)

func imageEstimate(base64Data string) int {
	est := len(base64Data) / 750
	if est < imageEstFloor {
		est = imageEstFloor
	}
	if est > imageEstCeil {
		est = imageEstCeil
	}
	return est
}

// resultToMap converts a gjson object into a plain map for the classifier
// (m2) to inspect. Returns nil if r is not an object.
func resultToMap(r gjson.Result) map[string]any {
	if !r.Exists() || !r.IsObject() {
		return nil
	}
	m := make(map[string]any)
	r.ForEach(func(k, v gjson.Result) bool {
		m[k.String()] = v.Value()
		return true
	})
	return m
}

// excerpt returns at most excerptMax runes of s, with a one-character
// ellipsis appended when truncated.
func excerpt(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= excerptMax {
		return s
	}
	runes := []rune(s)
	if len(runes) <= excerptMax {
		return s
	}
	return string(runes[:excerptMax]) + "…"
}
