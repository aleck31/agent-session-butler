// Package store aggregates every installed agent's sessions, groups them by
// working directory, caches enrichment by mtime, and handles deletion.
package store

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aleck/agent-session-butler/internal/agent"
)

// Group is a set of sessions sharing a working directory (and, for agents that
// have profiles like Hermes, the same profile — so the same cwd under different
// profiles forms distinct groups).
type Group struct {
	Cwd      string          `json:"cwd"`
	Profile  string          `json:"profile"` // "" for agents without profiles
	Sessions []agent.Session `json:"sessions"`
}

// DisplayName is the cwd's last path component, tagged with the profile when
// present (e.g. "agent-manager <x-tec>").
func (g Group) DisplayName() string {
	name := lastPathComponent(g.Cwd)
	if name == "" {
		name = g.Cwd
	}
	if g.Profile != "" {
		return name + " <" + g.Profile + ">"
	}
	return name
}

func (g Group) TotalSize() int64 {
	var sum int64
	for _, s := range g.Sessions {
		sum += s.FileSize
	}
	return sum
}

func (g Group) LatestModified() time.Time {
	var latest time.Time
	for _, s := range g.Sessions {
		if s.ModifiedAt.After(latest) {
			latest = s.ModifiedAt
		}
	}
	return latest
}

// CwdExists reports whether the working directory still exists on disk. When
// false this is an "orphan" group — the project is gone but its sessions
// linger, making it a prime cleanup candidate.
func (g Group) CwdExists() bool {
	if g.Cwd == "(unknown)" {
		return false
	}
	info, err := os.Stat(g.Cwd)
	return err == nil && info.IsDir()
}

// Store owns the agent registry and the enrichment cache.
type Store struct {
	agents []agent.Agent

	// mutate serialises delete, move and rename: each finds a session, then rewrites or removes
	// what it found, and the web UI's requests run concurrently.
	mutate sync.Mutex

	mu        sync.RWMutex
	cache     map[string]cacheEntry // keyed by CacheKey; see cache.go
	cachePath string                // "" keeps the cache in memory only
	dirty     bool                  // cache differs from what cachePath holds
}

// New builds a store with the default agent registry. Order is cosmetic only
// (a stable tie-breaker).
func New() *Store {
	path := defaultCachePath()
	return &Store{
		cachePath: path,
		agents: []agent.Agent{
			agent.KiroAgent{},
			agent.ClaudeCodeAgent{},
			agent.CodexAgent{},
			agent.HermesAgent{},
		},
		cache: loadCache(path),
	}
}

// InstalledAgents returns the names of agents detected on this machine.
func (s *Store) InstalledAgents() []string {
	var names []string
	for _, a := range s.agents {
		if a.Installed() {
			names = append(names, a.Name())
		}
	}
	return names
}

func (s *Store) agentNamed(name string) agent.Agent {
	for _, a := range s.agents {
		if a.Name() == name {
			return a
		}
	}
	return nil
}

// Scan does a full concurrent re-scan of all installed agents. Unchanged files
// (same mtime) keep their cached enrichment; the cache is pruned to what still
// exists on disk. Returns groups sorted by most recent activity.
func (s *Store) Scan() []Group {
	installed := make([]agent.Agent, 0, len(s.agents))
	for _, a := range s.agents {
		if a.Installed() {
			installed = append(installed, a)
		}
	}

	// Scan each agent concurrently — each reads a distinct directory tree.
	results := make([][]agent.Session, len(installed))
	var wg sync.WaitGroup
	for i, a := range installed {
		wg.Add(1)
		go func(i int, a agent.Agent) {
			defer wg.Done()
			results[i] = a.Scan()
		}(i, a)
	}
	wg.Wait()

	var scanned []agent.Session
	for _, r := range results {
		scanned = append(scanned, r...)
	}

	s.mu.Lock()
	merged := make([]agent.Session, len(scanned))
	live := make(map[string]struct{}, len(scanned))
	for i, sc := range scanned {
		merged[i] = s.mergedLocked(sc)
		live[sc.CacheKey] = struct{}{}
	}
	// Drop cache entries for files that no longer exist.
	for k := range s.cache {
		if _, ok := live[k]; !ok {
			delete(s.cache, k)
			s.dirty = true
		}
	}
	s.mu.Unlock()

	s.setResume(merged)
	return group(merged)
}

