package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// sandboxHome points os.UserHomeDir() at a temp dir so tests never touch the
// real ~/.claude or ~/.kiro (ADR-0003 D5).
func sandboxHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)        // unix
	t.Setenv("USERPROFILE", home) // windows
	return home
}

// writeClaudeSession creates ~/.claude/projects/<dirName>/<file>.jsonl with the
// given raw lines. dirName is passed literally so a test can force two distinct
// cwds into one encoded directory.
func writeClaudeSession(t *testing.T, dirName, file string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(claudeProjectsRoot(), dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, file+".jsonl")
	body := ""
	for _, l := range lines {
		body += l + "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func userLine(sessionID, cwd, text string) string {
	b, _ := json.Marshal(map[string]any{
		"type": "user", "sessionId": sessionID, "cwd": cwd,
		"timestamp": "2026-09-08T10:00:00Z", // real rows always carry one
		"message":   map[string]any{"content": text},
	})
	return string(b)
}

func assistantLine(sessionID, cwd, text string) string {
	b, _ := json.Marshal(map[string]any{
		"type": "assistant", "sessionId": sessionID, "cwd": cwd,
		"timestamp": "2026-09-08T10:00:01Z",
		"message":   map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}},
	})
	return string(b)
}

// ADR-0001 D1: the encoded project-dir name is lossy — /a/b-c and /a/b/c both
// encode to "-a-b-c". cwd MUST come from the file contents, so two sessions
// sharing one encoded directory still report their own distinct cwd.
func TestClaudeScanReadsCwdFromContentsNotDirName(t *testing.T) {
	sandboxHome(t)
	// Both of these encode to the same directory name.
	cwdA := "/home/u/ideas/agent-session-butler"
	cwdB := "/home/u/ideas/agent/session/butler"
	encoded := claudeEncodeCwd(cwdA)
	if claudeEncodeCwd(cwdB) != encoded {
		t.Fatalf("premise broken: %q and %q no longer collide", cwdA, cwdB)
	}

	writeClaudeSession(t, encoded, "aaa", userLine("aaa", cwdA, "hi from A"))
	writeClaudeSession(t, encoded, "bbb", userLine("bbb", cwdB, "hi from B"))

	got := ClaudeCodeAgent{}.Scan()
	if len(got) != 2 {
		t.Fatalf("scan: got %d sessions, want 2", len(got))
	}
	byID := map[string]string{}
	for _, s := range got {
		byID[s.ID] = s.Cwd
	}
	if byID["aaa"] != cwdA {
		t.Errorf("session aaa cwd: got %q, want %q", byID["aaa"], cwdA)
	}
	if byID["bbb"] != cwdB {
		t.Errorf("session bbb cwd: got %q, want %q", byID["bbb"], cwdB)
	}
}

// ADR-0001 D2: files with only ai-title/agent-name rows are sidecars, not
// sessions — they have no cwd and no messages, and must not be listed.
func TestClaudeScanSkipsMetadataOnlyAndEmptyFiles(t *testing.T) {
	sandboxHome(t)
	dir := claudeEncodeCwd("/home/u/proj")

	writeClaudeSession(t, dir, "meta",
		`{"type":"ai-title","aiTitle":"Some title","sessionId":"meta"}`,
		`{"type":"agent-name","agentName":"claude","sessionId":"meta"}`)
	writeClaudeSession(t, dir, "empty")
	writeClaudeSession(t, dir, "real", userLine("real", "/home/u/proj", "actual question"))

	got := ClaudeCodeAgent{}.Scan()
	if len(got) != 1 {
		var ids []string
		for _, s := range got {
			ids = append(ids, s.ID)
		}
		t.Fatalf("scan: got %v, want only the real session", ids)
	}
	if got[0].ID != "real" {
		t.Errorf("scan: got %q, want %q", got[0].ID, "real")
	}
}

// A real conversation with no cwd recorded lands in "(unknown)" rather than
// being dropped — it has messages, so it's a session (ADR-0001 D8).
func TestClaudeConversationWithoutCwdBecomesUnknown(t *testing.T) {
	sandboxHome(t)
	writeClaudeSession(t, "some-dir", "nocwd",
		`{"type":"user","sessionId":"nocwd","message":{"content":"hi"}}`)

	got := ClaudeCodeAgent{}.Scan()
	if len(got) != 1 {
		t.Fatalf("scan: got %d sessions, want 1", len(got))
	}
	if got[0].Cwd != "(unknown)" {
		t.Errorf("cwd: got %q, want %q", got[0].Cwd, "(unknown)")
	}
}

