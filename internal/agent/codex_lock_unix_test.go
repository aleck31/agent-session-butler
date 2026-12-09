//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A session is locked while a process holds its writer-lock flock; a file left
// behind with no holder is not a lock.
func TestCodexSessionIsLockedWhileItsWriterLockIsHeld(t *testing.T) {
	home := codexSandbox(t)
	newCodexDB(t, home, 5, []codexRow{
		{id: "live", cwd: "/x", title: "t", source: `"cli"`, updatedMs: 2},
		{id: "stale", cwd: "/x", title: "t", source: `"cli"`, updatedMs: 1},
	})
	dir := filepath.Join(home, "thread-writer-locks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"live", "stale"} {
		if err := os.WriteFile(filepath.Join(dir, id+".lock"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(filepath.Join(dir, "live.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, s := range (CodexAgent{}).Scan() {
		got[s.ID] = s.Locked
	}
	if !got["live"] || got["stale"] {
		t.Errorf("locked: got %v, want live only", got)
	}
}