// setResume fills each session's resume command, and whether mv/cp would refuse it. It runs on the whole scan, before any --path
// filter, because whether an id is shared across stores depends on rows outside the directory.
func (s *Store) setResume(sessions []agent.Session) {
	stores := map[string]map[string]bool{} // agent + id → stores holding it
	for _, sess := range sessions {
		k := sess.Agent + "\x00" + sess.ID
		if stores[k] == nil {
			stores[k] = map[string]bool{}
		}
		stores[k][sess.Store] = true
	}
	for i, sess := range sessions {
		a := s.agentNamed(sess.Agent)
		if r, ok := a.(agent.Resumer); ok {
			sessions[i].Resume = r.ResumeArgv(sess, len(stores[sess.Agent+"\x00"+sess.ID]) > 1)
		}
		if c, ok := a.(agent.RelocateChecker); ok {
			if err := c.RelocateRefusal(sess); err != nil {
				sessions[i].RelocateBlocked = err.Error()
			}
		}
	}
}

// mergedLocked lays cached enrichment over the fresh scan when the session is
// unchanged; otherwise returns the scan as-is. Caller holds s.mu.
func (s *Store) mergedLocked(scanned agent.Session) agent.Session {
	if hit, ok := s.cache[scanned.CacheKey]; ok && hit.valid(scanned) {
		return hit.apply(scanned)
	}
	return scanned
}

// forgetLocked drops a session whose enrichment an operation has made stale. Caller holds s.mu.
func (s *Store) forgetLocked(key string) {
	if _, ok := s.cache[key]; ok {
		delete(s.cache, key)
		s.dirty = true
		s.saveLocked()
	}
}

// EnrichGroup enriches every not-yet-counted session in a group (message count
// and, for some agents, the title), caching the results by mtime. Returns the
// group with enriched sessions patched in.
func (s *Store) EnrichGroup(g Group) Group {
	var todo []int
	for i, sess := range g.Sessions {
		if sess.MessageCount != nil {
			continue
		}
		s.mu.RLock()
		hit, ok := s.cache[sess.CacheKey]
		s.mu.RUnlock()
		if ok && hit.valid(sess) {
			g.Sessions[i] = hit.apply(sess)
			continue
		}
		todo = append(todo, i)
	}

	// Concurrent because a first visit is bound by reading whole files cold: a 186 MB
	// directory took 3.0s one file at a time. Each worker writes only its own index.
	work := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < min(enrichWorkers, len(todo)); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				s.enrichOne(g.Sessions, i)
			}
		}()
	}
	for _, i := range todo {
		work <- i
	}
	close(work)
	wg.Wait()

	s.mu.Lock()
	s.saveLocked()
	s.mu.Unlock()
	return g
}

// enrichWorkers bounds concurrent file reads during enrichment.
const enrichWorkers = 8

func (s *Store) enrichOne(sessions []agent.Session, i int) {
	sess := sessions[i]
	a := s.agentNamed(sess.Agent)
	if a == nil {
		return
	}
	enriched := a.Enrich(sess)
	sessions[i] = enriched
	if e, ok := entryFor(sess, enriched); ok {
		s.mu.Lock()
		s.cache[enriched.CacheKey] = e
		s.dirty = true
		s.mu.Unlock()
	}
}

// Delete permanently removes a session, delegating to the owning agent (file
// agents remove files; Hermes shells out to its CLI). Refuses locked sessions
// (a live agent owns them). Returns an error message, or nil on success.
func (s *Store) Delete(sess agent.Session) error {
	if sess.Locked {
		return fmt.Errorf("session is in use by a running process")
	}
	a := s.agentNamed(sess.Agent)
	if a == nil {
		return fmt.Errorf("unknown agent %q", sess.Agent)
	}
	if err := a.Delete(sess); err != nil {
		return err
	}
	s.mu.Lock()
	s.forgetLocked(sess.CacheKey)
	s.mu.Unlock()
	return nil
}

// ErrAmbiguousID is returned when an id matches sessions in more than one store
// and the caller did not say which. Kiro copies a v1 session into v2 under the
// same id, so guessing would mean acting on whichever the scan happened to reach
// first — and for a delete, that is the wrong session half the time.
var ErrAmbiguousID = errors.New("id matches more than one session")

// findSession locates a session by id, narrowed by store and cwd when given. An
// empty store or path matches any, but only if exactly one session matches.
func (s *Store) findSession(id, store, path string) (Group, agent.Session, error) {
	hits, groups := s.findAll(id, store, path)
	switch len(hits) {
	case 0:
		switch {
		case store != "" && path != "":
			return Group{}, agent.Session{}, fmt.Errorf("no session with id %q in the %s store under %s", id, store, path)
		case store != "":
			return Group{}, agent.Session{}, fmt.Errorf("no session with id %q in the %s store", id, store)
		case path != "":
			return Group{}, agent.Session{}, fmt.Errorf("no session with id %q under %s", id, path)
		}
		return Group{}, agent.Session{}, fmt.Errorf("no session with id %q", id)
	case 1:
		return groups[0], hits[0], nil
	default:
		return Group{}, agent.Session{}, ambiguous(id, hits)
	}
}

