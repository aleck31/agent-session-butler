# Agent Session Butler

**Cross-platform chat-session manager for your AI coding agents.**

Agent Session Butler auto-discovers the AI coding agents installed on your machine (Kiro, Claude Code, Codex, Hermes), groups their chat sessions by working directory, and lets you browse, sort, and clean them up — reclaiming disk space and keeping your session history tidy.

A single static Go binary. Runs on Linux, macOS, and Windows. Provides a terminal CLI and a local `webui` mode with a browser UI.

> This is the cross-platform successor to the macOS-only SwiftUI app *SessionSweep*. The portable core (agent discovery, session parsing, grouping, orphan detection, mtime-cached enrichment) carried over; the Apple-specific UI and packaging were dropped.

## Features

- **Auto-discovery** — finds installed agents and scans their on-disk sessions. Agents are peers; add one by implementing the `Agent` interface.
- **Grouped by working directory** — every `cwd` you've used an agent in, sorted by most recent activity, with per-directory session count and size.
- **Orphan detection** — directories that no longer exist (project deleted, sessions linger) are flagged `[missing]` — prime cleanup candidates.
- **Lazy enrichment** — message count and titles are computed on demand, so a bare listing stays instant even with tens of MB of `.jsonl`.
- **Move / copy sessions** — re-home a session to a new working directory when a repo moves (`~/ideas/foo` → `~/repos/foo`), so the agent can resume it at the new path. Move or copy, via CLI or the web UI. (Not supported for Hermes, Codex or Kiro's v1 store, whose cwd lives somewhere this tool only reads; each `list` row says so in `relocatable`.)
- **View a session** — read the conversation without opening the agent: `asbutler show <id>`, or click the eye icon in the web UI. Defaults to the last few turns with tool output folded, because sessions reach 97 MB.
- **Rename sessions** — a title is the session's first prompt, so resuming the same task leaves several rows that read identically. Give one a name you'll recognise, written into the agent's own metadata so the agent shows it too. Click the title in the web UI, or `asbutler rename <id> <title>`.
- **Knows what is in use** — a session a **running** agent has open is detected where the agent leaves a trace of it (a live PID, or for Codex a held writer-lock flock) and protected from deletion, moving, copying and renaming.

### Supported agents

| Agent | Session storage |
|-------|-----------------|
| Kiro | three stores: rows in `data.sqlite3` (v1), files under `~/.kiro/sessions/cli/` (v2), and one directory per session under `~/.kiro/sessions/<sha256(cwd)[:16]>/` (v3) |
| Claude Code | `~/.claude/projects/<encoded-cwd>/<id>.jsonl`, plus `<id>/` beside it for subagent transcripts and saved tool outputs, and `session-env/<id>/`, `file-history/<id>/` and `debug/<id>.txt` under `~/.claude`, all deleted with the session and counted in its size; a running Claude names the session it holds in `~/.claude/sessions/<pid>.json` |
| Codex | rollout `.jsonl` files indexed by `threads` in `$CODEX_HOME/state_<n>.sqlite` (default `~/.codex`) |
| Hermes | SQLite `state.db` per profile under `$HERMES_HOME` (default `~/.hermes`) |

Most agents keep sessions as files; **Hermes** stores them as rows in a per-profile SQLite database. The tool opens each `state.db` read-only (respecting the gateway's WAL writes) and never writes to it — deletion goes through `hermes sessions delete`, which also clears the FTS index. Only interactive sessions are shown: the terminal's (`cli`, `tui`) and those an editor opened over ACP (`acp`), whether that is their `source` or, as newer Hermes files them, `created_source` under `source = local`; channel, cron, and imported sessions have no meaningful working directory and are skipped, keeping Hermes in the same "sessions you ran in a directory" scope as Kiro and Claude Code. Since a DB-backed session has no file size, its size is the total byte length of its message content. Sessions are grouped by profile as well as cwd — the same directory under different Hermes profiles forms distinct groups, labelled `name <profile>` (the root database is the `default` profile). A Hermes session is lock-protected only when its profile's gateway is running and that session is the one the gateway currently holds. An open terminal or ACP session is not detected, but Hermes itself refuses to delete one in the middle of a turn.

**Kiro** keeps three session stores, one per engine, and opening a session in a newer engine copies it and leaves the original behind: a v1 session reopened in v2 keeps its id, and a v2 session reopened in v3 becomes `cli_<id>_<suffix>` — one v2 session here had three v3 descendants. Rows therefore carry a `store` of `v1`, `v2` or `v3` — the names Kiro's own CLI uses — so each stale copy is visible and can be cleaned up. The store is not part of the grouping key: a directory's v1 and v2 sessions sit next to each other, which is how you spot the duplicate.

A v1 id is not unique even within v1. The table's primary key is `(key, conversation_id)`, where `key` is the cwd, so the same id can hold two unrelated conversations under different directories — three such ids existed in a real 53-session store, with different lengths and content. Identity in v1 is therefore `(cwd, id)`: the blob lookup and the enrichment cache are both keyed on the pair, since keying on the id alone served whichever row SQLite reached first and mislabelled both.

So `rm`, `mv`, `cp`, `rename` and `show` accept `--store v1|v2` to pick a store and `--path <dir>` to pick a directory, and refuse rather than guess when an id is still ambiguous. Deleting one store's copy of a shared id is precise — verified: removing the v1 copy left the v2 copy's files byte-identical — but only because every call passes `--session-source`, which defaults to *both* stores when omitted. Within a store it is the exception that no narrowing can fix: `kiro-cli chat --delete-session` takes the id and ignores the cwd, so every conversation sharing that id goes at once (verified). `rm` refuses such an id until `--all-with-id` says to proceed, and then reports every directory the delete took — honouring `--path` there would look precise while silently removing the others. v1 sessions can be listed, read and deleted; renaming and relocating are refused, because v1 stores no title (Kiro shows the first message) and keys conversations by cwd inside its own database.

A v3 session is a directory, `sessions/<hash>/<id>/`, holding `session.json` (title, `workspacePaths`) and `messages.jsonl`, one row per user message, assistant text segment, tool call or tool result. Its id is the directory name and unique on its own. Deletion goes through `kiro-cli chat --delete-session <id> --session-source v3` — accepted though its help lists only v1 and v2 — and is then checked on disk, because kiro-cli reports `Deleted` even for an id it never had. Kiro lists v3 titles from a per-directory index it does not refresh when `session.json` changes, so `rename` removes that index and Kiro rebuilds it. A move re-files the directory under the new cwd's hash and rewrites `workspacePaths` (and `rootPaths`, where present); a copy does the same under a fresh `sess_<uuid>`, without the lock. Both hash the *physical* path, since that is what Kiro's `getcwd` sees: a target reached through a symlink is filed under its target, or Kiro would never find it there. Verified by moving and copying a session and resuming each from its new directory with its earlier context intact. `kiro-cli chat -l --all-cwds` omits v3 entirely; per directory, `kiro-cli chat -l` and asbutler list the same v3 sessions.

**Codex** is a hybrid: conversation content lives in per-session rollout files (`$CODEX_HOME/sessions/YYYY/MM/DD/rollout-<ts>-<uuid>.jsonl`) while an index of every session lives in the `threads` table of `$CODEX_HOME/state_<n>.sqlite`. The index is authoritative — Codex is migrating off the files, as its own `migrate-rollouts` command implies — so scanning reads only the DB (read-only, one indexed query, no file reads) and a rollout is opened only to count messages. Deletion shells out to `codex delete`, because removing a rollout file directly would leave a dangling `threads` row that Codex's session picker would list as a session whose content is gone. The `_<n>` suffix is a schema version Codex bumps, so the newest `state_<n>.sqlite` is selected rather than a fixed name.

Every Codex session is listed, including the subagent threads Codex spawns for itself (guardian reviews, spawned children). Unlike Hermes' out-of-scope sessions, these carry a real working directory and real bytes, and Codex has no retention policy that ever reclaims them — on the dev machine they were 31% of Codex's disk use, so hiding them would hide exactly the garbage this tool exists to surface. Two consequences of how Codex stores things: a running Codex holds a flock on `thread-writer-locks/<id>.lock` for each thread it has open, which is what marks a session locked (Windows, where Codex uses `LockFileEx`, leaves the refusal to `codex delete`); deleting a thread also deletes the subagent threads it spawned; and relocation is unsupported, since `cwd` sits in the read-only index as well as the rollout file with no CLI to change it. A session still open in the desktop app is invisible until Codex flushes it to the index — the `codex` CLI can't see it either.

Agent Session Butler only touches sessions when you ask: it deletes on request, and moves/copies a session's working-directory association on request (rewriting just the cwd, and for a copy a fresh id). It never alters conversation content.

## Install / build

```bash
./install.sh
```

Installs `asbutler` to `~/.local/bin` (override with `BIN_DIR=...`); rerun any time to upgrade. By default it downloads the matching prebuilt binary from the [latest release](https://github.com/aleck31/agent-session-butler/releases/latest) — no Go needed. Pass `--build` to compile the checked-out source instead (needs Go 1.25+; use this when you've changed the code). Then use `asbutler webui`, `asbutler list`, etc. from anywhere.

The installer stages the new binary beside the target and renames it into place, rather than writing over the existing one — on macOS, overwriting an executable in place invalidates its cached code signature and the kernel kills it on the next run. It downloads anonymously and falls back to the GitHub CLI (`gh release download`), then to telling you to use `--build`. The `gh` fallback carries your credentials, which gets past GitHub's anonymous rate limit on a shared IP.

You can also grab a binary straight from the [releases page](https://github.com/aleck31/agent-session-butler/releases).

Or build in place without installing (needs Go):

```bash
go build -o asbutler ./cmd/asbutler
```

Cross-compile:

```bash
GOOS=linux   GOARCH=amd64 go build -o dist/asbutler-linux    ./cmd/asbutler
GOOS=darwin  GOARCH=arm64 go build -o dist/asbutler-macos    ./cmd/asbutler
GOOS=windows GOARCH=amd64 go build -o dist/asbutler.exe       ./cmd/asbutler
```

## Usage

```bash
asbutler list                 # sessions for the current directory, as JSON (= --path .)
asbutler list --path ~/foo    # sessions for that directory only (no recursion into subdirs)
asbutler list --all           # every session on this machine
asbutler list -H              # human-readable, grouped by working directory
asbutler list -a claude       # only a matching agent (case-insensitive substring)
asbutler list -o              # only orphaned directories (implies --all)
asbutler rm <id>...           # delete sessions by id; JSON results (-H for text)
asbutler mv <id>... <new-cwd> # move sessions to a new working directory
asbutler cp <id>... <new-cwd> # copy sessions to a new working directory (fresh ids)
asbutler rename <id> <title>  # set a session's title, in the agent's own metadata
asbutler webui                # open the browser UI (default http://127.0.0.1:7788)
asbutler webui --addr 127.0.0.1:8080  # another port; loopback only
asbutler webui --no-open      # start the server without opening a browser
asbutler show <id>            # the conversation: last 5 turns, tools folded
asbutler show <id> --tail 20  # more turns (--head N from the start, --all for everything)
asbutler show <id> --tools    # include full tool arguments and output
asbutler update               # replace this binary with the latest release
asbutler update --check       # report whether a newer release exists, install nothing
asbutler version              # print the version, and note a newer release
asbutler help
```

Output is JSON by default (for agents); `-H`/`--human` gives readable text. `-a` / `--agent` matches the agent name by case-insensitive substring, so `-a claude` selects "Claude Code". `-o` / `--orphans` keeps only groups whose working directory no longer exists. `mv` / `cp` re-home sessions so a relocated repo's sessions resume at the new path (Hermes and Codex excluded). They take any number of ids with the destination last, and report per id like `rm` does — a session in use or an unsupported agent fails on its own without stranding the rest. The target is expanded (`~`, relative paths) and must be an existing directory: a typo would otherwise be stored verbatim and quietly turn the session into an orphan no directory query can reach. A Claude Code session takes its `<id>/` directory along, with the paths its transcripts record into it. Claude's `memory/` belongs to the directory and stays; when a move takes the last session out of a directory that has one, the result carries a `note` saying where it is.

`list` is scoped to one directory by default because listing is only cheap when it is: the JSON path enriches every session it returns, which means reading each file to count messages. Two things keep that bounded. Counting walks the bytes for the few fields it needs rather than decoding — lines carrying tool output run to megabytes, and decoding them made one 156 MB directory take 8s; it now takes about 0.6s. Kiro's v1 store keeps a session as one JSON document rather than lines, and its `history` array is walked the same way. And the result is cached on disk, in `asbutler/enrich.json` under the platform's user cache directory (`~/.cache` on Linux, `~/Library/Caches` on macOS), so a directory already visited costs a stat per session: about 0.4s on a host with 325 sessions, the price of the scan itself. Once the cache holds everything, `--all` costs the same as one directory — 0.28s against 0.27s for 454 sessions and 2.5 GiB — and about 2s from an empty cache. Entries are checked against each session's mtime and size, never against their age, so a cached count is never stale; the file is dropped on upgrade and ignored if unreadable. `--path` narrows *before* enrichment. Matching is on the exact directory — a parent does not pick up its children's sessions — and is **literal**: `~` and relative paths are expanded, case is folded where the filesystem folds it, but symlinks are not resolved. Two spellings of one directory are therefore two session lists, which is how the agents key them: with `~/workplace` a symlink to `~/quickspace`, `--path ~/quickspace` returns 17 sessions and `--path ~/workplace` returns the 1 recorded under that spelling. The default `--path .` follows `$PWD` the same way, so a listing reflects the path you actually used — which can differ from what the agent itself shows, since agents resolve the cwd. A directory with no sessions is an empty result, not an error.

Titles come from a session's first prompt, so resuming the same task repeatedly leaves several sessions with the same title. Identical titles are shown as they are; `rename` is how to tell them apart. `title` is a display string — use `id` as the identity.

There are benchmarks for where a scan's time actually goes, per agent and end to end. They read real session data, so they only run when asked:

```bash
go test ./internal/agent/ -bench Scan -benchtime 5x -run '^$'   # per agent
go test ./internal/store/ -bench Scan -benchtime 5x -run '^$'   # whole scan, cold and warm cache
```

Note: before 0.6.1 `list` had no path filter and always returned every session. Pass `--all` for that behaviour. Since 0.6.2 an unrecognised flag is an error rather than being silently ignored — a typo like `--paths ~/foo` used to fall back to the current directory and quietly return the wrong scope.

### Viewing a session

```bash
asbutler show <id>            # JSON, for scripts and agents
asbutler show <id> -H         # readable text
```

The unit is a **turn** — one message from you plus everything the agent did before you spoke again — not a message. That distinction matters: measured against real history, one turn holds 3 to 530 messages, so "the last 30 messages" can land in the middle of a single agent loop. The default is the last 5 turns, which is 2.6–77 KB of text out of sessions that run to tens of megabytes.

`turns` holds the requested slice and `totalTurns` the count of all of them, so a reader can tell what `--tail`/`--head` left out; the web UI's transcript endpoint returns the same pair, and `-H` heads its output with `5 of 48 turns` when it shows fewer.

Tool arguments and output are folded to a one-line summary with their byte counts, and reasoning to a character count; `--tools` includes the bodies, clipped at 8 KB each. Base64 images render as `[image]` rather than being inlined.

What each agent can supply differs, and these gaps are in the data rather than unimplemented:

| Agent | Per-message time | Reasoning |
|-------|------------------|-----------|
| Kiro | v3 only | v1 and v2 |
| Claude Code | available | available |
| Codex | available | encrypted by Codex |
| Hermes | available | not stored |

### Updating

`asbutler update` downloads the release asset for your platform and replaces the running binary. It stages the download beside the target and renames it into place, and runs the new binary's own `version` before trusting it — so a truncated or wrong-platform download fails while the working binary is still there. A build newer than the latest release reports that and stops, rather than downgrading itself.

`asbutler version` also mentions a newer release when there is one, and the web UI shows it in its masthead (click to copy `asbutler update`; a running web UI keeps the old binary until restarted). That check is bounded to one network call per day with a three-second timeout, and is silent on any failure — `version` works offline. Set `ASBUTLER_NO_UPDATE_CHECK=1` to switch it off. `list` never checks: its output is parsed by other tools, so it stays purely local.

Both go out anonymously and fall back to the GitHub CLI, the same order `install.sh` uses.

### Renaming

Titles come from a session's first prompt, which makes several sessions on one task indistinguishable. `rename` replaces the title in the agent's own store, so the change is visible in that agent too rather than only here. Every backend has an owner-blessed way to do it, and none of these write around the agent:

| Agent | How the title is set |
|-------|----------------------|
| Kiro | the `title` field in the session's `.json` (v2), or in `session.json` with the directory's `.index` dropped so Kiro rebuilds it (v3) |
| Claude Code | the `custom-title` rows in the session's `.jsonl` |
| Codex | the app-server's JSON-RPC `thread/name/set` |
| Hermes | `hermes sessions rename` |

For Claude Code that is the same row its own `/rename` writes. Since 0.8.4 — before that, `rename` wrote `ai-title`, which Claude outranks with `customTitle`, so on any session already named from inside Claude the rename reported success while Claude kept showing the old name. Writing `custom-title` also leaves Claude's generated `ai-title` summary intact underneath, where the old behaviour overwrote it, and means a resumed session no longer supersedes your title — what Claude re-emits is the lower-precedence field.

`rename` takes one session at a time on purpose: giving several the same title would recreate the ambiguity it exists to remove.

There is no length limit. Agents store far longer titles themselves — a Codex title is the raw first prompt, nearly 10,000 characters in one real case — so capping the input would make it impossible to put back a title that was already there. Clamping is done where titles are displayed.

### Downstream consumers

The `list` JSON is a contract, not just output — at least one tool parses it, and nothing else in this repo points at it, so it's recorded here.

| Consumer | How it calls | Fields it reads |
|---|---|---|
| [tabby-agent-sessions](https://github.com/aleck31/tabby-agent-sessions) (private) | `execFile` → `asbutler list --path <cwd>` | `agent`, `cwd`, `title`, `messageCount`, `sizeHuman`, `modifiedAt`, `inUse`, `id`, `store`, `resume`, `breakdown`, `relocatable` |
| [vscode-agent-sessions](https://github.com/aleck31/vscode-agent-sessions) (private) | `execFile` → `asbutler list --all`, filtered to each workspace folder's subtree; `show`, `rename`, `rm` with `--store` and `--path` | the same, plus `fileSize`, `orphan`, and `show`'s `turns[].messages[]` (`role`, `text`, `tools`, `thinkingChars`, `at`) |

What that pins down, for anyone changing this code:

- **The `{summary, sessions[]}` shape and those key names.** Renaming or removing one breaks the consumer's sidebar. `internal/view/view_test.go` asserts the exact key set, so such a change fails the test rather than shipping silently — when you do mean it, update the test, bump the version, and tell the consumer.
- **`--path` must narrow *before* enrichment.** This is the whole point of ADR-0002 D2: enrichment costs what the scope holds, so filtering after it would make every directory query pay for the whole machine's history on a cold cache.
- **`list --all` must stay cheap on a warm cache.** vscode-agent-sessions lists machine-wide and filters to the workspace itself, because a project's agents also run in its subdirectories and `--path` is exact. That relies on the enrich cache keeping `--all` at the price of the scan (see above).
- **`asbutler list` must keep defaulting to JSON** (since 0.5.4) and `--path` must keep its exact-directory, non-recursive, literal-path semantics. A consumer should pass the same spelling the session was recorded under; resolving symlinks would merge two directories' lists into one.
- **`title` is the name the agent itself shows for the session.** tabby-agent-sessions matches it against the terminal title to tell which session a terminal is running, so tell it before changing where a title comes from or how it is shortened: a Codex or Kiro title is cut at 80 characters with `…`, and a Claude Code one that falls back to the first prompt at 60 without.
- **`messageCount` is a person's messages plus the agent's replies, one per model response, for every agent.** `breakdown` splits it into `user` and `agent` and adds `toolCalls` and `thinking`; a part the agent does not record is absent, not 0 (Hermes and Kiro's v1/v3 record no thinking). Since 0.8.7: before, Claude Code counted every line of its transcript — one per content block, tool results included — so its totals were about 2.5× the conversation, and Kiro v3 counted text segments.
- **`model` is the model that wrote the last reply, and `subagents` how many subagent sessions this one started.** Since 0.9.0. Both are absent when the agent does not record them: `model` for Hermes and for Kiro v2 sessions older than the field, `subagents` for everything but Claude Code and Codex, where 0 means none. Claude Code counts subagents at any depth, Codex direct children only. There is no message preview in `list`, since it would put conversation text into every listing: use `show <id> --tail 1` for the session being opened.
- **`relocatable` says whether `mv`/`cp` would accept a row**, and `relocateBlocked` why not, decided by the same check those commands start with — so a consumer needs no per-agent table and the two cannot disagree. It ignores whether the session is in use, which comes and goes and has its own field.
- **`inUse` says a running process has the session open**, idle or not, and `rm`, `mv`, `cp` and `rename` refuse it. Since 0.9.1, in place of `locked`. It does not say whether the session can be opened a second time: Claude Code allows that, so the consumer decides per agent. `false` is not proof that nobody has it open: Kiro v1 records nothing, Hermes only what its gateway holds (not an open terminal or ACP session), and Codex is not checked on Windows.
- **`resume` is the argv that reopens a session in its agent**, to be run from the row's `cwd` in the user's own shell: `claude --resume <id>`, `codex resume <id>`, `kiro-cli chat --resume-id <id>`. It is already disambiguated — a Kiro v1 row whose id also has a v2 copy gets `--agent-engine v1`, judged over the whole machine rather than the listed directory — and absent when there is no resume path, which today means Hermes (resuming a non-default profile is unverified) and Codex's Guardian reviews (Codex refuses them; their parent session is the one to resume). The binary is bare, not resolved: the command belongs to the user's shell and possibly another host, not to asbutler's `PATH`. A consumer needs no per-agent table.
- **Pass the `cwd` back as `--path` on every mutation.** An id identifies a session only together with its store and directory (see Kiro, above). A consumer that already knows the directory it listed should send it, or an operation on a Kiro v1 id can be refused as ambiguous.
- **A consumer spawned from a GUI or by `ssh host cmd` does not get the shell's `PATH`.** Mutations delegate to each agent's own CLI, so asbutler resolves each one in order: an `ASBUTLER_<TOOL>` override (`ASBUTLER_KIRO_CLI`, `ASBUTLER_CODEX`, …), the inherited `PATH`, the usual install locations (`~/.local/bin`, `~/.toolbox/bin`, Homebrew, …), and finally the `PATH` an interactive login shell builds — the same lookup `which` sees, at the cost of one shell start (~0.1s) and only when the earlier steps miss. The tool's own directory is put first on its `PATH`, so a `#!/usr/bin/env node` install finds the node beside it. Each call is bounded at 60s, and the timeout kills the tool's whole process group, since wrappers like the toolbox shim run the real tool as a child. `list` never runs an agent CLI.
- **Resolve `asbutler` itself the same way — don't rely on `PATH`.** The mirror image of the point above, and the consumer's job rather than this tool's: `install.sh` puts the binary in `~/.local/bin`, the conventional per-user location, which stock Ubuntu adds from `~/.profile` — a file only login shells read. So `ssh host 'asbutler …'` reports it missing on a machine where it is installed and working (issue #2). Try a configured absolute path, then `PATH`, then `~/.local/bin/asbutler`; or wrap the call in a login shell (`bash -lc`), which costs a shell startup but is a one-liner.
- Minimum version both consumers require: **0.8.7**, and **0.9.1** for `inUse`.

### Browser UI (`webui`)

`asbutler webui` starts a local HTTP server on loopback only — it has no authentication and can delete sessions, so `--addr` refuses anything else, and it answers only pages opened as `localhost` or a loopback address, so no other web page can use it; reach a remote machine's UI through `ssh -L` — opens it in your default browser (skip with `--no-open`), and serves a self-contained two-pane master-detail view. A resizable sidebar (drag its right edge; the width is remembered) lists every working directory with its session count and disk usage, behind a fixed header of agent-filter chips and a directory search; both figures follow the chips, so filtering to one agent narrows the size with the count. Hermes groups are labelled with their profile (`name <profile>`). Selecting a directory shows its sessions in a sortable table (Title / Agent / Messages / Size / Modified / Session ID; hover a session id to see it in full, click to copy). A session from an agent that keeps several stores is tagged with which one, so Kiro's v1 and v2 copies of the same id are told apart. The agent chips toggle which agents are shown — like the CLI's `--agent`, all discovered agents are on by default. A persistent summary strip at the top of the detail pane carries a disk-usage bar split per agent plus an orphaned segment, each with its size and share of the total. Message counts and titles resolve on demand when a directory is opened. Click the eye icon on a row to read its conversation. The panel opens on the last 5 turns, newest first, with tool output folded — scrolling down goes back in time, so the button that loads five earlier turns sits at the end of what you were already reading. Messages within a turn stay in order, since one exchange reads forwards. Message text is rendered as Markdown — code blocks, tables and lists included — and your turns are set apart from the agent's by shape, not just a label. Turns that carry only a tool result render nothing at all: in one real session 57% of the raw turns were such carriers. Click a session's title to rename it in place (Enter commits, Escape cancels). Rows are multi-selectable (Select all) for batch delete and batch move/copy, both behind a confirmation dialog; sessions held by a running agent are lock-protected. The batch move button counts only the sessions that can actually be relocated and says how many it skipped. A dark/bright theme toggle is remembered across visits and defaults to the system preference. The frontend (a small Alpine.js app) and its assets are embedded into the binary via `go:embed`, so it needs no network access and ships as a single file. Same core as the CLI — nothing new touches session parsing or deletion.

## Project layout

```
cmd/asbutler/main.go          CLI entry point (list / rm / mv / cp / webui / version)
internal/agent/
  agent.go                    Agent interface, Session, streaming jsonl reader
  kiro.go                     KiroAgent (.json + .jsonl bundle)
  claude.go                   ClaudeCodeAgent (.jsonl; cwd read from contents)
  codex.go                    CodexAgent (SQLite thread index + rollout files; delete via CLI)
  hermes.go                   HermesAgent (per-profile SQLite; delete via CLI)
  lock_unix.go                live-PID lock check (syscall.Kill)
  lock_windows.go             live-PID lock check (OpenProcess)
internal/store/
  store.go                    concurrent scan, grouping, orphan, delete
  cache.go                    enrichment cache, persisted and validated by mtime + size
  util.go                     path + human-size helpers
internal/view/
  view.go                     JSON serialization: Flat (CLI/agents) + Grouped (web UI)
internal/server/
  server.go                   HTTP routes over the store
  web/                        embedded UI; see web/README.md
    index.html                the whole app (Alpine.js, inline SVG icons)
    alpine.min.js             vendored, not fetched from a CDN
    md.js                     Markdown renderer for transcripts (escapes first)
    md_test.mjs               browser test for md.js, incl. XSS resistance
```

Only the process-lock check is platform-specific (build-tag split); everything else is shared.

Tests live beside the code (`go test ./...`). They run against sandboxed `HOME` / `HERMES_HOME` temp dirs and never touch real session data. The invariants they pin are the ones that were established empirically and are easy to break by accident: Claude's lossy project-dir encoding (cwd must come from file contents), the move-rewrites-both-dir-and-in-file-cwd rule, Hermes' cli-only scope and read-only access, Codex's schema-versioned state DB and turn-counting rules, the `(profile, cwd)` grouping key, stale-lock detection, the mtime cache, and the agent-facing JSON contract below.

## CI

Checks run in two places, and both call the same script so they cannot disagree:

```bash
./scripts/check.sh            # gofmt, vet, tests, all five release targets — ~8s
./scripts/check.sh --quick    # skip the cross-compiles
```

Run it before pushing. There is deliberately **no git hook** to do that for you: the only way to make git run a hook out of a clone is `core.hooksPath`, and on a managed machine that setting may already belong to something else — here it is claimed at system level by a corporate secret-scanning tool, and pointing it at a repo-local directory silently disables it. A convenience check is not worth turning that off, so this stays a command you run.

Two workflows under `.github/workflows/`:

- **CI** (push to main, PRs): runs `scripts/check.sh`, plus a per-target build matrix so a failure names the platform.
- **Release** (on a `v*` tag): builds the five assets `install.sh` expects and publishes them.

Both run on Linux only. Go cross-compiles without the target platform and the SQLite driver is pure Go (CGO off), so every release binary is produced there; a macOS runner would cost roughly ten times as much on a private repo for coverage of two small build-tagged branches. The trade-off is that `lock_unix.go` and `lock_windows.go` are compile-checked on every target but behaviour-tested only on Linux, so a live-PID check that compiles yet misbehaves on macOS or Windows would ship. Worth revisiting if this repo goes public, where those runners are free.

The release job refuses to publish when the tag disagrees with `const version` in `cmd/asbutler/main.go`, since `install.sh` compares those two to decide whether to download or build. Release notes are generated from the commit history; replace them with `gh release edit <tag> --notes-file notes.md` when a release deserves a written summary.

## License

[MIT](LICENSE)
