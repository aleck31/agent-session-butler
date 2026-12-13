package agent

import (
	"path/filepath"
	"strings"
	"testing"
)

// Each case issues two calls before either result arrives; each result must land on
// its own call. Outputs differ in length, so a result on the wrong call shows up too.
var wantOutputs = map[string]int{"first": len("out-1"), "second": len("output-two")}

func outputsByName(t *testing.T, turns []Turn) map[string]int {
	t.Helper()
	got := map[string]int{}
	for _, turn := range turns {
		for _, m := range turn.Messages {
			for _, c := range m.Tools {
				got[c.Name] = c.OutputBytes
			}
		}
	}
	return got
}

func assertPaired(t *testing.T, turns []Turn, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("transcript: %v", err)
	}
	got := outputsByName(t, turns)
	for name, want := range wantOutputs {
		if got[name] != want {
			t.Errorf("%s: outputBytes %d, want %d (all: %v)", name, got[name], want, got)
		}
	}
}

func TestClaudeTranscriptPairsSeveralCallsInOneRow(t *testing.T) {
	sandboxHome(t)
	writeClaudeSession(t, claudeEncodeCwd("/p"), "s1",
		userLine("s1", "/p", "go"),
		`{"type":"assistant","sessionId":"s1","cwd":"/p","message":{"content":[`+
			`{"type":"tool_use","id":"a","name":"first","input":{}},{"type":"tool_use","id":"b","name":"second","input":{}}]}}`,
		`{"type":"user","sessionId":"s1","cwd":"/p","message":{"content":[`+
			`{"type":"tool_result","tool_use_id":"a","content":"out-1"},{"type":"tool_result","tool_use_id":"b","content":"output-two"}]}}`)
	s := (ClaudeCodeAgent{}).Scan()[0]
	turns, err := (ClaudeCodeAgent{}).Transcript(s, TranscriptOptions{})
	assertPaired(t, turns, err)
}

func TestCodexTranscriptPairsSeveralCalls(t *testing.T) {
	home := codexSandbox(t)
	body := strings.Join([]string{
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"go"}]}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"first","call_id":"a","arguments":"{}"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"second","call_id":"b","arguments":"{}"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"a","output":"out-1"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"b","output":"output-two"}}`,
	}, "\n") + "\n"
	newCodexDB(t, home, 5, []codexRow{{id: "s1", cwd: "/p", title: "t", source: `"cli"`, updatedMs: 1,
		rollout: rolloutPath(home, "26", "s1"), body: body}})
	turns, err := (CodexAgent{}).Transcript((CodexAgent{}).Scan()[0], TranscriptOptions{})
	assertPaired(t, turns, err)
}

func TestKiroTranscriptPairsSeveralCalls(t *testing.T) {
	sandboxHome(t)
	events := strings.Join([]string{
		`{"kind":"Prompt","data":{"content":[{"kind":"text","data":"go"}]}}`,
		`{"kind":"AssistantMessage","data":{"content":[` +
			`{"kind":"toolUse","data":{"toolUseId":"a","name":"first","input":{}}},` +
			`{"kind":"toolUse","data":{"toolUseId":"b","name":"second","input":{}}}]}}`,
		`{"kind":"ToolResults","data":{"content":[` +
			`{"kind":"toolResult","data":{"toolUseId":"a","content":[{"kind":"text","data":"out-1"}]}},` +
			`{"kind":"toolResult","data":{"toolUseId":"b","content":[{"kind":"text","data":"output-two"}]}}]}}`,
	}, "\n") + "\n"
	writeKiroBundle(t, "s1", map[string]any{"cwd": "/p", "title": "t"}, map[string]string{".jsonl": events})
	turns, err := (KiroAgent{}).Transcript((KiroAgent{}).Scan()[0], TranscriptOptions{})
	assertPaired(t, turns, err)
}

// In v1 an entry's user side carries the results of the previous entry's calls, while
// its assistant side makes new ones; the results belong to the earlier calls.
func TestKiroV1TranscriptPairsResultsWithTheEarlierCall(t *testing.T) {
	home := t.TempDir()
	call := func(id, name string) any {
		return map[string]any{"ToolUse": map[string]any{"tool_uses": []any{map[string]any{"id": id, "name": name, "args": map[string]any{}}}}}
	}
	results := func(id, body string) map[string]any {
		return map[string]any{"ToolUseResults": map[string]any{"tool_use_results": []any{
			map[string]any{"tool_use_id": id, "content": []any{map[string]any{"Text": body}}}}}}
	}
	newKiroDB(t, home, map[string]kiroV1Row{"s1": {Cwd: "/p", UpdatedMs: 1, History: []any{
		v1Prompt("go"),
		map[string]any{"user": map[string]any{"content": map[string]any{}}, "assistant": call("a", "first")},
		map[string]any{"user": map[string]any{"content": results("a", "out-1")}, "assistant": call("b", "second")},
		map[string]any{"user": map[string]any{"content": results("b", "output-two")}, "assistant": map[string]any{}},
	}}})
	turns, err := (KiroAgent{}).Transcript((KiroAgent{}).Scan()[0], TranscriptOptions{})
	assertPaired(t, turns, err)
}

func TestHermesTranscriptPairsResultsByCallID(t *testing.T) {
	home := hermesSandbox(t)
	dbPath := filepath.Join(home, "state.db")
	newHermesDB(t, dbPath, []hermesRow{{id: "s1", source: "cli", cwd: "/p", startedAt: 1, contents: []string{"go", ""}}}, nil)
	execHermes(t, dbPath, `UPDATE messages SET tool_calls = '[{"id":"a","function":{"name":"first","arguments":"{}"}},`+
		`{"id":"b","function":{"name":"second","arguments":"{}"}}]' WHERE session_id='s1' AND role='assistant'`)
	execHermes(t, dbPath, `INSERT INTO messages (session_id, role, content, tool_call_id) VALUES ('s1','tool','out-1','a'), ('s1','tool','output-two','b')`)
	turns, err := (HermesAgent{}).Transcript((HermesAgent{}).Scan()[0], TranscriptOptions{})
	assertPaired(t, turns, err)
}

