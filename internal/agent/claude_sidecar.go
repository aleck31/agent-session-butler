package agent

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// claudeSidecar is the directory Claude keeps beside a transcript, <id>/ next to <id>.jsonl, for
// its subagents' transcripts and the tool outputs too large to inline. It may not exist.
func claudeSidecar(transcript string) string {
	return strings.TrimSuffix(transcript, ".jsonl")
}

// claudeSubagents counts the subagent transcripts in the sidecar. A link is another session's.
func claudeSubagents(transcript string) int {
	entries, _ := os.ReadDir(filepath.Join(claudeSidecar(transcript), "subagents"))
	n := 0
	for _, e := range entries {
		if e.Type().IsRegular() && filepath.Ext(e.Name()) == ".jsonl" {
			n++
		}
	}
	return n
}

// claudeRecords are what Claude keeps under ~/.claude by session id alone: the session's
// environment, the versions of files it edited, and its debug log. Any may be missing. None for a
// name that is not a session id, which would otherwise pick a path of its own.
func claudeRecords(transcript string) []string {
	id := filepath.Base(claudeSidecar(transcript))
	if len(id) != 36 || uuid.Validate(id) != nil {
		return nil
	}
	root := filepath.Dir(claudeProjectsRoot())
	return []string{
		filepath.Join(root, "session-env", id),
		filepath.Join(root, "file-history", id),
		filepath.Join(root, "debug", id+".txt"),
	}
}

// claudeSharedID reports whether another project dir holds a transcript of the same id, as a
// copied project dir does; the two then share one set of records.
func claudeSharedID(transcript string) bool {
	same, _ := filepath.Glob(filepath.Join(claudeProjectsRoot(), "*", filepath.Base(transcript)))
	return len(same) > 1
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// treeSize sums the regular files under root, 0 if it does not exist.
func treeSize(root string) int64 {
	var n int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if info, e := d.Info(); e == nil && info.Mode().IsRegular() {
			n += info.Size()
		}
		return nil
	})
	return n
}

// claudeSidecarPaths rewrites the paths a transcript records into its sidecar, absolute or from ~,
// to the new dir and id. They are matched in the raw line, so as JSON escapes them.
func claudeSidecarPaths(from, to string) *strings.Replacer {
	inJSON := func(dir string) string {
		b, _ := json.Marshal(dir + string(filepath.Separator)) // a string always marshals
		return string(b[1 : len(b)-1])
	}
	pairs := []string{inJSON(from), inJSON(to)}
	if home, err := os.UserHomeDir(); err == nil {
		short := func(dir string) string { return inJSON("~" + strings.TrimPrefix(dir, home)) }
		pairs = append(pairs, short(from), short(to))
	}
	return strings.NewReplacer(pairs...)
}

// claudeLinkTarget is where a link at path, inside a sidecar, should point once that is dst. srcs
// are the sidecar's names, as given and with links resolved: a link may use either.
func claudeLinkTarget(path, dst string, srcs ...string) (string, error) {
	target, err := os.Readlink(path)
	if err != nil {
		return "", err
	}
	abs := target
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(filepath.Dir(path), target)
	}
	for _, src := range srcs {
		if rel, err := filepath.Rel(src, abs); err == nil && filepath.IsLocal(rel) {
			return filepath.Join(dst, rel), nil
		}
	}
	return abs, nil
}

// claudeCopySidecar copies the sidecar src to dst, rewriting the transcripts in it as the main one
// is. dst appears only once complete, and links stay links: Claude links a subagent transcript
// that belongs to another session.
func claudeCopySidecar(src, dst string, rewrite func(src, dst string) error) error {
	given := src
	src, err := filepath.EvalSymlinks(src) // the walk would not enter a sidecar that is a link itself
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".asbutler-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp) // nothing left to remove once the rename has consumed it
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out := filepath.Join(tmp, rel)
		switch {
		case rel == ".":
			return os.Chmod(tmp, info.Mode().Perm()|0o700)
		case d.IsDir():
			return os.Mkdir(out, info.Mode().Perm()|0o700)
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := claudeLinkTarget(path, dst, given, src)
			if err != nil {
				return err
			}
			return os.Symlink(target, out)
		case !info.Mode().IsRegular():
			return fmt.Errorf("%s is not a regular file", path)
		case filepath.Ext(path) == ".jsonl" && info.Size() > 0:
			return rewrite(path, out)
		}
		return copyFile(path, out, info.Mode().Perm())
	})
	if err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// claudeMemoryNote says when moving s took the last session out of a project dir that still holds Claude's
// memory for it: memory belongs to the directory, so it stays, and nothing lists that dir any more.
func claudeMemoryNote(s Session, src string) string {
	dir := filepath.Dir(src)
	left, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil || len(left) > 0 {
		return ""
	}
	memory := filepath.Join(dir, "memory")
	if files, err := os.ReadDir(memory); err != nil || len(files) == 0 {
		return ""
	}
	return "Claude's memory for " + s.Cwd + " stays in " + memory + ", which has no sessions left"
}