// findAll returns every session matching the id, optionally narrowed by store and
// cwd (which should already be through ExpandPath). Separate from findSession
// because a delete has to see all the matches: for Kiro's v1 store one id can name
// several conversations and its CLI removes them together.
func (s *Store) findAll(id, store, path string) ([]agent.Session, []Group) {
	var hits []agent.Session
	var groups []Group
	for _, g := range s.Scan() {
		for _, sess := range g.Sessions {
			if sess.ID != id {
				continue
			}
			if store != "" && sess.Store != store {
				continue
			}
			if path != "" && !SamePath(sess.Cwd, path) {
				continue
			}
			hits = append(hits, sess)
			groups = append(groups, g)
		}
	}
	return hits, groups
}

// ambiguous explains which narrowing would resolve the collision: a store when
// the matches straddle stores, otherwise a cwd.
func ambiguous(id string, hits []agent.Session) error {
	stores := map[string]bool{}
	var dirs []string
	for _, h := range hits {
		stores[h.Store] = true
		dirs = append(dirs, h.Cwd)
	}
	if len(stores) > 1 {
		var names []string
		for st := range stores {
			names = append(names, st)
		}
		sort.Strings(names)
		return fmt.Errorf("%w: %q is in the %s stores — say which with --store",
			ErrAmbiguousID, id, strings.Join(names, " and "))
	}
	sort.Strings(dirs)
	return fmt.Errorf("%w: %q names %d different conversations%s (%s) — say which with --path",
		ErrAmbiguousID, id, len(hits), inStore(hits[0].Store), strings.Join(dirs, ", "))
}

// inStore names the store for agents that keep several, and nothing for the rest.
func inStore(store string) string {
	if store == "" {
		return ""
	}
	return " in the " + store + " store"
}

// DeleteByID finds a session by its id (via a fresh scan) and deletes it,
// returning what was removed. Used by callers that only have an id (e.g. the HTTP
// layer). When one id names several conversations that the owning agent can only
// delete together, allWithID has to say so — no narrowing can remove just one.
func (s *Store) DeleteByID(id, store, path string, allWithID bool) ([]agent.Session, error) {
	s.mutate.Lock()
	defer s.mutate.Unlock()
	// The guard deliberately ignores path: narrowing by cwd cannot narrow the delete,
	// because the agent removes every session carrying this id. Honouring path here
	// would make one look precise and silently take the others with it.
	wide, _ := s.findAll(id, store, "")
	together := wide
	if !sharedDeleteScope(wide) {
		_, sess, err := s.findSession(id, store, path)
		if err != nil {
			return nil, err
		}
		// A copy in another store keeps wide from being shared, but the store holding
		// sess may still delete its siblings along with it.
		together = deletedWith(sess, wide)
	}
	if len(together) > 1 && !allWithID {
		return nil, errSharedID(id, together)
	}
	// One call takes them all, so the rest are reported rather than deleted again —
	// but every cache entry has to go, not just the one that was passed in.
	if err := s.Delete(together[0]); err != nil {
		return nil, err
	}
	s.mu.Lock()
	for _, sess := range together[1:] {
		s.forgetLocked(sess.CacheKey)
	}
	s.mu.Unlock()
	return together, nil
}

// deletedWith returns sess and every other hit its agent's delete removes with it:
// those in the same store when that store deletes by id. sess comes first.
func deletedWith(sess agent.Session, hits []agent.Session) []agent.Session {
	out := []agent.Session{sess}
	if sess.Extra["deleteScope"] != "id" {
		return out
	}
	for _, h := range hits {
		if h.CacheKey != sess.CacheKey && h.Agent == sess.Agent && h.Store == sess.Store && h.Extra["deleteScope"] == "id" {
			out = append(out, h)
		}
	}
	return out
}

// sharedDeleteScope reports whether these matches are several sessions the agent
// deletes as one, keyed on the id rather than on the individual session.
func sharedDeleteScope(hits []agent.Session) bool {
	if len(hits) < 2 {
		return false
	}
	for _, h := range hits {
		if h.Extra["deleteScope"] != "id" {
			return false
		}
	}
	return true
}

// errSharedID explains why narrowing cannot help, unlike the ambiguity in ambiguous.
func errSharedID(id string, hits []agent.Session) error {
	var dirs []string
	for _, h := range hits {
		dirs = append(dirs, h.Cwd)
	}
	sort.Strings(dirs)
	return fmt.Errorf("%w: %q names %d different conversations%s (%s), "+
		"and %s deletes by id — they can only go together; pass --all-with-id to confirm",
		ErrAmbiguousID, id, len(hits), inStore(hits[0].Store), strings.Join(dirs, ", "), hits[0].Agent)
}

