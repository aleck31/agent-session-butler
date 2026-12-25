package agent

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// ClaudeCodeAgent: Claude Code stores sessions as
// ~/.claude/projects/<encoded-cwd>/<uuid>.jsonl. The real cwd lives inside the
// file, so we read it from the contents rather than decoding the directory name
// (which is lossy when the path contains '-', and encoded differently per OS).
type ClaudeCodeAgent struct{}

func (ClaudeCodeAgent) Name() string { return "Claude Code" }

func claudeProjectsRoot() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "projects")
}

func (ClaudeCodeAgent) Installed() bool {
	root := claudeProjectsRoot()
	if root == "" {
		return false
	}
	info, err := os.Stat(root)
	return err == nil && info.IsDir()
}

func (a ClaudeCodeAgent) Scan() []Session {
	root := claudeProjectsRoot()
	projectDirs, err := os.ReadDir(root)
	if err != nil {
		return nil
	}

	live := claudeLiveSessions()
	var out []Session
	for _, d := range projectDirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(root, d.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		// Only .jsonl files directly under the project dir (skip memory/ etc.).
		var inDir []Session
		dirCwd := ""
		for _, f := range files {
			if f.IsDir() || filepath.Ext(f.Name()) != ".jsonl" {
				continue
			}
			if s, ok := a.parse(filepath.Join(dir, f.Name()), d.Name()); ok {
				s.Locked = live[s.ID]
				if claudeEncodeCwd(s.Cwd) == d.Name() {
					dirCwd = s.Cwd
				}
				inDir = append(inDir, s)
			}
		}
		// A file copied in with its project dir (a renamed repo) may never have run here; Claude
		// still lists it under this dir, so it takes the cwd the dir's other files establish.
		for i := range inDir {
			if dirCwd != "" && claudeEncodeCwd(inDir[i].Cwd) != d.Name() {
				inDir[i].Cwd = dirCwd
			}
		}
		out = append(out, inDir...)
	}
	return out
}

// claudeLiveSessions returns the ids of sessions a running Claude holds: each Claude
// process writes ~/.claude/sessions/<pid>.json naming the session it has open.
func claudeLiveSessions() map[string]bool {
	dir := filepath.Join(filepath.Dir(claudeProjectsRoot()), "sessions")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	live := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var rec struct {
			PID       int    `json:"pid"`
			SessionID string `json:"sessionId"`
		}
		// A file outliving a crashed Claude names a dead pid, which unlocks it.
		if json.Unmarshal(data, &rec) == nil && rec.SessionID != "" && rec.PID > 0 && pidAlive(rec.PID) {
			live[rec.SessionID] = true
		}
	}
	return live
}

// parse does a fast scan: read only the file's head to get cwd/sessionId (they
// appear within the first few lines). Title and message count are left
// nil/placeholder and filled in lazily — the full file (often tens of MB) is
// never parsed here.
// parse reads a session's id and cwd. The cwd is the first one recorded unless the file sits in
// another project dir, where Claude files a session by the cwd it runs in: then a later cwd that
// encodes to the dir name wins, which costs a full read only for such files.
func (a ClaudeCodeAgent) parse(path, dirName string) (Session, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return Session{}, false
	}
	fileSize := info.Size() + treeSize(claudeSidecar(path))
	for _, p := range claudeRecords(path) {
		fileSize += treeSize(p)
	}
	subagents := claudeSubagents(path)
	modified := info.ModTime()

	var cwd, sessionID string
	sawAnyLine := false
	sawConversation := false // any user/assistant line — i.e. a real chat
	matched := false         // cwd encodes to dirName

	forEachLineBytes(path, func(line []byte) bool {
		if !completeLine(line) {
			return true // skip a partial line, keep going
		}
		sawAnyLine = true
		if t, _ := topLevelString(line, "type"); t == "user" || t == "assistant" {
			sawConversation = true
		}
		if c, ok := topLevelString(line, "cwd"); ok && !matched {
			if cwd == "" {
				cwd = c
			}
			if claudeEncodeCwd(c) == dirName {
				cwd, matched = c, true
			}
		}
		if sessionID == "" {
			if v, ok := topLevelString(line, "sessionId"); ok {
				sessionID = v
			}
		}
		// cwd only appears on user/assistant rows, so a file that never yields one is read in full
		// and revealed as metadata-only.
		return !sawConversation || !matched || sessionID == ""
	})
	if !sawAnyLine {
		return Session{}, false
	}
	// Skip metadata-only files (only title / agent-name rows, no chat): they have
	// no conversation, no cwd, and 0 messages — not real sessions.
	if !sawConversation {
		return Session{}, false
	}

	stem := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	id := sessionID
	if id == "" {
		id = stem
	}
	if cwd == "" {
		cwd = "(unknown)"
	}
	return Session{
		ID:           id,
		Agent:        a.Name(),
		Cwd:          cwd,
		Title:        stem, // placeholder; real title resolved lazily
		MessageCount: nil,
		FileSize:     fileSize,
		ModifiedAt:   modified,
		Locked:       false, // set by Scan from the live-session records
		CacheKey:     path,
		FilePaths:    []string{path},
		Subagents:    &subagents,
	}, true
}

