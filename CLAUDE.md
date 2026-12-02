# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

A self-maintained custom statusline for Claude Code, written in Go. Replaces the third-party `ccstatusline`. Invoked once per CC tick (~1s) via `statusline.sh`, which auto-rebuilds the binary when any `*.go` file or `go.mod` is newer than `statusline` (`statusline.exe` under Git Bash on Windows).

Wired into CC via `~/.claude/settings.json`:
```json
"statusLine": { "type": "command", "command": "~/personal/claude-statusline/statusline.sh", "refreshInterval": 1 }
```

## Commands

```bash
# Build (also happens automatically via statusline.sh)
go build -o statusline .

# Run tests (fast — all pure functions, no fixtures needed)
go test ./...
go test -run TestParseInput ./...   # single test
go test -v ./...                    # verbose

# Manual end-to-end smoke test
echo '{"model":{"display_name":"Opus 4.7 (1M context)"},"workspace":{"current_dir":"/tmp"},"context_window":{"used_percentage":8},"rate_limits":{"five_hour":{"used_percentage":10,"resets_at":0}},"effort":{"level":"max"}}' | ./statusline

# Capture the actual stdin CC is sending right now (one-shot, from the repo dir)
touch .dump-stdin && sleep 1.5 && jq . cc-stdin.json
```

Build failures are captured in `build.log` next to the script and do NOT overwrite the existing binary — the previous version keeps running so CC's status bar never breaks.

## Architecture

All rendering logic lives in `statusline.go`, partitioned by `// ==== SECTION: NAME ====` comments. One segment per renderer function. Output is `{path} │ {git?} │ {model} │ {effort} │ {ctx} │ {session} │ {reset}` joined by a dimmed ` │ ` separator, plus a right-aligned `{account?} │ {version}` block (`alignRight` pads to terminal width minus `ccFrameMargin`); empty segments drop out cleanly. The account badge (`WORK`, bold cyan) appears only for sessions launched via the `claude-work` wrapper (company account). Detection reads `CLAUDE_CODE_OAUTH_TOKEN` from `/proc/<claude-pid>/environ` of the owning claude process (found via the same parent-tree walk as `ccStartUnix`) — CC scrubs that variable from child environments including the statusline's, so checking our own env is only a fallback for direct/manual runs. The personal /login account shows nothing.

### Platform split
OS-specific code sits behind three hooks with one implementation per build tag: `termWidth() int`, `ccStartUnix() int64`, `ccEnviron() []byte`.
- Terminal width: every `termWidth` reads `COLUMNS` first (`parseColumns`). CC sets it on each statusline spawn and recomputes it per spawn, so it follows resizes within a tick (verified on Linux by logging it while resizing). The OS-specific probes below are fallbacks for manual runs or a CC that stops setting it.
- `platform_unix.go` (`!windows`): Linux reads procfs (`/proc/<pid>/{fd,status,stat,environ,comm,exe}`) and ioctls `TIOCGWINSZ` (width fallback); macOS has no procfs, so the width-fallback walk shells out to `ps(1)` and `ccStartUnix`/`ccEnviron` degrade to 0/nil.
- `platform_windows.go`: stdlib `syscall` + kernel32 via `NewLazyDLL` (no `x/sys` dependency). The width fallback is `GetConsoleScreenBufferInfo` on `CONOUT$`, but only for a console with a window (`GetConsoleWindow` ≠ NULL): CC spawns the statusline with `CREATE_NO_WINDOW`, which gives it (and the intermediate `bash.exe`) a hidden console stuck at the default 120 columns. So it `FreeConsole`s, then `AttachConsole`s each ancestor in turn (Toolhelp snapshot gives the parent chain) until one has a window — `claude.exe`'s — and `FreeConsole`s after. `ccPID` matches `claude.exe` (npm installs run as `node.exe` and aren't recognized). `ccStartUnix` uses `GetProcessTimes`. `ccEnviron` returns nil — reading another process's env needs undocumented PEB walking — so the WORK badge is own-env only, as on macOS.
- Pure parsers (`parseStarttimeTicks`, `parseBtime`, `parsePSPidTTY`, `envHasWorkToken`) stay in `statusline.go` so the tests compile and run on every OS. Check all three with `for os in linux darwin windows; do GOOS=$os go vet ./...; done`.
- The Windows width detection has been verified in a real Windows CC session (claude.exe → bash.exe → statusline.exe, Windows Terminal/ConPTY). The rest of the Windows code is compile-checked only.