// Non-.jsonl files and subdirectories (memory/, etc.) are not sessions.
func TestClaudeScanIgnoresNonJsonlAndSubdirs(t *testing.T) {
	sandboxHome(t)
	dir := filepath.Join(claudeProjectsRoot(), "proj")
	if err := os.MkdirAll(filepath.Join(dir, "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("# notes"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeClaudeSession(t, "proj", "real", userLine("real", "/x", "q"))

	if got := (ClaudeCodeAgent{}).Scan(); len(got) != 1 {
		t.Fatalf("scan: got %d sessions, want 1", len(got))
	}
}

// Enrich counts user+assistant turns only, and prefers an ai-title over the
// first user message.
func TestClaudeEnrichCountsAndPrefersAITitle(t *testing.T) {
	sandboxHome(t)
	writeClaudeSession(t, "proj", "s1",
		userLine("s1", "/x", "first question"),
		assistantLine("s1", "/x", "an answer"),
		userLine("s1", "/x", "second question"),
		`{"type":"summary","summary":"not a message"}`,
		`{"type":"ai-title","aiTitle":"Chosen Title","sessionId":"s1"}`,
		`not json at all`)

	got := ClaudeCodeAgent{}.Scan()
	if len(got) != 1 {
		t.Fatalf("scan: got %d, want 1", len(got))
	}
	if got[0].MessageCount != nil {
		t.Error("scan must leave MessageCount nil (enriched lazily)")
	}

	e := ClaudeCodeAgent{}.Enrich(got[0])
	if e.MessageCount == nil || *e.MessageCount != 3 {
		t.Errorf("messageCount: got %v, want 3 (2 user + 1 assistant)", e.MessageCount)
	}
	if e.Title != "Chosen Title" {
		t.Errorf("title: got %q, want the ai-title", e.Title)
	}
}

// Claude resolves customTitle || aiTitle, so a session named with its /rename
// must read back as that name and not as the generated summary underneath.
func TestClaudeEnrichPrefersCustomTitleOverAITitle(t *testing.T) {
	sandboxHome(t)
	writeClaudeSession(t, "proj", "s1",
		userLine("s1", "/x", "first question"),
		`{"type":"ai-title","aiTitle":"generated summary","sessionId":"s1"}`,
		`{"type":"custom-title","customTitle":"named with /rename","sessionId":"s1"}`)

	if got := (ClaudeCodeAgent{}).Enrich((ClaudeCodeAgent{}).Scan()[0]).Title; got != "named with /rename" {
		t.Errorf("title: got %q, want the custom-title — Claude shows that one", got)
	}
}

// The real-session symptom behind issue #3, independent of renaming: /rename
// writes only a custom-title row, so reading ai-title alone fell through to the
// first user message and the listing disagreed with Claude's own display.
func TestClaudeEnrichUsesCustomTitleWhenNoAITitleExists(t *testing.T) {
	sandboxHome(t)
	writeClaudeSession(t, "proj", "s1",
		userLine("s1", "/x", "<local-command-caveat>Caveat: the messages below were generated"),
		`{"type":"custom-title","customTitle":"macp/nv1 · x-tec · verify tagged title","sessionId":"s1"}`)

	if got := (ClaudeCodeAgent{}).Enrich((ClaudeCodeAgent{}).Scan()[0]).Title; got != "macp/nv1 · x-tec · verify tagged title" {
		t.Errorf("title: got %q, want the custom-title rather than the first user message", got)
	}
}

// Without an ai-title, the title falls back to the first user message, clamped
// to 60 runes — counted in runes, not bytes, so CJK isn't cut mid-character.
func TestClaudeEnrichTitleFallsBackToFirstUserMessageClampedByRune(t *testing.T) {
	sandboxHome(t)
	long := strings.Repeat("测", 100)
	writeClaudeSession(t, "proj", "s1", userLine("s1", "/x", long))

	e := ClaudeCodeAgent{}.Enrich(ClaudeCodeAgent{}.Scan()[0])
	if n := len([]rune(e.Title)); n != 60 {
		t.Errorf("title length: got %d runes, want 60", n)
	}
	if !strings.HasPrefix(long, e.Title) {
		t.Errorf("title %q is not a prefix of the source text", e.Title)
	}
}

// ADR-0003 D3: relocating a Claude session must do BOTH — place the file in
// newCwd's encoded dir (how Claude finds it) and rewrite the in-file cwd on
// every line (how this tool groups it). Doing only one leaves them disagreeing.
func TestClaudeRelocateMoveRewritesBothDirAndInFileCwd(t *testing.T) {
	sandboxHome(t)
	oldCwd, newCwd := "/home/u/ideas/foo", "/home/u/repos/foo"
	src := writeClaudeSession(t, claudeEncodeCwd(oldCwd), "sid1",
		userLine("sid1", oldCwd, "q"),
		assistantLine("sid1", oldCwd, "a"),
		`{"type":"ai-title","aiTitle":"T","sessionId":"sid1"}`) // no cwd field

	s := ClaudeCodeAgent{}.Scan()[0]
	moved, err := ClaudeCodeAgent{}.Relocate(s, newCwd, false)
	if err != nil {
		t.Fatalf("relocate: %v", err)
	}
	newID := moved.ID
	if newID != "sid1" {
		t.Errorf("move must keep the id: got %q, want %q", newID, "sid1")
	}

	// 1. The file now lives in newCwd's encoded project dir.
	dst := filepath.Join(claudeProjectsRoot(), claudeEncodeCwd(newCwd), "sid1.jsonl")
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("moved file not at %s: %v", dst, err)
	}
	// 2. A move removes the original.
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("move left the source behind at %s", src)
	}
	// 3. Every line that had a cwd now carries newCwd; lines without one are
	//    left alone rather than gaining a spurious field.
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	withCwd := 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) != nil {
			t.Fatalf("rewrote a line into invalid JSON: %s", line)
		}
		c, ok := obj["cwd"]
		if !ok {
			continue
		}
		withCwd++
		if c != newCwd {
			t.Errorf("line cwd: got %q, want %q", c, newCwd)
		}
	}
	if withCwd != 2 {
		t.Errorf("lines carrying cwd: got %d, want 2", withCwd)
	}

	// 4. And the tool now groups it under the new cwd.
	after := ClaudeCodeAgent{}.Scan()
	if len(after) != 1 || after[0].Cwd != newCwd {
		t.Errorf("after move, scan reports %+v — want a single session at %q", after, newCwd)
	}
}

