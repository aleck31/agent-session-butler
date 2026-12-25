// Package server exposes the session store over HTTP with an embedded browser
// UI. The core logic (scan/enrich/delete) lives in internal/store; this layer
// only adapts it to JSON + static assets, so the CLI and the UI share one core.
package server

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/aleck/agent-session-butler/internal/agent"
	"github.com/aleck/agent-session-butler/internal/store"
	"github.com/aleck/agent-session-butler/internal/update"
	"github.com/aleck/agent-session-butler/internal/view"
)

// Only the files the UI serves. A bare `embed web` would also ship md_test.mjs
// and the directory's README, and the static handler would serve them.
//
//go:embed web/index.html web/alpine.min.js web/md.js
var webFS embed.FS

// Server holds the store and routing.
type Server struct {
	store   *store.Store
	mux     *http.ServeMux
	version string

	// snap is the scan behind the groups the UI last loaded, so opening a directory
	// enriches it without rescanning the machine. Mutations drop it; their own lock
	// checks always rescan (store.findAll), so a stale `locked` here is display-only.
	snapMu sync.Mutex
	snap   []store.Group
}

// scan rescans and keeps the result as the snapshot.
func (s *Server) scan() []store.Group {
	groups := s.store.Scan()
	s.snapMu.Lock()
	s.snap = groups
	s.snapMu.Unlock()
	return groups
}

// invalidate drops the snapshot after anything that changed sessions on disk.
func (s *Server) invalidate() {
	s.snapMu.Lock()
	s.snap = nil
	s.snapMu.Unlock()
}

// snapGroup returns a copy of one group from the snapshot, rescanning if there is none.
// A copy, because EnrichGroup writes into its sessions and requests run concurrently.
func (s *Server) snapGroup(cwd, profile string) (store.Group, bool) {
	s.snapMu.Lock()
	groups := s.snap
	s.snapMu.Unlock()
	if groups == nil {
		groups = s.scan()
	}
	for _, g := range groups {
		if g.Cwd == cwd && g.Profile == profile {
			g.Sessions = append([]agent.Session(nil), g.Sessions...)
			return g, true
		}
	}
	return store.Group{}, false
}

// New builds a server backed by the default store. version is surfaced to the
// UI (in the /api/groups summary) and is otherwise cosmetic.
func New(version string) *Server {
	s := &Server{store: store.New(), mux: http.NewServeMux(), version: version}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/groups", s.handleGroups)
	s.mux.HandleFunc("POST /api/enrich", s.handleEnrich)
	s.mux.HandleFunc("DELETE /api/session/{id}", s.handleDelete)
	s.mux.HandleFunc("POST /api/session/{id}/relocate", s.handleRelocate)
	s.mux.HandleFunc("POST /api/session/{id}/rename", s.handleRename)
	s.mux.HandleFunc("GET /api/session/{id}/transcript", s.handleTranscript)
	s.mux.HandleFunc("GET /api/update", s.handleUpdate)

	// Static UI from the embedded web/ dir, served at the root.
	sub, _ := fs.Sub(webFS, "web")
	s.mux.Handle("/", http.FileServer(http.FS(sub)))
}

// Handler exposes the router; the cmd layer builds the http.Server and listener.
func (s *Server) Handler() http.Handler { return localOnly(s.mux) }

// localOnly keeps other web pages out: listening on loopback does not, since any page open in
// this machine's browser can send requests here. The Host check stops a page whose own name was
// re-pointed at 127.0.0.1 (DNS rebinding), which the browser would treat as same-origin; the
// cross-origin check stops the rest. Any port is fine, so an `ssh -L` tunnel works.
func localOnly(next http.Handler) http.Handler {
	next = http.NewCrossOriginProtection().Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		ip := net.ParseIP(strings.Trim(host, "[]"))
		if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
			writeError(w, http.StatusForbidden, "open this page as localhost or 127.0.0.1, not "+host)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// --- handlers ---------------------------------------------------------------

// handleUpdate reports a newer release, or {} when there is none to mention. It is
// the same daily, silent check `version` makes (ADR-0004 D5).
func (s *Server) handleUpdate(w http.ResponseWriter, r *http.Request) {
	rel, ok := update.Available(s.version)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]string{})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"latest": rel.Tag, "url": rel.URL})
}

