package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/SuperMarioYL/ctxprof/internal/parser"
	"github.com/SuperMarioYL/ctxprof/internal/schema"
)

// writeSession drops a minimal two-turn Claude Code JSONL file and returns its path.
func writeSession(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "session.jsonl")
	// One assistant turn with usage so attribution produces a non-empty allocation.
	lines := []string{
		`{"sessionId":"test-session","message":{"role":"user","content":"hello there"}}`,
		`{"sessionId":"test-session","message":{"role":"assistant","usage":{"input_tokens":100,"output_tokens":50,"cache_read_input_tokens":0,"cache_creation_input_tokens":900},"content":[{"type":"text","text":"hi back"}]}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write session: %v", err)
	}
	return p
}

// runCmd executes the root command with args and returns combined stdout.
func runCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	// Reset globals between runs so flag state from a prior invocation never leaks.
	flagJSON, flagSession, flagNoColor, flagWindowMax, flagCutCandidates, flagTrendSince =
		false, "", false, 200_000, 0, ""
	flagCompareTopItems = 10
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// TestAttributeSubcommandAcceptsWindowMax is the regression test for the
// fix-attribute-subcmd-flag-gap milestone: before the fix the root registered
// --window-max as a LOCAL flag, so `attribute … --window-max N` errored with
// "unknown flag" and the subcommand silently used the 200000 default. After
// promoting it to a PersistentFlag the subcommand both accepts the flag AND uses
// it as the headline denominator.
func TestAttributeSubcommandAcceptsWindowMax(t *testing.T) {
	sess := writeSession(t)
	out, err := runCmd(t, "attribute", sess, "--window-max", "100000", "--no-color")
	if err != nil {
		t.Fatalf("attribute --window-max should be accepted, got error: %v\noutput:\n%s", err, out)
	}
	if strings.Contains(out, "unknown flag") {
		t.Fatalf("attribute rejected --window-max:\n%s", out)
	}
	// The denominator in the headline must be the passed window, not the default.
	if !strings.Contains(out, "100,000") {
		t.Errorf("headline should use --window-max 100,000 denominator:\n%s", out)
	}
	if strings.Contains(out, "200,000") {
		t.Errorf("headline still shows default 200,000 despite --window-max 100000:\n%s", out)
	}
}

// TestAttributeSubcommandAcceptsNoColor confirms the other previously-unavailable
// persistent flag is now honored on the subcommand.
func TestAttributeSubcommandAcceptsNoColor(t *testing.T) {
	sess := writeSession(t)
	out, err := runCmd(t, "attribute", sess, "--no-color")
	if err != nil {
		t.Fatalf("attribute --no-color should be accepted, got: %v\n%s", err, out)
	}
	if strings.Contains(out, "unknown flag") {
		t.Fatalf("attribute rejected --no-color:\n%s", out)
	}
}

// TestCutCandidatesFlagRenders confirms --cut-candidates surfaces the section on
// the root command for a session that has named items.
func TestCutCandidatesFlagRenders(t *testing.T) {
	sess := writeSession(t)
	out, err := runCmd(t, sess, "--no-color", "--cut-candidates", "3")
	if err != nil {
		t.Fatalf("--cut-candidates should be accepted, got: %v\n%s", err, out)
	}
	// The minimal fixture has no named items, so the cut section is correctly
	// silent; the run must still succeed and render the tree headline.
	if !strings.Contains(out, "test-session") {
		t.Errorf("expected tree headline for the session:\n%s", out)
	}
}

// TestAttributeSubcommandAcceptsCutCandidates confirms `attribute` still honors
// --cut-candidates after it moved from a root PersistentFlag to a local flag
// re-declared on the subcommand (mirroring --json). profile() reads
// flagCutCandidates on both the root and attribute paths.
func TestAttributeSubcommandAcceptsCutCandidates(t *testing.T) {
	sess := writeSession(t)
	out, err := runCmd(t, "attribute", sess, "--no-color", "--cut-candidates", "3")
	if err != nil {
		t.Fatalf("attribute --cut-candidates should be accepted, got: %v\n%s", err, out)
	}
	if strings.Contains(out, "unknown flag") {
		t.Fatalf("attribute rejected --cut-candidates:\n%s", out)
	}
}

// TestCutCandidatesRejectedOnTrendCompare is the regression test for
// fix-cut-candidates-silent-noop-on-subcommands: --cut-candidates used to be a
// root PersistentFlag, so `trend`/`compare` advertised it on --help yet never
// read it — accepting the flag and silently rendering nothing. Now it is local
// to root + attribute, so trend/compare must REJECT it with "unknown flag"
// instead of swallowing it.
func TestCutCandidatesRejectedOnTrendCompare(t *testing.T) {
	a := writeSession(t)
	b := writeSession(t)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"trend", []string{"trend", a, b, "--cut-candidates", "5"}},
		{"compare", []string{"compare", a, b, "--cut-candidates", "5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runCmd(t, tc.args...)
			if err == nil {
				t.Fatalf("%s should REJECT --cut-candidates (was a silent no-op), but it was accepted:\n%s", tc.name, out)
			}
			if !strings.Contains(out, "unknown flag") && !strings.Contains(err.Error(), "unknown flag") {
				t.Fatalf("%s should error 'unknown flag' for --cut-candidates, got: %v\n%s", tc.name, err, out)
			}
		})
	}
}

// TestTrendNeedsTwoSessions confirms the trend command rejects a single session.
func TestTrendNeedsTwoSessions(t *testing.T) {
	sess := writeSession(t)
	_, err := runCmd(t, "trend", sess, "--no-color")
	if err == nil {
		t.Fatal("trend with a single session should error")
	}
	if !strings.Contains(err.Error(), "at least 2") {
		t.Errorf("expected 'at least 2 sessions' error, got: %v", err)
	}
}

// TestTrendTwoSessions runs trend over two real fixture files end-to-end.
func TestTrendTwoSessions(t *testing.T) {
	a := writeSession(t)
	b := writeSession(t)
	out, err := runCmd(t, "trend", a, b, "--no-color")
	if err != nil {
		t.Fatalf("trend over two sessions failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "bucket") || !strings.Contains(out, "Δ first→last") {
		t.Errorf("trend table missing header:\n%s", out)
	}
}

// touchMtime sets a file's modification time so ordering-by-mtime is testable.
func touchMtime(t *testing.T, path string, mod time.Time) {
	t.Helper()
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

// TestSortPathsByMtime is the direct regression test for fix-trend-explicit-args-unordered:
// explicit trend path args (including a lexically-expanded shell glob) must be ordered
// oldest→newest by mtime, NOT taken in argv order. Passing paths newest-first must come
// back oldest-first.
func TestSortPathsByMtime(t *testing.T) {
	dir := t.TempDir()
	older := filepath.Join(dir, "z-older.jsonl") // lexically LAST, but oldest mtime
	newer := filepath.Join(dir, "a-newer.jsonl") // lexically FIRST, but newest mtime
	for _, p := range []string{older, newer} {
		if err := os.WriteFile(p, []byte("{}\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	base := time.Now().Add(-time.Hour)
	touchMtime(t, older, base)
	touchMtime(t, newer, base.Add(30*time.Minute))

	// Pass NEWEST first (the wrong order the bug shipped verbatim).
	got := sortPathsByMtime([]string{newer, older})
	if len(got) != 2 || got[0] != older || got[1] != newer {
		t.Fatalf("expected oldest→newest [%s %s], got %v", older, newer, got)
	}

	// A lexical glob order (a-newer before z-older) must ALSO come back mtime-ordered,
	// not lexical — this is the `ctxprof trend *.jsonl` case.
	glob := sortPathsByMtime([]string{newer, older}) // shell would hand these lexically
	if glob[0] != older {
		t.Errorf("lexical glob order must be re-sorted by mtime; got first=%s want %s", glob[0], older)
	}
}

// TestTrendOrdersExplicitArgsByMtime is the end-to-end guard: `ctxprof trend new old`
// (out of order) must render the Δ column with the sign the mtime order implies, not the
// argv order. The older session has a smaller skill bucket; passing newer-first must still
// produce a POSITIVE first→last skill delta because trend re-sorts to oldest→newest.
func TestTrendOrdersExplicitArgsByMtime(t *testing.T) {
	dir := t.TempDir()
	// Older session: small assistant turn (fewer tokens).
	oldP := filepath.Join(dir, "old.jsonl")
	if err := os.WriteFile(oldP, []byte(
		`{"sessionId":"old","message":{"role":"assistant","usage":{"input_tokens":10,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"tool_use","name":"Skill","input":{"command":"caveman"}}]}}`+"\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	// Newer session: larger assistant turn (more tokens in the same skill).
	newP := filepath.Join(dir, "new.jsonl")
	if err := os.WriteFile(newP, []byte(
		`{"sessionId":"new","message":{"role":"assistant","usage":{"input_tokens":5000,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"tool_use","name":"Skill","input":{"command":"caveman"}}]}}`+"\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	touchMtime(t, oldP, base)
	touchMtime(t, newP, base.Add(30*time.Minute))

	// Pass NEWEST first — the exact input that used to render a backward axis.
	out, err := runCmd(t, "trend", newP, oldP, "--no-color")
	if err != nil {
		t.Fatalf("trend failed: %v\n%s", err, out)
	}
	// Oldest→newest ordering means the skill grew 10 → 5,000, so the Δ must be POSITIVE.
	if !strings.Contains(out, "+4,990") {
		t.Errorf("trend should order oldest→newest and show a positive skill Δ (+4,990), got:\n%s", out)
	}
	if strings.Contains(out, "-4,990") {
		t.Errorf("trend rendered a backward (negative) Δ despite newer-first args — ordering not applied:\n%s", out)
	}
}

// TestCompareTwoSessions runs the compare subcommand end-to-end over two fixtures and
// asserts the per-bucket table + read-only contract render.
func TestCompareTwoSessions(t *testing.T) {
	dir := t.TempDir()
	oldP := filepath.Join(dir, "old.jsonl")
	newP := filepath.Join(dir, "new.jsonl")
	if err := os.WriteFile(oldP, []byte(
		`{"sessionId":"old","message":{"role":"assistant","usage":{"input_tokens":1000,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"tool_use","name":"Skill","input":{"command":"caveman"}}]}}`+"\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newP, []byte(
		`{"sessionId":"new","message":{"role":"assistant","usage":{"input_tokens":4000,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"tool_use","name":"Skill","input":{"command":"caveman"}}]}}`+"\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCmd(t, "compare", oldP, newP, "--no-color")
	if err != nil {
		t.Fatalf("compare failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "compare") || !strings.Contains(out, "Δ = new − old") {
		t.Errorf("compare header missing:\n%s", out)
	}
	// skill grew 1000 → 4000, Δ +3,000.
	if !strings.Contains(out, "+3,000") {
		t.Errorf("compare missing skill Δ +3,000:\n%s", out)
	}
	if !strings.Contains(out, "diagnosis only") {
		t.Errorf("compare must state diagnosis only:\n%s", out)
	}
}

// TestCompareNeedsExactlyTwo confirms the compare subcommand rejects other arg counts.
func TestCompareNeedsExactlyTwo(t *testing.T) {
	sess := writeSession(t)
	if _, err := runCmd(t, "compare", sess, "--no-color"); err == nil {
		t.Error("compare with one session should error")
	}
}

// TestCompareJSON confirms --json emits both allocations plus bucket_deltas.
func TestCompareJSON(t *testing.T) {
	sess := writeSession(t)
	other := writeSession(t)
	out, err := runCmd(t, "compare", sess, other, "--json", "--no-color")
	if err != nil {
		t.Fatalf("compare --json failed: %v\n%s", err, out)
	}
	for _, want := range []string{`"schema_version": "compare/v1"`, `"bucket_deltas"`, `"old"`, `"new"`} {
		if !strings.Contains(out, want) {
			t.Errorf("compare --json missing %q:\n%s", want, out)
		}
	}
}

// TestTrendLabel_MultibyteSessionIDNoMidRune is the regression test for
// fix-trend-label-byte-slice-session-id: trendLabel (and compareLabel, which
// delegates to it) shortened the session id via `id = id[:8]`, a byte-index slice
// that cuts a multibyte (CJK/emoji) sessionId mid-rune and emits invalid UTF-8
// into the trend/compare column header — the same defect class the v0.2
// fix-truncate-byte-slice-multibyte removed for item names (tree_test.go pins
// utf8.ValidString against it). The fix truncates at 8 RUNES so the label never
// splits a multibyte rune. Claude Code sessionIds are ULIDs (ASCII) so this is
// latent today, but the schema is harness-agnostic: a non-ASCII sessionId (a
// future harness, or a hand-fed JSONL) would corrupt the rendered header. The
// tree headline (alloc.SessionID verbatim) and --json are unaffected.
//
// A direct trendLabel test is the reliable guard: render.Trend/Compare pass the
// label through the display-width-aware truncate() (internal/render/tree.go),
// which heals invalid bytes into U+FFFD — so an end-to-end utf8.Valid on the
// rendered output could PASS even with the byte-slice bug. Asserting rune
// count == 8 on the RAW label pins the fix at its source.
func TestTrendLabel_MultibyteSessionIDNoMidRune(t *testing.T) {
	cases := []struct {
		name string
		// session is the multibyte (or ASCII-control) sessionId fed in.
		session string
		// buggyValid reports whether the OLD byte slice `session[:8]` is itself
		// valid UTF-8. For 3-byte CJK runes (8 mod 3 != 0) it is NOT, so those
		// cases genuinely exercise the mid-rune cut. A 10-char ASCII id lands on a
		// rune boundary (8 mod 1 == 0) so the byte slice is valid — that case
		// confirms the fix is behavior-preserving for the common ULID path, not
		// that it alone catches the bug.
		buggyValid bool
	}{
		{"short CJK (3 runes, 9 bytes — bug corrupts even a 3-rune id)", "短会话", false},
		{"pure CJK (3-byte runes)", "上下文窗口分析工具一二三四五六七八九十", false},
		{"mixed CJK + ascii", "会话编号01上下文窗口分析工具测试数据", false},
		{"emoji + CJK mix", "😀上下文窗口分析工具测试😀数据一二三", false},
		{"ascii ULID-like (behavior preserved)", "abc123ulid", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alloc := parser.Allocation{SessionID: tc.session}
			label := trendLabel("irrelevant.jsonl", alloc)

			// Core regression assertion (mirrors tree_test.go's utf8.ValidString):
			// the label must never split a multibyte rune.
			if !utf8.ValidString(label) {
				t.Fatalf("trendLabel(%q) = %q is not valid UTF-8 (mid-rune split)", tc.session, label)
			}

			// Truncation is at 8 RUNES, not 8 bytes: a >8-rune id yields exactly 8
			// runes; a <=8-rune id is returned whole.
			sessionRunes := []rune(tc.session)
			want := 8
			if len(sessionRunes) < 8 {
				want = len(sessionRunes)
			}
			if r := []rune(label); len(r) != want {
				t.Errorf("trendLabel(%q) = %q has %d runes, want %d (8 runes not 8 bytes)", tc.session, label, len(r), want)
			}

			// No data corruption beyond truncation: the label is the id's first
			// `want` runes, verbatim.
			wantLabel := string(sessionRunes[:want])
			if label != wantLabel {
				t.Errorf("trendLabel(%q) = %q, want first %d runes %q", tc.session, label, want, wantLabel)
			}

			// Precondition (revert-verified): the OLD byte slice must have been
			// invalid UTF-8 for the multibyte cases, so each such case genuinely
			// guards the bug. If it ever reads valid, the case no longer exercises a
			// mid-rune cut and must be replaced.
			buggy := tc.session
			if len(buggy) > 8 {
				buggy = buggy[:8]
			}
			if utf8.ValidString(buggy) != tc.buggyValid {
				t.Errorf("precondition for %q: byte-slice `[:8]` valid=%v, want %v (case no longer guards the bug)", tc.session, utf8.ValidString(buggy), tc.buggyValid)
			}

			// compareLabel delegates to trendLabel — it must stay valid and equal.
			if got := compareLabel("irrelevant.jsonl", alloc); got != label || !utf8.ValidString(got) {
				t.Errorf("compareLabel diverged from trendLabel or is invalid UTF-8: got %q", got)
			}
		})
	}
}

// TestVersionVarTracksVersionFile is the regression test for
// fix-version-var-dev-marker-drift: main.version defaulted to the hardcoded
// "v0.1.0-dev" marker and was only set via GoReleaser -ldflags at release. The
// documented install method (`go install github.com/SuperMarioYL/ctxprof/cmd/ctxprof@latest`
// in README.md and web/site.json) applies no ldflags, so every go-install user ran
// `ctxprof version` and saw "ctxprof v0.1.0-dev" instead of the shipped release —
// while main.version and the VERSION file silently drifted across the v0.8.0/v0.9.0
// releases. The var must now carry the real release number and stay in lockstep with
// the VERSION file, asserted here. Pre-fix (v0.9.0): version == "v0.1.0-dev" and the
// VERSION file read "0.8.0", so both assertions below FAIL. Post-fix: version is the
// real release and equals the VERSION file.
func TestVersionVarTracksVersionFile(t *testing.T) {
	if version == "v0.1.0-dev" {
		t.Fatalf("main.version is the dev marker %q — `go install ...@latest` (no ldflags) reports the wrong version", version)
	}
	raw, err := os.ReadFile("../../VERSION")
	if err != nil {
		t.Fatalf("read VERSION file: %v", err)
	}
	want := strings.TrimSpace(string(raw))
	if version != want {
		t.Errorf("main.version = %q, VERSION file = %q — version var must track the VERSION file (drift); run the version bump so both carry the release number", version, want)
	}
	// Sanity: the reported version is non-empty and dotted (e.g. "0.10.0").
	if version == "" || !strings.Contains(version, ".") {
		t.Errorf("main.version = %q, want a dotted release number", version)
	}

	// web/site.json's meta.content_version is the third surface the v0.10.0 fix
	// named as silently diverging (before that release the file carried no
	// content_version at all). Guard it here so a release that bumps VERSION but
	// forgets the site manifest fails mechanically instead of shipping a site
	// pinned to the previous version.
	siteRaw, err := os.ReadFile("../../web/site.json")
	if err != nil {
		t.Fatalf("read web/site.json: %v", err)
	}
	var site struct {
		Meta struct {
			ContentVersion string `json:"content_version"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(siteRaw, &site); err != nil {
		t.Fatalf("parse web/site.json: %v", err)
	}
	if site.Meta.ContentVersion != want {
		t.Errorf("web/site.json meta.content_version = %q, VERSION file = %q — the site manifest must track the release (drift)", site.Meta.ContentVersion, want)
	}
}