// Outputs that are not plain strings: Codex's content-part arrays, Kiro v2's json and
// image items, Kiro v1's Json items and cancelled calls. Each must reach its call.
func TestCodexTranscriptReadsContentPartOutputs(t *testing.T) {
	home := codexSandbox(t)
	body := strings.Join([]string{
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"go"}]}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call","name":"shot","call_id":"a","input":"{}"}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"a","output":[` +
			`{"type":"input_text","text":"caption"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}}`,
	}, "\n") + "\n"
	newCodexDB(t, home, 5, []codexRow{{id: "s1", cwd: "/p", title: "t", source: `"cli"`, updatedMs: 1,
		rollout: rolloutPath(home, "26", "s1"), body: body}})
	turns, err := (CodexAgent{}).Transcript((CodexAgent{}).Scan()[0], TranscriptOptions{Bodies: true})
	if err != nil {
		t.Fatal(err)
	}
	if out := turns[0].Messages[len(turns[0].Messages)-1].Tools[0].Output; !strings.Contains(out, "caption") || !strings.Contains(out, "[image]") || strings.Contains(out, "base64") {
		t.Errorf("output %q: want the text and an [image] note, never the bytes", out)
	}
}

func TestKiroTranscriptReadsJSONAndImageResults(t *testing.T) {
	sandboxHome(t)
	events := strings.Join([]string{
		`{"kind":"Prompt","data":{"content":[{"kind":"text","data":"go"}]}}`,
		`{"kind":"AssistantMessage","data":{"content":[{"kind":"toolUse","data":{"toolUseId":"a","name":"search","input":{}}}]}}`,
		`{"kind":"ToolResults","data":{"content":[{"kind":"toolResult","data":{"toolUseId":"a","content":[` +
			`{"kind":"json","data":{"hits":3}},{"kind":"image","data":{"format":"png","source":{"kind":"bytes","data":[137,80]}}}]}}]}}`,
	}, "\n") + "\n"
	writeKiroBundle(t, "s1", map[string]any{"cwd": "/p", "title": "t"}, map[string]string{".jsonl": events})
	turns, err := (KiroAgent{}).Transcript((KiroAgent{}).Scan()[0], TranscriptOptions{Bodies: true})
	if err != nil {
		t.Fatal(err)
	}
	if out := turns[0].Messages[1].Tools[0].Output; !strings.Contains(out, `"hits":3`) || !strings.Contains(out, "[image]") || strings.Contains(out, "137") {
		t.Errorf("output %q: want the json and an [image] note, never the bytes", out)
	}
}

func TestKiroV1TranscriptReadsJSONAndCancelledResults(t *testing.T) {
	home := t.TempDir()
	call := func(id, name string) any {
		return map[string]any{"ToolUse": map[string]any{"tool_uses": []any{map[string]any{"id": id, "name": name, "args": map[string]any{}}}}}
	}
	newKiroDB(t, home, map[string]kiroV1Row{"s1": {Cwd: "/p", UpdatedMs: 1, History: []any{
		v1Prompt("go"),
		map[string]any{"user": map[string]any{"content": map[string]any{}}, "assistant": call("a", "first")},
		map[string]any{"user": map[string]any{"content": map[string]any{"ToolUseResults": map[string]any{"tool_use_results": []any{
			map[string]any{"tool_use_id": "a", "content": []any{map[string]any{"Json": map[string]any{"hits": 3}}}}}}}},
			"assistant": call("b", "second")},
		map[string]any{"user": map[string]any{"content": map[string]any{"CancelledToolUses": map[string]any{"tool_use_results": []any{
			map[string]any{"tool_use_id": "b", "content": []any{map[string]any{"Text": "cancelled by the user"}}}}}}},
			"assistant": map[string]any{}},
	}}})
	turns, err := (KiroAgent{}).Transcript((KiroAgent{}).Scan()[0], TranscriptOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := outputsByName(t, turns)
	if got["first"] == 0 || got["second"] != len("cancelled by the user") {
		t.Errorf("outputBytes %v: want the Json result on first and the cancellation on second", got)
	}
}
