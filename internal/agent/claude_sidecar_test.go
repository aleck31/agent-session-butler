package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A session with subagents and saved tool outputs is a transcript plus <id>/, and the transcript
// points into <id>/ by absolute path: all of it moves, copies, counts and deletes as one session.
func TestClaudeSidecarFollowsItsSession(t *testing.T) {
	const id = "554b6fb8-a0d2-4145-a02d-bd2ce6fbf2d6"
	setup := func(t *testing.T) (root string, s Session) {
		root = filepath.Join(sandboxHome(t), ".claude", "projects")
		old := filepath.Join(root, "-work-old")
		line := func(text string) string {
			return `{"type":"user","cwd":"/work/old","sessionId":"` + id + `","message":{"content":"` + text + `"}}`
		}
		ref := old + "/" + id + "/tool-results/out.txt"
		writeClaudeSession(t, "-work-old", id, line("saved to "+ref), line("see ~/.claude/projects/-work-old/"+id+"/x and /bak/projects/-work-old/"+id+"/x"))
		for name, body := range map[string]string{
			"subagents/agent-a.jsonl": line("read " + ref),
			"tool-results/out.txt":    "output naming " + ref,
			"../memory/MEMORY.md":     "remember",
		} {
			p := filepath.Join(old, id, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root, ClaudeCodeAgent{}.Scan()[0]
	}
	read := func(t *testing.T, p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	for name, asCopy := range map[string]bool{"move": false, "copy": true} {
		t.Run(name, func(t *testing.T) {
			root, s := setup(t)
			moved, err := ClaudeCodeAgent{}.Relocate(s, "/work/new", asCopy)
			if err != nil {
				t.Fatal(err)
			}
			newID := moved.ID
			from, to := filepath.Join(root, "-work-old", id), filepath.Join(root, "-work-new", newID)
			for _, f := range []string{to + ".jsonl", filepath.Join(to, "subagents", "agent-a.jsonl")} {
				got := read(t, f)
				if !strings.Contains(got, to+"/tool-results/out.txt") || strings.Contains(got, from+"/") {
					t.Errorf("%s still points at the old sidecar: %s", f, got)
				}
				if f == to+".jsonl" && (!strings.Contains(got, "see ~/.claude/projects/-work-new/"+newID+"/x") || !strings.Contains(got, "/bak/projects/-work-old/"+id+"/x")) {
					t.Errorf("only paths into the sidecar should change: %s", got)
				}
				if !strings.Contains(got, `"sessionId":"`+newID+`"`) || !strings.Contains(got, `"cwd":"/work/new"`) {
					t.Errorf("%s keeps the old id or cwd: %s", f, got)
				}
			}
			// A tool's output is a record of what it printed, so it is not edited.
			if got := read(t, filepath.Join(to, "tool-results", "out.txt")); got != "output naming "+from+"/tool-results/out.txt" {
				t.Errorf("tool output changed: %s", got)
			}
			if kept := isDir(from); kept != asCopy {
				t.Errorf("old sidecar present = %v, want %v", kept, asCopy)
			}
			left, _ := filepath.Glob(filepath.Join(root, "-work-new", ".*"))
			if len(left) > 0 {
				t.Errorf("staging left behind: %v", left)
			}
			if (moved.Note != "") == asCopy {
				t.Errorf("memory note = %q; want one only once no session is left", moved.Note)
			}
		})
	}

	t.Run("links keep reaching what they reached", func(t *testing.T) {
		root, s := setup(t)
		sub := filepath.Join(root, "-work-old", id, "subagents")
		other := filepath.Join(root, "-work-old", "other", "agent-b.jsonl")
		if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(other, []byte("other"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("..", "..", "other", "agent-b.jsonl"), filepath.Join(sub, "outside.jsonl")); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
		if err := os.Symlink(filepath.Join(sub, "agent-a.jsonl"), filepath.Join(sub, "inside.jsonl")); err != nil {
			t.Fatal(err)
		}
		if _, err := (ClaudeCodeAgent{}).Relocate(s, "/work/new", false); err != nil {
			t.Fatal(err)
		}
		moved := filepath.Join(root, "-work-new", id, "subagents")
		if got := read(t, filepath.Join(moved, "outside.jsonl")); got != "other" {
			t.Errorf("outside link reads %q", got)
		}
		if got, want := read(t, filepath.Join(moved, "inside.jsonl")), read(t, filepath.Join(moved, "agent-a.jsonl")); got != want {
			t.Errorf("inside link reads %q, want %q", got, want)
		}
	})

	t.Run("a link at the target is not the session itself", func(t *testing.T) {
		root, s := setup(t)
		dst := filepath.Join(root, "-work-new", id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(root, "-work-old", id+".jsonl"), dst); err != nil {
			t.Skipf("no hard links here: %v", err)
		}
		if _, err := (ClaudeCodeAgent{}).Relocate(s, "/work/new", false); err == nil {
			t.Error("reported a move that left the original in place")
		}
	})

	t.Run("an existing sidecar at the target is refused, source untouched", func(t *testing.T) {
		root, s := setup(t)
		if err := os.MkdirAll(filepath.Join(root, "-work-new", id, "subagents"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := (ClaudeCodeAgent{}).Relocate(s, "/work/new", false); err == nil {
			t.Fatal("expected a refusal")
		}
		if got := (ClaudeCodeAgent{}).Scan(); len(got) != 1 || got[0].Cwd != "/work/old" || !isDir(filepath.Join(root, "-work-old", id)) {
			t.Errorf("source changed: %+v", got)
		}
	})

	t.Run("size and delete cover it, memory stays", func(t *testing.T) {
		root, s := setup(t)
		dir := filepath.Join(root, "-work-old")
		info, _ := os.Stat(filepath.Join(dir, id+".jsonl"))
		if want := info.Size() + treeSize(filepath.Join(dir, id)); s.FileSize != want || want == info.Size() {
			t.Errorf("size = %d, want %d", s.FileSize, want)
		}
		if err := (ClaudeCodeAgent{}).Delete(s); err != nil {
			t.Fatal(err)
		}
		left, _ := os.ReadDir(dir)
		if len(left) != 1 || left[0].Name() != "memory" {
			t.Errorf("left after delete: %v, want memory only", left)
		}
	})
}