// --- fix: --json output HTML-escaped paths ------------------------------------
//
// The three encoding/json encoders in main.go (profile / runTrend / runCompare)
// never called SetEscapeHTML(false), so Go's default HTML escaping turned every
// '<', '>' and '&' in file paths / item names into \u003c \u003e \u0026 on the
// machine surface — while the parse surface (render.PerTurnJSON) already emits
// the raw string. A Read of "a<b>&c.go" must round-trip raw in --json output.
func TestJSONOutputDoesNotHTMLEscapePaths(t *testing.T) {
	sess := writeSession(t)
	// Rebuild the fixture with a path carrying HTML-significant bytes: a Read
	// tool_use + tool_result pair, then an assistant turn.
	dir := filepath.Dir(sess)
	p := filepath.Join(dir, "html.jsonl")
	lines := []string{
		`{"sessionId":"html","message":{"role":"user","content":[{"type":"tool_use","id":"tu_1","name":"Read","input":{"file_path":"/tmp/a<b>&c.go"}}]}}`,
		`{"sessionId":"html","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":[{"type":"text","text":"package main"}]}]}}`,
		`{"sessionId":"html","message":{"role":"assistant","usage":{"input_tokens":500,"output_tokens":30,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"text","text":"done"}]}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write session: %v", err)
	}

	out, err := runCmd(t, p, "--json", "--no-color")
	if err != nil {
		t.Fatalf("--json run: %v\n%s", err, out)
	}
	if strings.Contains(out, `\u003c`) || strings.Contains(out, `\u0026`) {
		t.Errorf("--json output HTML-escaped the path (found \\u003c/\\u0026):\n%s", out)
	}
	if !strings.Contains(out, "/tmp/a<b>&c.go") {
		t.Errorf("--json output does not carry the raw path /tmp/a<b>&c.go:\n%s", out)
	}

	// The compare --json encoder has the same obligation.
	out2, err := runCmd(t, "compare", p, p, "--json", "--no-color")
	if err != nil {
		t.Fatalf("compare --json run: %v\n%s", err, out2)
	}
	if strings.Contains(out2, `\u003c`) || strings.Contains(out2, `\u0026`) {
		t.Errorf("compare --json output HTML-escaped the path:\n%s", out2)
	}
}

// --- fix: truncated JSONL line half-parsed into a phantom turn ----------------
//
// A truncated final line (a session read while it is still being written) is not
// valid JSON, but gjson parses it leniently: pre-fix the CLI counted the turn's
// half-read usage while its truncated content yielded no blocks, so reconciliation
// parked the whole 214,000-token total in the system bucket and printed
// "system ... 214,000 (99.3%)" at 105% of window with exit 0 and no warning. The
// truncated line must now be skipped AND reported.
func TestTruncatedSessionLineWarnsAndIsNotCounted(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "trunc.jsonl")
	lines := []string{
		`{"sessionId":"trunc","message":{"role":"user","content":"hi"}}`,
		`{"sessionId":"trunc","message":{"role":"assistant","usage":{"input_tokens":1000,"output_tokens":500,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"text","text":"hello"}]}}`,
		// Cut mid-write after "cache_creation_inp — invalid JSON, yet gjson still
		// resolves input_tokens / output_tokens / cache_read_input_tokens.
		`{"sessionId":"trunc","message":{"role":"assistant","usage":{"input_tokens":90000,"output_tokens":4000,"cache_read_input_tokens":120000,"cache_creation_inp`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write session: %v", err)
	}

	out, err := runCmd(t, p, "--no-color")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	// The truncated turn's half-read usage must not be counted (pre-fix: cumulative
	// 215,500, occupancy 210,000 = 105% of window, system 214,000).
	if strings.Contains(out, "214,000") || strings.Contains(out, "215,500") || strings.Contains(out, "105%") {
		t.Errorf("truncated line was half-parsed into a phantom turn:\n%s", out)
	}
	if !strings.Contains(out, "1,500 tokens cumulative") {
		t.Errorf("expected only the valid turn's 1,500 cumulative tokens:\n%s", out)
	}
	// The skip must be reported, not silent.
	if !strings.Contains(out, "warning: skipped 1 unparseable line") {
		t.Errorf("expected a warning naming the skipped line:\n%s", out)
	}
}

// TestDemoTapeHasNoRetiredFieldOrLicenseMismatch pins the two recorded-demo
// defects fixed in v0.12.0 so the tape cannot drift again. docs/demo.tape is
// rendered by .github/workflows/demo.yml into assets/demo.gif, the flagship
// visual embedded in both READMEs and on the project site:
//   - its jq frame queried .total_tokens, a key RENAMED to cumulative_tokens in
//     v0.2 (the schema has no total_tokens property), so the shipped gif rendered
//     "total": null;
//   - its closing frame advertised MIT while the repository LICENSE is Apache-2.0.
func TestDemoTapeHasNoRetiredFieldOrLicenseMismatch(t *testing.T) {
	tape, err := os.ReadFile("../../docs/demo.tape")
	if err != nil {
		t.Fatalf("read docs/demo.tape: %v", err)
	}
	s := string(tape)

	if strings.Contains(s, "total_tokens") {
		t.Error("docs/demo.tape still queries the retired total_tokens key (renamed to cumulative_tokens in v0.2) — the rendered gif prints a null total")
	}
	if !strings.Contains(s, ".cumulative_tokens") {
		t.Error("docs/demo.tape should query .cumulative_tokens so the recorded demo shows real throughput")
	}

	lic, err := os.ReadFile("../../LICENSE")
	if err != nil {
		t.Fatalf("read LICENSE: %v", err)
	}
	if strings.Contains(string(lic), "Apache License") && strings.Contains(s, "MIT") {
		t.Error("docs/demo.tape claims MIT while LICENSE is Apache-2.0 — the rendered gif advertises the wrong license")
	}
}

// --- fix: session-derived text reached the terminal raw ----------------------
//
// Item names (a Read's file_path, a Skill's command) and session ids come
// verbatim from the JSONL. Pre-fix an ESC byte reached the terminal even with
// --no-color and a newline fabricated an extra tree row. The render layer now
// escapes control runes; --json must still carry the raw string.
func TestControlCharsInSessionTextAreNotEmittedRaw(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ctrl.jsonl")
	lines := []string{
		`{"sessionId":"sess\u001b[31m","message":{"role":"user","content":[{"type":"tool_use","id":"tu_1","name":"Read","input":{"file_path":"/tmp/a\n└── x"}}]}}`,
		`{"sessionId":"sess\u001b[31m","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":[{"type":"text","text":"package main"}]}]}}`,
		`{"sessionId":"sess\u001b[31m","message":{"role":"assistant","usage":{"input_tokens":900,"output_tokens":100,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"text","text":"done"}]}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write session: %v", err)
	}

	out, err := runCmd(t, p, "--no-color", "--cut-candidates", "3")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if strings.ContainsRune(out, 0x1b) {
		t.Errorf("tree/cut-candidate output carries a raw ESC byte despite --no-color:\n%q", out)
	}
	// The item row must contain the escaped name, and the newline in it must not
	// have started a line that looks like a bucket row.
	if !strings.Contains(out, `/tmp/a\n└── x`) {
		t.Errorf("expected the escaped item name in the output:\n%s", out)
	}
	if strings.Contains(out, "\n└── x") {
		t.Errorf("a newline in a file_path forged an extra row:\n%s", out)
	}

	// The JSON surface is a data surface: the raw path must round-trip untouched
	// (the control runes are only escaped for the terminal).
	jout, err := runCmd(t, p, "--json", "--no-color")
	if err != nil {
		t.Fatalf("--json run: %v\n%s", err, jout)
	}
	if !strings.Contains(jout, `\n└── x`) {
		t.Errorf("--json should carry the raw file_path (JSON-escaped newline):\n%s", jout)
	}
}

// --- fix: an over-cap JSONL line aborted the whole session -------------------
//
// The parser's 64 MiB line cap used to be fatal for the entire file
// ("Error: scan jsonl: bufio.Scanner: token too long", exit 1, no tree) even
// though the turns around the over-long line were perfectly readable. Claude Code
// puts a whole tool_result in one line, so a large file/blob dump crosses the cap
// in ordinary use. The over-cap line is now skipped, counted and warned about,
// exactly like the invalid-JSON lines v0.12 already skips.
func TestOversizedSessionLineWarnsInsteadOfFailing(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bigline.jsonl")
	var b strings.Builder
	b.WriteString(`{"sessionId":"big","message":{"role":"assistant","usage":{"input_tokens":1000,"output_tokens":500,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"text","text":"before"}]}}` + "\n")
	b.WriteString(`{"sessionId":"big","message":{"role":"assistant","usage":{"input_tokens":70000,"output_tokens":1000,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"text","text":"`)
	b.WriteString(strings.Repeat("x", 65<<20)) // one line over the 64 MiB cap
	b.WriteString(`"}]}}` + "\n")
	b.WriteString(`{"sessionId":"big","message":{"role":"assistant","usage":{"input_tokens":2000,"output_tokens":700,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"text","text":"after"}]}}` + "\n")
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write session: %v", err)
	}

	out, err := runCmd(t, p, "--no-color")
	if err != nil {
		t.Fatalf("an over-cap line must not fail the run, got: %v\n%s", err, out)
	}
	if strings.Contains(out, "token too long") {
		t.Errorf("run still reports the fatal scanner error:\n%s", out)
	}
	// Cumulative is the two readable turns only: 1,500 + 2,700.
	if !strings.Contains(out, "4,200 tokens cumulative") {
		t.Errorf("expected 4,200 cumulative tokens from the two readable turns:\n%s", out)
	}
	if !strings.Contains(out, "warning: skipped 1 unparseable line") {
		t.Errorf("the skipped over-cap line must be reported:\n%s", out)
	}
}

// --- fix: a degenerate session rendered a confident 0% -----------------------
//
// A file with no assistant turn carrying message.usage (empty, not a session,
// user-turns-only, a subagent transcript) used to render "0 / 200,000 tokens
// (0% of window)" and exit 0 with nothing on stderr — indistinguishable from a
// real session that used no context. It must now say so.
func TestNoUsageSessionWarnsInsteadOfConfidentZero(t *testing.T) {
	dir := t.TempDir()
	userOnly := filepath.Join(dir, "useronly.jsonl")
	if err := os.WriteFile(userOnly, []byte(
		`{"sessionId":"only-user","message":{"role":"user","content":"hello"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := runCmd(t, userOnly, "--no-color")
	if err != nil {
		t.Fatalf("degenerate session should still exit 0, got: %v\n%s", err, out)
	}
	if !strings.Contains(out, "warning: no assistant turns with usage") {
		t.Errorf("expected a no-usage warning for a user-only session:\n%s", out)
	}

	// An empty file (and a file that is not a session at all) behaves the same.
	empty := filepath.Join(dir, "empty.jsonl")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = runCmd(t, empty, "--no-color")
	if err != nil {
		t.Fatalf("empty session should still exit 0, got: %v\n%s", err, out)
	}
	if !strings.Contains(out, "warning: no assistant turns with usage") {
		t.Errorf("expected a no-usage warning for an empty file:\n%s", out)
	}
}

// TestSessionWithUsageEmitsNoEmptyWarning keeps the new diagnostic honest: a
// normal session must not trigger it.
func TestSessionWithUsageEmitsNoEmptyWarning(t *testing.T) {
	sess := writeSession(t)
	out, err := runCmd(t, sess, "--no-color")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if strings.Contains(out, "no assistant turns with usage") {
		t.Errorf("a session with usage must not warn about missing usage:\n%s", out)
	}
}

// --- fix: the allocation_v1 emission gate validated a handcrafted document ---
//
// internal/schema's TestSchema_EmittedDocumentsValidate checks a literal map it
// builds itself, so it cannot see the encoder: adding an undeclared field to
// parser.Allocation (verified: `Probe bool `json:"probe"“) made `ctxprof --json`
// emit a schema-invalid top-level key while that test still PASSED. This gate
// decodes the document the real CLI emits and compares its keys with the schema
// bytes the binary embeds.
func TestJSONOutputValidatesAgainstEmbeddedSchema(t *testing.T) {
	var schemaDoc struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(schema.AllocationV1, &schemaDoc); err != nil {
		t.Fatalf("decode embedded schema: %v", err)
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "schema.jsonl")
	lines := []string{
		`{"sessionId":"schema","message":{"role":"user","content":[{"type":"tool_use","id":"tu_1","name":"Read","input":{"file_path":"/tmp/a.go"}}]}}`,
		`{"sessionId":"schema","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":[{"type":"text","text":"package main"}]}]}}`,
		`{"sessionId":"schema","message":{"role":"assistant","usage":{"input_tokens":900,"output_tokens":100,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"text","text":"done"}]}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write session: %v", err)
	}

	// --cut-candidates included: that is the additive field with its own $def, and
	// the shape the v0.3 schema bug broke.
	out, err := runCmd(t, p, "--json", "--cut-candidates", "3")
	if err != nil {
		t.Fatalf("--json run: %v\n%s", err, out)
	}
	var emitted map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &emitted); err != nil {
		t.Fatalf("decode emitted document: %v\n%s", err, out)
	}

	for k := range emitted {
		if _, ok := schemaDoc.Properties[k]; !ok {
			t.Errorf("emitted top-level key %q is not declared in allocation_v1.json (additionalProperties:false rejects it)", k)
		}
	}
	for _, r := range schemaDoc.Required {
		if _, ok := emitted[r]; !ok {
			t.Errorf("required key %q missing from the emitted document", r)
		}
	}

	// The nested shapes the encoder produces must also stay inside the schema.
	var buckets map[string]struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(emitted["buckets"], &buckets); err != nil {
		t.Fatalf("decode buckets: %v", err)
	}
	sixBuckets := map[string]bool{"system": true, "skill": true, "mcp": true, "file": true, "reasoning": true, "output": true}
	for name := range buckets {
		if !sixBuckets[name] {
			t.Errorf("emitted bucket %q is not one of the six declared buckets", name)
		}
	}
	for name, bd := range buckets {
		for _, it := range bd.Items {
			for k := range it {
				if k != "name" && k != "tokens" && k != "source_ref" {
					t.Errorf("bucket %q item key %q is not declared by $defs/item", name, k)
				}
			}
		}
	}

	var cuts []map[string]json.RawMessage
	if err := json.Unmarshal(emitted["cut_candidates"], &cuts); err != nil {
		t.Fatalf("decode cut_candidates: %v", err)
	}
	if len(cuts) == 0 {
		t.Fatal("fixture has a named Read item, so --cut-candidates must emit at least one entry")
	}
	for _, c := range cuts {
		if len(c) != 4 {
			t.Errorf("cut_candidate carries %d keys, want the 4 declared by $defs/cutCandidate: %v", len(c), c)
		}
		for _, k := range []string{"bucket", "name", "tokens", "window_share"} {
			if _, ok := c[k]; !ok {
				t.Errorf("cut_candidate missing declared key %q", k)
			}
		}
	}
}