// primaryFile returns the single .jsonl this session is stored in.
func (ClaudeCodeAgent) primaryFile(s Session) string {
	if len(s.FilePaths) > 0 {
		return s.FilePaths[0]
	}
	return ""
}

// Enrich does one pass over the file: tally user/assistant messages and resolve
// the title (custom-title, else ai-title, else first user message). Fills both
// lazy fields.
//
// custom-title outranks ai-title because that is Claude's own order
// (`customTitle || aiTitle || …`, three separate resolution sites in the 2.1.226
// binary). Reading ai-title alone showed the generated summary for a session the
// user had named with Claude's /rename, so the listing disagreed with the agent.
func (a ClaudeCodeAgent) Enrich(s Session) Session {
	t := tally{thinking: new(int)}
	replies := map[string]bool{} // Claude writes one line per content block, all sharing the reply's id
	var customTitle, aiTitle, firstUserText, model string
	forEachLineBytes(a.primaryFile(s), func(line []byte) bool {
		if !completeLine(line) {
			return true
		}
		switch typ, _ := topLevelString(line, "type"); typ {
		case "custom-title":
			if v, ok := topLevelString(line, "customTitle"); ok {
				customTitle = v
			}
		case "ai-title":
			if v, ok := topLevelString(line, "aiTitle"); ok {
				aiTitle = v
			}
		case "user":
			if !claudeTypedByPerson(line) {
				return true
			}
			t.user++
			// Only the first user line's text is needed, so only it pays for a full decode.
			if firstUserText == "" {
				var obj struct {
					Message any `json:"message"`
				}
				if json.Unmarshal(line, &obj) == nil {
					firstUserText = extractText(obj.Message)
				}
			}
		case "assistant":
			m, ok := fieldStart(line, "message")
			if !ok {
				return true
			}
			// "<synthetic>" marks a row Claude Code wrote itself, such as an API error.
			if v, _ := topLevelString(line[m:], "model"); v != "" && v != "<synthetic>" {
				model = v
			}
			if id, _ := topLevelString(line[m:], "id"); id == "" || !replies[id] {
				replies[id] = id != ""
				t.agent++
			}
			forEachPart(line[m:], func(part []byte) {
				switch k, _ := topLevelString(part, "type"); k {
				case "tool_use":
					t.tools++
				case "thinking":
					t.think()
				}
			}, "content")
		}
		return true
	})

	resolved := customTitle
	if resolved == "" {
		resolved = aiTitle
	}
	if resolved == "" {
		t := strings.TrimSpace(firstUserText)
		if len([]rune(t)) > 60 {
			t = string([]rune(t)[:60])
		}
		resolved = t
	}
	if resolved == "" {
		resolved = strings.TrimSuffix(filepath.Base(a.primaryFile(s)), ".jsonl")
	}
	if resolved == "" {
		resolved = "(untitled)"
	}

	s = t.apply(s)
	s.Title = resolved
	s.Model = model
	return s
}