func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	groups := s.scan()
	writeJSON(w, http.StatusOK, view.Grouped(s.store.InstalledAgents(), groups, s.version))
}

// handleEnrich enriches one group's sessions (message counts + titles) on
// demand, so the initial listing stays fast. A group is identified by cwd +
// profile (the same cwd under different Hermes profiles is distinct).
// Body: {"cwd": "...", "profile": "..."}.
func (s *Server) handleEnrich(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Cwd     string `json:"cwd"`
		Profile string `json:"profile"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Cwd == "" {
		writeError(w, http.StatusBadRequest, "expected JSON body with a non-empty \"cwd\"")
		return
	}
	if g, ok := s.snapGroup(req.Cwd, req.Profile); ok {
		writeJSON(w, http.StatusOK, view.GroupView(s.store.EnrichGroup(g)))
		return
	}
	writeError(w, http.StatusNotFound, "no directory group for that cwd/profile")
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	defer s.invalidate() // even on failure: a batch may have partly succeeded
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing session id")
		return
	}
	// store and path narrow an id that appears in more than one store, or more than
	// once within a store; allWithID confirms a delete the agent can only do as a set.
	q := r.URL.Query()
	removed, err := s.store.DeleteByID(id, q.Get("store"), q.Get("path"), q.Get("allWithID") != "")
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if len(removed) > 1 {
		// More went than was named, so say what — the caller's list is staler than it knows.
		dirs := make([]string, 0, len(removed))
		for _, sess := range removed {
			dirs = append(dirs, sess.Cwd)
		}
		writeJSON(w, http.StatusOK, map[string]any{"removed": len(removed), "cwds": dirs})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRelocate moves (or copies, if body.copy) a session to a new cwd.
// Body: {"newCwd": "...", "copy": bool}. Returns {"id": <resulting id>, "cwd": <where it
// went>}, plus "note" when the move left something behind in the old directory.
func (s *Server) handleRelocate(w http.ResponseWriter, r *http.Request) {
	defer s.invalidate()
	id := r.PathValue("id")
	var req struct {
		NewCwd string `json:"newCwd"`
		Copy   bool   `json:"copy"`
		Store  string `json:"store"`
		Path   string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.NewCwd == "" {
		writeError(w, http.StatusBadRequest, "expected JSON body with a non-empty \"newCwd\"")
		return
	}
	moved, err := s.store.RelocateByID(id, req.Store, req.Path, req.NewCwd, req.Copy)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	// cwd is the normalised target, so the UI can show where it really went.
	res := map[string]string{"id": moved.ID, "cwd": moved.Cwd}
	if moved.Note != "" {
		res["note"] = moved.Note
	}
	writeJSON(w, http.StatusOK, res)
}

// handleRename sets a session's title in the owning agent's own metadata.
// Body: {"title": "..."}. Returns {"title": <what was written>}, which is the
// trimmed form rather than the raw input.
func (s *Server) handleRename(w http.ResponseWriter, r *http.Request) {
	defer s.invalidate()
	id := r.PathValue("id")
	var req struct {
		Title string `json:"title"`
		Store string `json:"store"`
		Path  string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Title) == "" {
		writeError(w, http.StatusBadRequest, "expected JSON body with a non-empty \"title\"")
		return
	}
	title, err := s.store.RenameByID(id, req.Store, req.Path, req.Title)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"title": title})
}

// handleTranscript returns a session's conversation. Query: tail/head (turns,
// default agent.DefaultTurns), tools=1 for full bodies. Bounded by default
// because a whole session reaches 97 MB.
func (s *Server) handleTranscript(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opts := agent.TranscriptOptions{Tail: agent.DefaultTurns, Bodies: q.Get("tools") != ""}
	if q.Get("all") != "" {
		opts.Tail = 0
	}
	if n, err := strconv.Atoi(q.Get("tail")); err == nil && n > 0 {
		opts.Tail, opts.Head = n, 0
	}
	if n, err := strconv.Atoi(q.Get("head")); err == nil && n > 0 {
		opts.Head, opts.Tail = n, 0
	}

	sess, turns, total, err := s.store.TranscriptByID(r.PathValue("id"), q.Get("store"), q.Get("path"), opts)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": sess.ID, "agent": sess.Agent, "title": sess.Title,
		"cwd": sess.Cwd, "turns": turns, "totalTurns": total,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