// RelocateByID moves (or copies, if asCopy) the session with the given id to
// newCwd, delegating to the owning agent. The outcome's Cwd is where it was actually
// filed, not necessarily the string passed in: the target is expanded and validated.
// Refuses locked sessions and targets that are not an existing directory.
func (s *Store) RelocateByID(id, store, path, newCwd string, asCopy bool) (agent.Relocated, error) {
	s.mutate.Lock()
	defer s.mutate.Unlock()
	target, err := resolveTargetCwd(newCwd)
	if err != nil {
		return agent.Relocated{}, err
	}
	_, sess, err := s.findSession(id, store, path)
	if err != nil {
		return agent.Relocated{}, err
	}
	if sess.Locked {
		return agent.Relocated{}, fmt.Errorf("session is in use by a running process")
	}
	a := s.agentNamed(sess.Agent)
	if a == nil {
		return agent.Relocated{}, fmt.Errorf("unknown agent %q", sess.Agent)
	}
	r, err := a.Relocate(sess, target, asCopy)
	if err != nil {
		return agent.Relocated{}, err
	}
	s.mu.Lock()
	s.forgetLocked(sess.CacheKey) // moved/copied → old cache entry is stale
	s.mu.Unlock()
	return r, nil
}

// RenameByID sets a session's title in its owning agent's own metadata, so the
// agent shows the new title too. Refuses locked sessions and blank titles.
// Returns the trimmed title that was actually written.
func (s *Store) RenameByID(id, store, path, title string) (string, error) {
	s.mutate.Lock()
	defer s.mutate.Unlock()
	t := strings.TrimSpace(title)
	if t == "" {
		return "", fmt.Errorf("title must not be empty")
	}
	// Deliberately no length cap. An earlier one at 200 runes looked sensible until
	// it made the operation non-round-trippable: agents store far longer titles
	// themselves, so a cap rejects putting back a title that was already there.
	_, sess, err := s.findSession(id, store, path)
	if err != nil {
		return "", err
	}
	if sess.Locked {
		return "", fmt.Errorf("session is in use by a running process")
	}
	a := s.agentNamed(sess.Agent)
	if a == nil {
		return "", fmt.Errorf("unknown agent %q", sess.Agent)
	}
	if err := a.Rename(sess, t); err != nil {
		return "", err
	}
	s.mu.Lock()
	s.forgetLocked(sess.CacheKey) // the cached title is now stale
	s.mu.Unlock()
	return t, nil
}

// group buckets sessions by cwd; newest session first within a group, and
// groups ordered by their most recent activity.
func group(sessions []agent.Session) []Group {
	// Key by profile + cwd so the same directory under different Hermes profiles
	// forms distinct groups. Agents without profiles use an empty profile, so
	// this degrades to plain cwd grouping for Kiro/Claude Code.
	type key struct{ profile, cwd string }
	byKey := map[key][]agent.Session{}
	for _, s := range sessions {
		byKey[key{s.Extra["profile"], s.Cwd}] = append(byKey[key{s.Extra["profile"], s.Cwd}], s)
	}
	groups := make([]Group, 0, len(byKey))
	for k, items := range byKey {
		sort.Slice(items, func(i, j int) bool {
			return items[i].ModifiedAt.After(items[j].ModifiedAt)
		})
		groups = append(groups, Group{Cwd: k.cwd, Profile: k.profile, Sessions: items})
	}
	sort.Slice(groups, func(i, j int) bool {
		return groups[i].LatestModified().After(groups[j].LatestModified())
	})
	return groups
}

// ErrTranscriptUnsupported is returned for agents that cannot render a
// conversation. None currently, but the Reader interface is separate from Agent
// so a new backend can be listed and cleaned up before it can be read.
var ErrTranscriptUnsupported = errors.New("this agent cannot show session contents")

// TranscriptByID returns a session's conversation windowed by opts, and how many turns it has in all.
func (s *Store) TranscriptByID(id, store, path string, opts agent.TranscriptOptions) (agent.Session, []agent.Turn, int, error) {
	g, sess, err := s.findSession(id, store, path)
	if err != nil {
		return agent.Session{}, nil, 0, err
	}
	a := s.agentNamed(sess.Agent)
	if a == nil {
		return sess, nil, 0, fmt.Errorf("unknown agent %q", sess.Agent)
	}
	r, ok := a.(agent.Reader)
	if !ok {
		return sess, nil, 0, ErrTranscriptUnsupported
	}
	// Enrich first: the title is a lazy field, and a viewer that heads its output
	// with a filename or a placeholder is showing the wrong thing.
	enriched := s.EnrichGroup(Group{Cwd: g.Cwd, Profile: g.Profile,
		Sessions: []agent.Session{sess}}).Sessions[0]
	all, err := r.Transcript(enriched, opts)
	return enriched, agent.WindowTurns(all, opts), len(all), err
}