// claudeTypedByPerson applies the viewer's rule: tool results come back as user lines, and
// slash-command scaffolding is a string starting with "<"; neither is something a person typed.
func claudeTypedByPerson(line []byte) bool {
	m, ok := fieldStart(line, "message")
	if !ok {
		return false
	}
	if text, ok := topLevelString(line[m:], "content"); ok {
		text = strings.TrimSpace(text)
		return text != "" && !strings.HasPrefix(text, "<")
	}
	person := true
	forEachPart(line[m:], func(part []byte) {
		if k, _ := topLevelString(part, "type"); k == "tool_result" {
			person = false
		}
	}, "content")
	return person
}

// Delete removes the session's sidecar and records, then its .jsonl: the transcript is what lists
// the session, so a failure part-way leaves it there to retry. A link is removed, not followed.
func (a ClaudeCodeAgent) Delete(s Session) error {
	if src := a.primaryFile(s); src != "" {
		rest := []string{claudeSidecar(src)}
		if !claudeSharedID(src) {
			rest = append(rest, claudeRecords(src)...)
		}
		for _, p := range rest {
			if err := os.RemoveAll(p); err != nil {
				return fmt.Errorf("failed to delete %s: %w", p, err)
			}
		}
	}
	return deleteFiles(s)
}

// Relocate re-homes a Claude session to newCwd: it writes the .jsonl into
// newCwd's encoded project dir (which is how Claude locates it) AND rewrites the
// cwd field on every line (which is how this tool groups it) so the two agree.
// The sidecar goes with it, and the paths into it that the transcript records.
// Copy uses a fresh uuid and keeps the original; move removes it, last.
// RelocateRefusal: a Claude session's cwd is its directory name and an in-file field, both ours to rewrite.
func (ClaudeCodeAgent) RelocateRefusal(Session) error { return nil }

func (a ClaudeCodeAgent) Relocate(s Session, newCwd string, asCopy bool) (Relocated, error) {
	if err := a.RelocateRefusal(s); err != nil {
		return Relocated{}, err
	}
	src := a.primaryFile(s)
	if src == "" {
		return Relocated{}, errors.New("session has no file")
	}
	enc := claudeEncodeCwd(newCwd)
	if len(enc) > claudeMaxDirName {
		return Relocated{}, fmt.Errorf("%w: %s is too long for Claude's project-dir naming", ErrRelocateUnsupported, newCwd)
	}
	destDir := filepath.Join(claudeProjectsRoot(), enc)
	id := s.ID
	if asCopy {
		id = uuid.NewString()
	}
	dst := filepath.Join(destDir, id+".jsonl")
	// The encoding is lossy, so another cwd can land on this very file: then the move is an
	// in-place rewrite, and removing "the source" afterwards would delete the result.
	inPlace := false
	if info, err := os.Lstat(dst); err == nil {
		srcInfo, serr := os.Lstat(src)
		from, ferr := os.Stat(filepath.Dir(src))
		into, terr := os.Stat(destDir)
		// The dirs too: a hard link elsewhere is the same file but not this path.
		if serr != nil || ferr != nil || terr != nil || !os.SameFile(info, srcInfo) || !os.SameFile(from, into) {
			return Relocated{}, fmt.Errorf("%s already exists", dst)
		}
		inPlace = true
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return Relocated{}, err
	}
	rewrite := func(from, to string) error { return claudeRewriteCwd(from, to, newCwd, id, nil) }
	from, to := claudeSidecar(src), claudeSidecar(dst)
	hasSidecar := !inPlace && isDir(from)
	if hasSidecar {
		if _, err := os.Lstat(to); err == nil {
			return Relocated{}, fmt.Errorf("%s already exists", to)
		}
		paths := claudeSidecarPaths(from, to)
		rewrite = func(from, to string) error { return claudeRewriteCwd(from, to, newCwd, id, paths) }
		if err := claudeCopySidecar(from, to, rewrite); err != nil {
			return Relocated{}, fmt.Errorf("copying %s: %w", from, err)
		}
	}
	undo := func() {
		if hasSidecar {
			_ = os.RemoveAll(to)
		}
	}
	if err := rewrite(src, dst); err != nil {
		undo()
		return Relocated{}, err
	}
	done := Relocated{ID: id, Cwd: newCwd}
	if asCopy || inPlace {
		return done, nil
	}
	if err := os.Remove(src); err != nil {
		_ = os.Remove(dst)
		undo()
		return Relocated{}, fmt.Errorf("nothing was moved, the original could not be removed: %w", err)
	}
	if hasSidecar {
		if err := os.RemoveAll(from); err != nil {
			return Relocated{}, fmt.Errorf("moved to %s, but the old %s could not be removed: %w", newCwd, from, err)
		}
	}
	done.Note = claudeMemoryNote(s, src)
	return done, nil
}