### Data flow per tick
1. Parse CC's stdin JSON (`Input` struct mirrors the schema).
2. Render each segment as a pure function of fields read directly from stdin — `Effort.Level`, `Model.DisplayName`, `Workspace.CurrentDir`, `ContextWindow.UsedPercentage`, `RateLimits.FiveHour.*`.
3. Print joined output. No state is persisted between ticks.

CC's stdin (since 2.1.119) directly emits `effort.level` (already resolved — `auto` becomes the concrete value like `max`/`high`/`medium`), so there's no sidecar cache and no `~/.claude/settings.json` fallback. Earlier versions of this codebase had both; `git log -- statusline.go` shows the simplification commit. The one transcript read is the ultracode disambiguation below.

### Effort display rules
- `effort.level` comes pre-resolved from CC stdin. Map keys: `low`, `medium`, `high`, `xhigh`, `max`, `ultracode`. Unknown values fall back to `high` icon.
- CC never emits `ultracode` in `effort.level` — the stdin enum stops at the five levels above, and ultracode sessions report `xhigh` (ultracode is a session-scoped flag held in CC process memory; not in settings.json, not in any env var). When stdin says `xhigh`, `resolveEffortLevel` reads the last 4 MiB of `transcript_path` and takes the most recent `/effort` output entry (`<local-command-stdout>Set effort level to …`). Genuine entries are type-`user` with plain-string content; quoted copies inside tool results have array content and don't match. Resume staleness is handled by `ultracodeMarkerStale`: a marker timestamped before the owning `claude` process started (parent-tree walk via `readPPID`; start = `/proc/stat` btime + `/proc/<pid>/stat` starttime at USER_HZ 100) is ignored — session-scoped ultracode doesn't survive a CC restart.
- The transcript fallback is temporary scaffolding. A future CC version will likely emit ultracode (or a workflow flag) in stdin directly; `resolveEffortLevel` already passes a literal `ultracode` level straight through, so when that happens the fallback (`resolveEffortLevel` transcript scan, `ultracodeMarkerStale`, `ccStartUnix`/`processStartUnix`/`parseStarttimeTicks`/`parseBtime`, `readFileTail`) can be deleted wholesale — the icon map alone suffices. After a CC update, `touch .dump-stdin` and check the JSON for ultracode/workflow fields.
- Haiku models hide the effort segment entirely (`modelHasNoEffort`).

### Path abbreviation (`fitPath`)
`displayPath` runs first: home → `~`, then `fitPath`. On Windows it normalizes `\` to `/` so the same abbreviation logic applies, matches the home prefix (`os.UserHomeDir`, i.e. `USERPROFILE`) case-insensitively, and converts back to `\` for display. A leading drive (`C:`) is an anchor like `""`/`~` and is never abbreviated (`isPathAnchor`).

5 levels, pick the first whose rendered length ≤ `pathThreshold` (40 runes, NOT terminal-width-derived — a deliberately fixed budget picked for readability):
- L0: full
- L1: first non-anchor parent → 1 char (`~/p/test-projects/project-1`)
- L2: fish-style, all parents → 1 char
- L3: `…/leaf`
- L4: truncate leaf

### Git segment
Runs `git branch --show-current` + `git status --porcelain=v1 -uall` in the CWD. Falls back to short SHA for detached HEAD. Rename/copy (`R`/`C`) porcelain entries are ignored by design. Not cached — `git status` is already <10ms on small repos and caching would lag visible state.

The porcelain call is bounded by `gitStatusTimeout` (1s) via `exec.CommandContext`: `-uall` enumerates every untracked file, so a repo with a huge untracked tree (un-ignored build/data dir) takes seconds and would block the whole render. On timeout `runGitInfo` returns `statusOK=false`, and the segment shows `{branch} …` (`gitStatusUnknownMarker`) instead of the dirty counts — branch is fetched first so it survives. The SIGKILL on timeout is safe: `--no-optional-locks` status is read-only and takes no `index.lock`.

### Color handling
Path segment is wrapped with a full `\x1b[0m` reset (not just `\x1b[39m`) so CC's TUI ambient attributes (dim, bold) don't bleed into it. Don't "simplify" that to a plain foreground reset.

## Testing conventions

- All tests are in `statusline_test.go`; subtests group by section.
- All tests are pure-function unit tests (no fixtures, no external state). Adding a new segment? Add a `TestRender<Name>Segment` test and any pure helpers it depends on.

## Capturing real CC stdin

From the repo dir, `touch .dump-stdin` and the next tick (~1s) writes that tick's stdin to `cc-stdin.json` and removes the sentinel.