// ADR-0003 D1: copy keeps the original and creates a duplicate under a fresh id.
func TestClaudeRelocateCopyKeepsOriginalAndUsesFreshID(t *testing.T) {
	sandboxHome(t)
	oldCwd, newCwd := "/home/u/ideas/foo", "/home/u/repos/foo"
	src := writeClaudeSession(t, claudeEncodeCwd(oldCwd), "sid1", userLine("sid1", oldCwd, "q"))

	s := ClaudeCodeAgent{}.Scan()[0]
	moved, err := ClaudeCodeAgent{}.Relocate(s, newCwd, true)
	if err != nil {
		t.Fatalf("relocate: %v", err)
	}
	newID := moved.ID
	if newID == "sid1" || newID == "" {
		t.Errorf("copy must use a fresh id, got %q", newID)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("copy removed the original: %v", err)
	}

	after := ClaudeCodeAgent{}.Scan()
	if len(after) != 2 {
		t.Fatalf("after copy: got %d sessions, want 2", len(after))
	}
	// The copy has to be addressable by the id cp reported, which is also its file name.
	ids, want := []string{after[0].ID, after[1].ID}, []string{newID, "sid1"}
	sort.Strings(ids)
	sort.Strings(want)
	if !slices.Equal(ids, want) {
		t.Errorf("ids after copy: got %v, want %v", ids, want)
	}
	cwds := []string{after[0].Cwd, after[1].Cwd}
	sort.Strings(cwds)
	if cwds[0] != oldCwd || cwds[1] != newCwd {
		t.Errorf("cwds after copy: got %v, want [%s %s]", cwds, oldCwd, newCwd)
	}
}

// A failed/empty rewrite must not leave a stub behind, and (for a move) must
// never reach the point of deleting the source.
func TestClaudeRewriteCwdRefusesEmptySource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "empty.jsonl")
	if err := os.WriteFile(src, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "out.jsonl")

	if err := claudeRewriteCwd(src, dst, "/new", "sid", nil); err == nil {
		t.Fatal("expected an error for a source with no lines")
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Error("a failed rewrite left a stub destination file behind")
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("source was disturbed: %v", err)
	}
}