// Rename sets the session's title by rewriting its custom-title rows — the row
// Claude's own /rename writes, and the one it resolves first.
//
// custom-title, not ai-title, for three reasons. Claude resolves
// `customTitle || aiTitle || …`, so a title written to ai-title is outranked and
// the rename silently no-ops on any session that has a custom-title row. ai-title
// is Claude's generated summary, so writing it both misattributes a human
// decision to the model and destroys the summary; custom-title layers intent on
// top and leaves it intact underneath. And it agrees with /rename, so the two
// paths cannot diverge.
//
// Verified against real history: Claude re-emits these rows repeatedly (81
// custom-title rows in one file, up to 700 ai-title rows in another) but never
// with a different value, so "one title value per file" is its invariant and
// rewriting every row preserves it rather than leaving a mix. Caveat worth
// knowing: resuming the session may have Claude append its own title again, at
// which point ours is superseded.
func (a ClaudeCodeAgent) Rename(s Session, title string) error {
	path := a.primaryFile(s)
	if path == "" {
		return errors.New("session has no file")
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return replaceFile(path, info.Mode().Perm(), func(w *bufio.Writer) error {
		wrote := false
		lines := 0
		err := forEachLine(path, func(line string) bool {
			var obj map[string]any
			if json.Unmarshal([]byte(line), &obj) == nil {
				if t, _ := obj["type"].(string); t == "custom-title" {
					obj["customTitle"] = title
					if b, e := json.Marshal(obj); e == nil {
						line = string(b)
						wrote = true
					}
				}
			}
			fmt.Fprintln(w, line)
			lines++
			return true
		})
		if err != nil {
			return fmt.Errorf("reading %s: %w", path, err)
		}
		if lines == 0 {
			return fmt.Errorf("read no lines from %s", path)
		}
		// A session nobody has named has no such row; add one so the title sticks.
		if !wrote {
			row, err := json.Marshal(map[string]any{"type": "custom-title", "customTitle": title, "sessionId": s.ID})
			if err != nil {
				return err
			}
			fmt.Fprintln(w, string(row))
		}
		return nil
	})
}

// claudeRewriteCwd streams src to dst, setting each JSON line's cwd to newCwd and
// applying paths, if given, to the line. Non-JSON lines are otherwise verbatim. dst may be src itself. Errors (and reading
// nothing) return an error so a move never deletes the source after a failed write.
func claudeRewriteCwd(src, dst, newCwd, id string, paths *strings.Replacer) error {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(src); err == nil {
		mode = info.Mode().Perm()
	}
	return replaceFile(dst, mode, func(w *bufio.Writer) error {
		lines := 0
		err := forEachLine(src, func(line string) bool {
			if paths != nil {
				line = paths.Replace(line)
			}
			var obj map[string]any
			if json.Unmarshal([]byte(line), &obj) == nil {
				// sessionId too: Claude files a session as <sessionId>.jsonl, and a copy is a new session.
				_, hasCwd := obj["cwd"]
				_, hasID := obj["sessionId"]
				if hasCwd {
					obj["cwd"] = newCwd
				}
				if hasID {
					obj["sessionId"] = id
				}
				if hasCwd || hasID {
					if b, e := json.Marshal(obj); e == nil {
						line = string(b)
					}
				}
			}
			fmt.Fprintln(w, line)
			lines++
			return true
		})
		if err != nil {
			return fmt.Errorf("reading %s: %w", src, err)
		}
		if lines == 0 {
			return fmt.Errorf("read no lines from %s", src)
		}
		return nil
	})
}

// claudeEncodeCwd maps a working directory to Claude's project dir name: every UTF-16
// code unit that is not an ASCII letter or digit becomes '-' (Claude's JS
// replace(/[^a-zA-Z0-9]/g, '-')), so `_`, spaces and Windows' `C:\` fold too.
func claudeEncodeCwd(cwd string) string {
	var b strings.Builder
	for _, r := range cwd {
		switch {
		case r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r > 0xFFFF: // a surrogate pair in JS: two code units
			b.WriteString("--")
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

// claudeMaxDirName is where Claude stops using the plain encoding and appends a hash
// this tool cannot reproduce; relocating past it would file the session where Claude never looks.
const claudeMaxDirName = 200

// extractText pulls plain text from a `message` field (content may be a string
// or an array of parts).
func extractText(message any) string {
	msg, ok := message.(map[string]any)
	if !ok {
		return ""
	}
	if s, ok := msg["content"].(string); ok {
		return s
	}
	if arr, ok := msg["content"].([]any); ok {
		for _, p := range arr {
			part, ok := p.(map[string]any)
			if ok && part["type"] == "text" {
				if t, ok := part["text"].(string); ok {
					return t
				}
			}
		}
	}
	return ""
}

// Transcript reads Claude Code's .jsonl. A user line carrying only tool results
// is the agent's own loop, not a person typing, so it does not start a new
// turn. Image parts are noted but never inlined — they are base64 PNGs.
func (a ClaudeCodeAgent) Transcript(s Session, opts TranscriptOptions) ([]Turn, error) {
	path := a.primaryFile(s)
	if path == "" {
		return nil, errors.New("session has no conversation file")
	}

	pending := map[string]toolRef{}
	var turns []Message
	var userInput []bool

	forEachLine(path, func(line string) bool {
		var row struct {
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Message   struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			return true
		}
		if row.Type != "user" && row.Type != "assistant" {
			return true
		}

		turn := Message{Role: row.Type}
		if row.Timestamp != "" {
			at := row.Timestamp
			turn.At = &at
		}
		realUser := row.Type == "user"

		// content is either a bare string or an array of typed parts.
		var text string
		if json.Unmarshal(row.Message.Content, &text) == nil {
			turn.Text = strings.TrimSpace(text)
			// Slash-command scaffolding is machinery, not something a person typed.
			if strings.HasPrefix(turn.Text, "<") {
				realUser = false
			}
		} else {
			var parts []struct {
				Type      string          `json:"type"`
				Text      string          `json:"text"`
				Thinking  string          `json:"thinking"`
				ID        string          `json:"id"`
				Name      string          `json:"name"`
				Input     json.RawMessage `json:"input"`
				ToolUseID string          `json:"tool_use_id"`
				Content   json.RawMessage `json:"content"`
			}
			if json.Unmarshal(row.Message.Content, &parts) != nil {
				return true
			}
			for _, p := range parts {
				switch p.Type {
				case "text":
					turn.Text = appendBlock(turn.Text, p.Text)
				case "thinking":
					turn.setThinking(p.Thinking, opts.Bodies)
				case "image":
					turn.Text = appendBlock(turn.Text, "[image]")
				case "tool_use":
					args := string(p.Input)
					call := ToolCall{Name: p.Name, Summary: summariseArgs(args, toolSummaryRunes), ArgsBytes: len(args)}
					if opts.Bodies {
						call.Args = readableBody(args)
					}
					turn.Tools = append(turn.Tools, call)
					pending[p.ID] = toolRef{len(turns), len(turn.Tools) - 1} // turn is appended at len(turns)
				case "tool_result":
					realUser = false
					body := claudeResultText(p.Content)
					if ref, ok := pending[p.ToolUseID]; ok {
						ref.setOutput(turns, body, opts.Bodies)
					}
				}
			}
		}

		turns = append(turns, turn)
		userInput = append(userInput, realUser)
		return true
	})

	ex := groupTurns(turns, func(i int) bool { return userInput[i] })
	return ex, nil
}

// claudeResultText flattens a tool_result's content, which is a string in some
// rows and an array of parts in others.
func claudeResultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "image" {
			b.WriteString("[image]")
			continue
		}
		b.WriteString(p.Text)
	}
	return b.String()
}
