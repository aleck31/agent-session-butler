package agent

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func checkModel(t *testing.T, s Session, model string, subagents int) {
	t.Helper()
	if s.Model != model {
		t.Errorf("model = %q, want %q", s.Model, model)
	}
	switch {
	case subagents < 0 && s.Subagents != nil:
		t.Errorf("subagents = %d for a store that records none; want it absent", *s.Subagents)
	case subagents >= 0 && (s.Subagents == nil || *s.Subagents != subagents):
		t.Errorf("subagents = %v, want %d", s.Subagents, subagents)
	}
}

// The model is the last reply's, not that of an error row Claude Code wrote itself. Only the
// session's own subagent transcripts count: not their metadata, nor a link to another session's.
func TestClaudeModelAndSubagents(t *testing.T) {
	sandboxHome(t)
	path := writeClaudeSession(t, "-p", "s",
		`{"type":"user","cwd":"/p","sessionId":"s","message":{"content":"hi"}}`,
		`{"type":"assistant","message":{"id":"1","model":"old","content":[]}}`,
		`{"type":"assistant","message":{"id":"2","model":"new","content":[]}}`,
		`{"type":"assistant","message":{"id":"3","model":"<synthetic>","content":[]}}`)
	checkModel(t, ClaudeCodeAgent{}.Enrich(ClaudeCodeAgent{}.Scan()[0]), "new", 0)

	dir := filepath.Join(claudeSidecar(path), "subagents")
	if err := os.MkdirAll(filepath.Join(dir, "model-calls"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"agent-a.jsonl", "agent-b.jsonl", "agent-a.meta.json", "model-calls/calls.jsonl"} {
		writeFile(t, filepath.Join(dir, f), "{}")
	}
	_ = os.Symlink(filepath.Join(dir, "agent-a.jsonl"), filepath.Join(dir, "agent-c.jsonl"))
	checkModel(t, ClaudeCodeAgent{}.Scan()[0], "", 2)
}

func TestKiroModels(t *testing.T) {
	sandboxHome(t)
	writeKiroBundle(t, "k", map[string]any{"cwd": "/p", "title": "t", "session_state": map[string]any{
		"rts_model_state": map[string]any{"model_info": map[string]any{"model_id": "v2-model"}}}}, nil)
	checkModel(t, KiroAgent{}.Enrich(KiroAgent{}.Scan()[0]), "v2-model", -1)

	_, _, v1 := kiroV1Count([]byte(`{"history":[{"request_metadata":{"model_id":"a"}},{"request_metadata":{"model_id":"b"}},{"request_metadata":null}]}`))
	if v1 != "b" {
		t.Errorf("v1 model = %q, want the last reply's", v1)
	}

	home := v3Sandbox(t)
	dir := writeV3(t, home, "h", "sess_x", "/p", "t")
	writeFile(t, filepath.Join(dir, "session.json"), `{"id":"sess_x","workspacePaths":["/p"],"modelId":"v3-model"}`)
	s, _ := (KiroAgent{}).parseV3(dir)
	checkModel(t, s, "v3-model", -1)
}

// An index from before Codex recorded either still lists its sessions.
func TestCodexModelAndSubagents(t *testing.T) {
	home := codexSandbox(t)
	path := newCodexDB(t, home, 5, []codexRow{{id: "p", cwd: "/x", title: "t", source: "cli", updatedMs: 2}, {id: "c", cwd: "/x", title: "t", source: "cli", updatedMs: 1}})
	byID := func() map[string]Session {
		out := map[string]Session{}
		for _, s := range (CodexAgent{}).Scan() {
			out[s.ID] = s
		}
		if len(out) != 2 {
			t.Fatalf("listed %d sessions, want 2", len(out))
		}
		return out
	}
	checkModel(t, byID()["p"], "", -1)

	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{`ALTER TABLE threads ADD COLUMN model TEXT`, `UPDATE threads SET model = 'gpt' WHERE id = 'p'`,
		`CREATE TABLE thread_spawn_edges (parent_thread_id TEXT, child_thread_id TEXT, status TEXT)`,
		`INSERT INTO thread_spawn_edges VALUES ('p', 'c', 'closed')`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	got := byID()
	checkModel(t, got["p"], "gpt", 1)
	checkModel(t, got["c"], "", 0)
}