func TestClaudeRelocateWithoutAFileErrors(t *testing.T) {
	sandboxHome(t)
	if _, err := (ClaudeCodeAgent{}).Relocate(Session{ID: "x"}, "/new", false); err == nil {
		t.Error("expected an error relocating a session with no file")
	}
}

func TestClaudeEncodeCwd(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/home/u/proj", "-home-u-proj"},
		{"/home/u/my.proj", "-home-u-my-proj"},
		{"/home/u/a-b", "-home-u-a-b"},
		{"/home/u/t_1 x", "-home-u-t-1-x"}, // every non-alphanumeric, not just / and .
		{`C:\work\repo`, "C--work-repo"},
		{"/a/中", "-a--"},  // one UTF-16 unit
		{"/a/😀", "-a---"}, // a surrogate pair is two
	} {
		if got := claudeEncodeCwd(tc.in); got != tc.want {
			t.Errorf("claudeEncodeCwd(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestClaudeInstalledRequiresProjectsDir(t *testing.T) {
	sandboxHome(t)
	if (ClaudeCodeAgent{}).Installed() {
		t.Error("Installed() is true with no ~/.claude/projects")
	}
	if err := os.MkdirAll(claudeProjectsRoot(), 0o755); err != nil {
		t.Fatal(err)
	}
	if !(ClaudeCodeAgent{}).Installed() {
		t.Error("Installed() is false with ~/.claude/projects present")
	}
}

func TestClaudeDeleteRemovesTheFile(t *testing.T) {
	sandboxHome(t)
	path := writeClaudeSession(t, "proj", "s1", userLine("s1", "/x", "q"))
	s := ClaudeCodeAgent{}.Scan()[0]
	if err := (ClaudeCodeAgent{}).Delete(s); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("file still present after delete")
	}
}

func TestExtractText(t *testing.T) {
	for name, tc := range map[string]struct {
		in   any
		want string
	}{
		"string content": {map[string]any{"content": "plain"}, "plain"},
		"array content":  {map[string]any{"content": []any{map[string]any{"type": "text", "text": "part"}}}, "part"},
		"skips non-text": {map[string]any{"content": []any{
			map[string]any{"type": "thinking", "thinking": "hmm"},
			map[string]any{"type": "text", "text": "visible"},
		}}, "visible"},
		"not an object": {"just a string", ""},
		"no content":    {map[string]any{"role": "user"}, ""},
	} {
		if got := extractText(tc.in); got != tc.want {
			t.Errorf("%s: extractText = %q, want %q", name, got, tc.want)
		}
	}
}

// Claude re-emits the same ai-title row many times and never with a different
// value, so "one title value per file" is its own invariant — rewriting every row
// preserves that rather than leaving a mix the reader would resolve by luck.
func TestClaudeRenameRewritesEveryCustomTitleRow(t *testing.T) {
	sandboxHome(t)
	path := writeClaudeSession(t, "proj", "sid1",
		userLine("sid1", "/proj", "a question"),
		`{"type":"custom-title","customTitle":"named in claude","sessionId":"sid1"}`,
		assistantLine("sid1", "/proj", "an answer"),
		`{"type":"custom-title","customTitle":"named in claude","sessionId":"sid1"}`)

	s := (ClaudeCodeAgent{}).Scan()[0]
	if err := (ClaudeCodeAgent{}).Rename(s, "本项目架构梳理"); err != nil {
		t.Fatalf("rename: %v", err)
	}

	var titles []string
	lines := 0
	forEachLine(path, func(line string) bool {
		lines++
		var o map[string]any
		if json.Unmarshal([]byte(line), &o) == nil && o["type"] == "custom-title" {
			titles = append(titles, o["customTitle"].(string))
		}
		return true
	})
	if len(titles) != 2 || titles[0] != "本项目架构梳理" || titles[1] != "本项目架构梳理" {
		t.Errorf("custom-title rows: got %v, want both rewritten", titles)
	}
	if lines != 4 {
		t.Errorf("line count: got %d, want 4 (no rows added or lost)", lines)
	}
	if got := (ClaudeCodeAgent{}).Enrich((ClaudeCodeAgent{}).Scan()[0]).Title; got != "本项目架构梳理" {
		t.Errorf("enrich still reports %q", got)
	}
}

// The defect this pins (issue #3): Rename wrote ai-title, which Claude outranks
// with customTitle, so on a session named from inside Claude the rename reported
// success while the agent kept showing the old name — and Enrich read back the
// same weak field it had just written, so the tool corroborated its own
// ineffective write. Resolution is asserted the way Claude does it, against the
// bytes on disk, so reading and writing cannot agree on a field Claude ignores.
func TestClaudeRenameReachesTheFieldClaudeActuallyResolves(t *testing.T) {
	sandboxHome(t)
	path := writeClaudeSession(t, "proj", "sid1",
		userLine("sid1", "/proj", "a question"),
		`{"type":"ai-title","aiTitle":"claude's generated summary","sessionId":"sid1"}`,
		`{"type":"custom-title","customTitle":"named with /rename","sessionId":"sid1"}`)

	if err := (ClaudeCodeAgent{}).Rename((ClaudeCodeAgent{}).Scan()[0], "asbutler's name"); err != nil {
		t.Fatalf("rename: %v", err)
	}

	// customTitle || aiTitle — Claude's own order, three resolution sites in 2.1.226.
	var customTitle, aiTitle string
	forEachLine(path, func(line string) bool {
		var o map[string]any
		if json.Unmarshal([]byte(line), &o) != nil {
			return true
		}
		switch o["type"] {
		case "custom-title":
			customTitle, _ = o["customTitle"].(string)
		case "ai-title":
			aiTitle, _ = o["aiTitle"].(string)
		}
		return true
	})
	resolved := customTitle
	if resolved == "" {
		resolved = aiTitle
	}
	if resolved != "asbutler's name" {
		t.Errorf("Claude would resolve %q, want the renamed title — the rename did not reach the winning field", resolved)
	}
	// ai-title is Claude's to own: layering intent on top must not destroy it.
	if aiTitle != "claude's generated summary" {
		t.Errorf("aiTitle: got %q, want the generated summary left intact", aiTitle)
	}
}

// A session nobody has named has no custom-title row at all; one gets added so
// the new title is actually persisted.
func TestClaudeRenameAddsARowWhenNoneExists(t *testing.T) {
	sandboxHome(t)
	path := writeClaudeSession(t, "proj", "sid1", userLine("sid1", "/proj", "a question"))

	s := (ClaudeCodeAgent{}).Scan()[0]
	if err := (ClaudeCodeAgent{}).Rename(s, "手工命名"); err != nil {
		t.Fatalf("rename: %v", err)
	}

	found := ""
	forEachLine(path, func(line string) bool {
		var o map[string]any
		if json.Unmarshal([]byte(line), &o) == nil && o["type"] == "custom-title" {
			found, _ = o["customTitle"].(string)
			if id, _ := o["sessionId"].(string); id != "sid1" {
				t.Errorf("added row has sessionId %q, want sid1", id)
			}
		}
		return true
	})
	if found != "手工命名" {
		t.Errorf("no custom-title row was added (got %q)", found)
	}
	if got := (ClaudeCodeAgent{}).Enrich((ClaudeCodeAgent{}).Scan()[0]).Title; got != "手工命名" {
		t.Errorf("enrich reports %q", got)
	}
}

// A failed rewrite must not destroy the session: the replacement is built beside
// the original and only renamed over it once complete.
func TestClaudeRenameLeavesTheOriginalOnAnEmptyFile(t *testing.T) {
	sandboxHome(t)
	dir := filepath.Join(claudeProjectsRoot(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "empty.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	err := (ClaudeCodeAgent{}).Rename(Session{ID: "empty", FilePaths: []string{path}}, "x")
	if err == nil {
		t.Fatal("expected an error renaming a session with no lines")
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the original file was disturbed: %v", err)
	}
	if _, err := os.Stat(path + ".asbutler-tmp"); !os.IsNotExist(err) {
		t.Error("a temp file was left behind")
	}
}

func TestClaudeRenameWithoutAFileErrors(t *testing.T) {
	sandboxHome(t)
	if err := (ClaudeCodeAgent{}).Rename(Session{ID: "x"}, "t"); err == nil {
		t.Error("expected an error renaming a session with no file")
	}
}

// A repo renamed old → new, with Claude's project dir copied along: both copies belong to the new
// dir, as Claude lists them there — the one that kept running and the one that never ran there.
func TestClaudeRenamedProjectDirFilesUnderTheNewCwd(t *testing.T) {
	sandboxHome(t)
	oldCwd, newCwd := "/home/u/regime-lab", "/home/u/fin-keel"
	writeClaudeSession(t, claudeEncodeCwd(oldCwd), "a", userLine("a", oldCwd, "q"))
	writeClaudeSession(t, claudeEncodeCwd(newCwd), "a", userLine("a", oldCwd, "q"), userLine("a", newCwd, "q2"))
	writeClaudeSession(t, claudeEncodeCwd(newCwd), "b", userLine("b", oldCwd, "q"))

	got := map[string]string{}
	for _, s := range (ClaudeCodeAgent{}).Scan() {
		got[filepath.Base(filepath.Dir(s.CacheKey))+"/"+s.ID] = s.Cwd
	}
	for key, want := range map[string]string{
		claudeEncodeCwd(oldCwd) + "/a": oldCwd,
		claudeEncodeCwd(newCwd) + "/a": newCwd,
		claudeEncodeCwd(newCwd) + "/b": newCwd,
	} {
		if got[key] != want {
			t.Errorf("%s: cwd = %q, want %q", key, got[key], want)
		}
	}
}

// The encoding is lossy, so a move can target the file it reads from; it must rewrite
// in place, not truncate the source and then delete the result.
func TestClaudeRelocateOntoItselfKeepsTheHistory(t *testing.T) {
	sandboxHome(t)
	cwd := "/home/u/proj"
	path := writeClaudeSession(t, claudeEncodeCwd(cwd), "sid1", userLine("sid1", cwd, "q"), assistantLine("sid1", cwd, "a"))
	s := ClaudeCodeAgent{}.Scan()[0]
	for _, target := range []string{cwd, "/home/u_proj"} { // same cwd, and another that encodes alike
		if _, err := (ClaudeCodeAgent{}).Relocate(s, target, false); err != nil {
			t.Fatalf("relocate to %s: %v", target, err)
		}
		data, err := os.ReadFile(path)
		if err != nil || strings.Count(string(data), "\n") != 2 || !strings.Contains(string(data), `"cwd":"`+target+`"`) {
			t.Fatalf("after moving to %s: err %v, file %q", target, err, data)
		}
	}
}

// A move must not overwrite a different session already filed under the target name.
func TestClaudeRelocateRefusesAnExistingTarget(t *testing.T) {
	sandboxHome(t)
	src := writeClaudeSession(t, claudeEncodeCwd("/old"), "sid1", userLine("sid1", "/old", "mine"))
	other := writeClaudeSession(t, claudeEncodeCwd("/new"), "sid1", userLine("sid1", "/new", "theirs"))
	s := ClaudeCodeAgent{}.Scan()[0]
	if s.Cwd != "/old" {
		s = ClaudeCodeAgent{}.Scan()[1]
	}
	if _, err := (ClaudeCodeAgent{}).Relocate(s, "/new", false); err == nil {
		t.Fatal("expected a refusal")
	}
	for p, want := range map[string]string{src: "mine", other: "theirs"} {
		if data, _ := os.ReadFile(p); !strings.Contains(string(data), want) {
			t.Errorf("%s lost its content: %q", p, data)
		}
	}
}

// A session named by a live Claude process's sessions/<pid>.json is locked; a record left
// by a process that has exited is not.
func TestClaudeSessionHeldByARunningClaudeIsLocked(t *testing.T) {
	home := sandboxHome(t)
	writeClaudeSession(t, claudeEncodeCwd("/p"), "live", userLine("live", "/p", "q"))
	writeClaudeSession(t, claudeEncodeCwd("/p"), "gone", userLine("gone", "/p", "q"))
	exited := exec.Command("true")
	if err := exited.Run(); err != nil {
		t.Skip("no `true` to get a dead pid from")
	}
	dir := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for pid, id := range map[int]string{os.Getpid(): "live", exited.Process.Pid: "gone"} {
		rec := fmt.Sprintf(`{"pid":%d,"sessionId":%q}`, pid, id)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.json", pid)), []byte(rec), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range (ClaudeCodeAgent{}).Scan() {
		if want := s.ID == "live"; s.Locked != want {
			t.Errorf("%s: locked = %v, want %v", s.ID, s.Locked, want)
		}
	}
}
