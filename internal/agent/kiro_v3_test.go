package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// writeV3 lays out one v3 session the way kiro-cli 2.33 does: sessions/<hash>/<id>/{session.json,messages.jsonl}.
func writeV3(t *testing.T, home, hash, id, cwd, title string, rows ...string) string {
	t.Helper()
	dir := filepath.Join(home, ".kiro", "sessions", hash, id)
	if err := os.MkdirAll(filepath.Join(dir, "tool-outputs"), 0o700); err != nil {
		t.Fatal(err)
	}
	meta := `{"schemaVersion":"1.0.0","id":"` + id + `","title":"` + title + `","workspacePaths":["` + cwd + `"]}`
	writeFile(t, filepath.Join(dir, "session.json"), meta)
	writeFile(t, filepath.Join(dir, "messages.jsonl"), strings.Join(rows, "\n")+"\n")
	writeFile(t, filepath.Join(dir, "tool-outputs", "big.txt"), strings.Repeat("x", 1000))
	return dir
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func row(ts, payload string) string {
	return `{"id":"r","timestamp":"` + ts + `","payload":` + payload + `}`
}

var v3Rows = []string{
	row("2026-10-22T03:00:00+00:00", `{"type":"user","content":"list the skills","source":"chat"}`),
	row("2026-10-22T03:00:05+00:00", `{"type":"assistant","content":"Looking."}`),
	row("2026-10-22T03:00:06+00:00", `{"type":"tool_call","toolCallId":"t1","toolName":"execute_bash","args":{"command":"ls"}}`),
	row("2026-10-22T03:00:07+00:00", `{"type":"tool_result","toolCallId":"t1","content":"a\nb\n","success":true}`),
	row("2026-10-22T03:00:08+00:00", `{"type":"assistant","content":"Two skills."}`),
	row("2026-10-22T03:00:09+00:00", `{"type":"turn_end","stopReason":"end_turn"}`),
	row("2026-10-22T03:01:00+00:00", `{"type":"user","content":"thanks","documents":[]}`), // no source: still a person
}

func v3Sandbox(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

// Both id forms, a non-session .index, and the v2 cli/ dir sharing the parent: only the two sessions count.
func TestKiroV3Scan(t *testing.T) {
	home := v3Sandbox(t)
	writeV3(t, home, "b5eb362c6081c907", "cli_bf4c16a8-ed4d-44ef-ba96-44f3104d26f7_Cqt24wzJ", "/p/ai-stack", "derived", v3Rows...)
	writeV3(t, home, "b5eb362c6081c907", "sess_77cf9fdb-1bb6-4e86-a2fb-66cf97d4c675", "/p/ai-stack", "fresh")
	if err := os.MkdirAll(filepath.Join(home, ".kiro", "sessions", "b5eb362c6081c907", ".index"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".kiro", "sessions", "cli"), 0o700); err != nil {
		t.Fatal(err)
	}

	got := map[string]Session{}
	for _, s := range (KiroAgent{}).scanV3() {
		got[s.ID] = s
	}
	if len(got) != 2 {
		t.Fatalf("scanned %d v3 sessions, want 2: %v", len(got), got)
	}
	s := got["cli_bf4c16a8-ed4d-44ef-ba96-44f3104d26f7_Cqt24wzJ"]
	if s.Store != "v3" || s.Cwd != "/p/ai-stack" || s.Title != "derived" {
		t.Errorf("store=%q cwd=%q title=%q", s.Store, s.Cwd, s.Title)
	}
	if s.FileSize < 1000 {
		t.Errorf("size %d leaves out tool-outputs/, which is disk the session occupies", s.FileSize)
	}
	if s.Locked {
		t.Error("locked without a .lock")
	}
}

func TestKiroV3LockFollowsThePid(t *testing.T) {
	home := v3Sandbox(t)
	dir := writeV3(t, home, "h", "sess_x", "/p", "t")
	writeFile(t, filepath.Join(dir, ".lock"), `{"pid":`+strconv.Itoa(os.Getpid())+`,"started_at":"2026-10-22T03:41:38Z"}`)
	if s, _ := (KiroAgent{}).parseV3(dir); !s.Locked {
		t.Error("a live pid in .lock should lock the session")
	}
	writeFile(t, filepath.Join(dir, ".lock"), `{"pid":999999999}`)
	if s, _ := (KiroAgent{}).parseV3(dir); s.Locked {
		t.Error("a dead pid in .lock should not lock the session")
	}
}

// User and assistant rows only; a row still being written is not counted.
func TestKiroV3EnrichCount(t *testing.T) {
	home := v3Sandbox(t)
	rows := append(slices.Clone(v3Rows), `{"id":"r","payload":{"type":"user","content":"still bei`)
	s, _ := (KiroAgent{}).parseV3(writeV3(t, home, "h", "sess_x", "/p", "t", rows...))
	if got := (KiroAgent{}).Enrich(s); got.MessageCount == nil || *got.MessageCount != 4 {
		t.Errorf("count = %v, want 4", got.MessageCount)
	}
}

func TestKiroV3Transcript(t *testing.T) {
	home := v3Sandbox(t)
	s, _ := (KiroAgent{}).parseV3(writeV3(t, home, "h", "sess_x", "/p", "t", v3Rows...))
	turns, err := (KiroAgent{}).Transcript(s, TranscriptOptions{Bodies: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 {
		t.Fatalf("%d turns, want 2", len(turns))
	}
	msgs := turns[0].Messages
	if len(msgs) != 3 || msgs[0].Text != "list the skills" || msgs[0].At == nil {
		t.Fatalf("first turn = %+v", msgs)
	}
	tools := msgs[1].Tools
	if len(tools) != 1 || tools[0].Name != "execute_bash" || tools[0].OutputBytes != 4 || !strings.Contains(tools[0].Output, "a") {
		t.Errorf("tool call not attached with its result: %+v", tools)
	}
}

// Kiro lists v3 titles from .index/index.json and does not notice an edited session.json, so a
// rename that left the index would show only in asbutler.
func TestKiroV3RenameDropsTheIndex(t *testing.T) {
	home := v3Sandbox(t)
	dir := writeV3(t, home, "h", "sess_x", "/p", "old")
	index := filepath.Join(filepath.Dir(dir), ".index", "index.json")
	if err := os.MkdirAll(filepath.Dir(index), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, index, `{"entries":[{"id":"sess_x","title":"old"}]}`)
	s, _ := (KiroAgent{}).parseV3(dir)
	if err := (KiroAgent{}).Rename(s, "new"); err != nil {
		t.Fatal(err)
	}
	if again, _ := (KiroAgent{}).parseV3(dir); again.Title != "new" {
		t.Errorf("title after rename = %q", again.Title)
	}
	if fileExists(index) {
		t.Error("index still holds the old title")
	}
}

// kiro-cli prints "Deleted" even for an id it does not have, so success is judged by the directory.
func TestKiroV3DeleteChecksTheDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake kiro-cli is a shell script")
	}
	home := v3Sandbox(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	args := filepath.Join(home, "args")
	dir := writeV3(t, home, "h", "sess_x", "/p", "t")
	s, _ := (KiroAgent{}).parseV3(dir)

	toolPathOnce.Clear()
	writeExe(t, filepath.Join(bin, "kiro-cli"), "#!/bin/sh\necho \"$@\" > "+args+"\necho 'Deleted chat session'\n")
	if err := (KiroAgent{}).Delete(s); err == nil || !strings.Contains(err.Error(), "still there") {
		t.Errorf("a no-op kiro-cli was taken at its word: %v", err)
	}
	if got, _ := os.ReadFile(args); strings.TrimSpace(string(got)) != "chat --delete-session sess_x --session-source v3" {
		t.Errorf("kiro-cli got %q", got)
	}

	toolPathOnce.Clear()
	writeExe(t, filepath.Join(bin, "kiro-cli"), "#!/bin/sh\nrm -rf "+dir+"\necho 'Deleted chat session'\n")
	if err := (KiroAgent{}).Delete(s); err != nil {
		t.Errorf("delete: %v", err)
	}
}

func TestKiroV3ResumeNeedsNoEngine(t *testing.T) {
	got := (KiroAgent{}).ResumeArgv(Session{ID: "sess_x", Store: kiroStoreV3}, false)
	if !slices.Equal(got, []string{"kiro-cli", "chat", "--resume-id", "sess_x"}) {
		t.Errorf("resume = %v", got)
	}
}

// v3Hash is where Kiro files a session for cwd: the first 16 hex of sha256 of the physical path.
func v3Hash(t *testing.T, cwd string) string {
	t.Helper()
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	sum := sha256.Sum256([]byte(cwd))
	return hex.EncodeToString(sum[:])[:16]
}

func readMeta(t *testing.T, dir string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// A move re-files the directory under the new cwd's hash and records the cwd; both hash dirs'
// indexes go, or Kiro would keep listing the session where it was.
func TestKiroV3Move(t *testing.T) {
	home := v3Sandbox(t)
	newCwd := t.TempDir()
	src := writeV3(t, home, "oldhash", "sess_x", "/old", "t", v3Rows...)
	writeFile(t, filepath.Join(src, "session.json"), `{"id":"sess_x","title":"t","workspacePaths":["/old"],"rootPaths":["/old"]}`)
	for _, h := range []string{"oldhash", v3Hash(t, newCwd)} {
		idx := filepath.Join(home, ".kiro", "sessions", h, ".index")
		if err := os.MkdirAll(idx, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(idx, "index.json"), `{}`)
	}
	s, _ := (KiroAgent{}).parseV3(src)

	r, err := (KiroAgent{}).Relocate(s, newCwd, false)
	if err != nil || r.ID != "sess_x" {
		t.Fatalf("move = %+v, %v", r, err)
	}
	real, _ := filepath.EvalSymlinks(newCwd)
	dst := filepath.Join(home, ".kiro", "sessions", v3Hash(t, newCwd), "sess_x")
	if _, err := os.Stat(src); err == nil {
		t.Error("source directory still there")
	}
	m := readMeta(t, dst)
	for _, k := range []string{"workspacePaths", "rootPaths"} {
		if got := m[k].([]any); len(got) != 1 || got[0] != real {
			t.Errorf("%s = %v, want [%s]", k, got, real)
		}
	}
	for _, h := range []string{"oldhash", v3Hash(t, newCwd)} {
		if fileExists(filepath.Join(home, ".kiro", "sessions", h, ".index", "index.json")) {
			t.Errorf("index of %s survived", h)
		}
	}
	if moved, _ := (KiroAgent{}).parseV3(dst); moved.Cwd != real {
		t.Errorf("rescanned cwd = %q", moved.Cwd)
	}
}

// A copy is a new session: a fresh id in its directory name and its session.json, no lock, the original untouched.
func TestKiroV3Copy(t *testing.T) {
	home := v3Sandbox(t)
	newCwd := t.TempDir()
	src := writeV3(t, home, "oldhash", "cli_bf4c16a8_Cqt", "/old", "t", v3Rows...)
	writeFile(t, filepath.Join(src, ".lock"), `{"pid":1}`)
	s, _ := (KiroAgent{}).parseV3(src)

	r, err := (KiroAgent{}).Relocate(s, newCwd, true)
	id := r.ID
	if err != nil || !strings.HasPrefix(id, "sess_") {
		t.Fatalf("copy = %q, %v", id, err)
	}
	dst := filepath.Join(home, ".kiro", "sessions", v3Hash(t, newCwd), id)
	if m := readMeta(t, dst); m["id"] != id {
		t.Errorf("copy's session.json id = %v, want %s", m["id"], id)
	}
	if fileExists(filepath.Join(dst, ".lock")) {
		t.Error("the copy inherited the original's lock")
	}
	if m := readMeta(t, src); m["id"] != "cli_bf4c16a8_Cqt" || m["workspacePaths"].([]any)[0] != "/old" {
		t.Errorf("original changed: %v", m)
	}
}

// A move or copy that fails part-way leaves the original where it was and nothing else.
func TestKiroFailedRelocateChangesNothing(t *testing.T) {
	tree := func(root string) (files []string) {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, _ error) error {
			if !d.IsDir() {
				files = append(files, p)
			}
			return nil
		})
		return files
	}
	for _, asCopy := range []bool{false, true} {
		home := v3Sandbox(t)
		src := writeV3(t, home, "oldhash", "sess_x", "/old", "t", v3Rows...)
		s, _ := (KiroAgent{}).parseV3(src)
		writeFile(t, filepath.Join(src, "session.json"), "{") // the metadata write is what fails
		before := tree(home)
		if _, err := (KiroAgent{}).Relocate(s, t.TempDir(), asCopy); err == nil {
			t.Fatal("v3: expected an error")
		}
		if after := tree(home); !slices.Equal(before, after) {
			t.Errorf("v3 copy=%v: files went from %v to %v", asCopy, before, after)
		}
	}

	home := sandboxHome(t)
	writeKiroBundle(t, "sid1", map[string]any{"cwd": "/old", "title": "t"}, map[string]string{".jsonl": "{}\n"})
	s := KiroAgent{}.Scan()[0]
	s.FilePaths = append(s.FilePaths, filepath.Join(kiroSessionsDir(), "sid1.gone"))
	before := tree(home)
	if _, err := (KiroAgent{}).Relocate(s, "/new", true); err == nil {
		t.Fatal("v2: expected an error")
	}
	if after := tree(home); !slices.Equal(before, after) {
		t.Errorf("v2: files went from %v to %v", before, after)
	}
}

// Kiro hashes the physical cwd, so a target reached through a symlink is filed under its target.
func TestKiroV3MoveThroughASymlink(t *testing.T) {
	home := v3Sandbox(t)
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	s, _ := (KiroAgent{}).parseV3(writeV3(t, home, "oldhash", "sess_x", "/old", "t"))
	r, err := (KiroAgent{}).Relocate(s, link, false)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(real); r.Cwd != want {
		t.Errorf("reported cwd %q, want the one it was filed under, %q", r.Cwd, want)
	}
	if _, err := os.Stat(filepath.Join(home, ".kiro", "sessions", v3Hash(t, real), "sess_x")); err != nil {
		t.Errorf("not filed under the physical path's hash: %v", err)
	}
}

// A machine that has only ever run the v3 engine has no sessions/cli/ and no v1 database.
func TestKiroInstalledWithOnlyTheV3Store(t *testing.T) {
	home := v3Sandbox(t)
	writeV3(t, home, "h", "sess_x", "/p", "t")
	if !(KiroAgent{}).Installed() {
		t.Error("Kiro not detected from a v3-only store")
	}
}

// Kiro ends a turn by noting cleared steering as an empty user row. It opened a turn of its own, so
// `show --tail 1` came back blank; an image sent without text looks alike but is a real prompt.
func TestKiroV3SteeringMarkIsNotAMessage(t *testing.T) {
	home := v3Sandbox(t)
	mark := row("2026-10-22T03:02:00+00:00", `{"type":"user","content":"","source":"steer","_meta":{"kiro":{"steeringClearedIds":["x"]}}}`)
	dir := writeV3(t, home, "h", "sess_x", "/p", "t",
		row("2026-10-22T03:00:00+00:00", `{"type":"user","content":"go","source":"chat"}`),
		row("2026-10-22T03:00:01+00:00", `{"type":"user","content":"faster","source":"steer"}`),
		row("2026-10-22T03:01:00+00:00", `{"type":"user","content":"","source":"chat","images":["i"]}`),
		row("2026-10-22T03:01:01+00:00", `{"type":"assistant","content":"A cat."}`), mark, mark)
	s, _ := (KiroAgent{}).parseV3(dir)
	checkBreakdown(t, (KiroAgent{}).Enrich(s), want{user: 3, agent: 1, tools: 0, thinking: -1})
	turns, err := (KiroAgent{}).Transcript(s, TranscriptOptions{})
	if err != nil || len(turns) != 3 {
		t.Fatalf("turns = %d, %v; want 3", len(turns), err)
	}
	last := turns[2].Messages
	if len(last) != 2 || last[1].Text != "A cat." {
		t.Errorf("last turn = %+v, want the image prompt and its reply", last)
	}
}

// A session held over ACP leaves no .lock, only a lease; unlocked, a delete took its history from
// under it. A lease left behind must not lock one, even once its pid belongs to something else.
func TestKiroV3LeaseLocksOnlyWhileHeld(t *testing.T) {
	home := v3Sandbox(t)
	leases := filepath.Join(home, ".kiro", "session-leases")
	if err := os.MkdirAll(leases, 0o700); err != nil {
		t.Fatal(err)
	}
	for id, tc := range map[string]struct {
		pid    int
		at     time.Time
		locked bool
	}{
		"sess_held":   {os.Getpid(), time.Now(), true},
		"sess_dead":   {1 << 30, time.Now(), false},
		"sess_reused": {os.Getpid(), time.Now().Add(-24 * time.Hour), false},
	} {
		dir := writeV3(t, home, "h", id, "/p", "t")
		writeFile(t, filepath.Join(leases, id+".lease"), fmt.Sprintf(`{"v":1,"pid":%d,"acquiredAt":%q}`, tc.pid, tc.at.UTC().Format("2006-01-02T15:04:05.000Z")))
		if id == "sess_reused" && runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
			continue // the start time is not looked up there
		}
		if s, _ := (KiroAgent{}).parseV3(dir); s.Locked != tc.locked {
			t.Errorf("%s: locked = %v, want %v", id, s.Locked, tc.locked)
		}
	}
}
