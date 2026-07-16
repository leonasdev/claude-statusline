package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// ==== SECTION: INPUT TYPES ====

type Input struct {
	Model struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
	} `json:"model"`
	Workspace struct {
		CurrentDir string `json:"current_dir"`
		ProjectDir string `json:"project_dir"`
	} `json:"workspace"`
	ContextWindow struct {
		UsedPercentage    float64 `json:"used_percentage"`
		ContextWindowSize int     `json:"context_window_size"`
		CurrentUsage      struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		} `json:"current_usage"`
	} `json:"context_window"`
	RateLimits struct {
		FiveHour struct {
			UsedPercentage float64 `json:"used_percentage"`
			ResetsAt       int64   `json:"resets_at"`
		} `json:"five_hour"`
	} `json:"rate_limits"`
	Effort struct {
		Level string `json:"level"`
	} `json:"effort"`
	TranscriptPath string `json:"transcript_path"`
	Version        string `json:"version"`
}

func parseInput(r io.Reader) (*Input, error) {
	var in Input
	if err := json.NewDecoder(r).Decode(&in); err != nil {
		return nil, err
	}
	return &in, nil
}

// ==== SECTION: COLORS ====

const (
	colorReset       = "\x1b[0m"
	colorLightYellow = "\x1b[93m"
	colorLightRed    = "\x1b[91m"
	colorLightBlack  = "\x1b[90m"
	colorClaudeBold  = "\x1b[1;38;2;217;119;87m"
	colorCyanBold    = "\x1b[1;96m"
	// Bright white. Used for the path segment. Neither `\x1b[0m` nor
	// `\x1b[22;39m` (default fg) works inside CC's TUI — both collapse to
	// the ambient frame-gray of the statusline container. Only an EXPLICIT
	// color code forces CC to render our chosen shade.
	colorDefaultFg = "\x1b[97m"
	colorNone      = ""
)

func colorize(s, color string) string {
	if s == "" {
		return ""
	}
	if color == "" {
		return s
	}
	return color + s + colorReset
}

// ==== SECTION: PATH ====

func substituteHome(path, home string) string {
	if path == "" || home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if strings.HasPrefix(path, home+"/") {
		return "~" + path[len(home):]
	}
	return path
}

func abbreviatePath(path string, level int) string {
	if path == "" {
		return "?"
	}
	parts := strings.Split(path, "/")
	// "/foo" → ["", "foo"], "~/foo" → ["~", "foo"], "~" → ["~"]
	if len(parts) == 0 {
		return path
	}
	leaf := parts[len(parts)-1]
	if len(parts) == 1 {
		// no separators, e.g. "~" or "etc"
		switch level {
		case 4:
			if len(leaf) > 1 {
				return "…" + leaf[len(leaf)-1:]
			}
			return leaf
		default:
			return leaf
		}
	}

	parents := parts[:len(parts)-1] // may include empty first element for absolute paths

	abbrevSegment := func(s string) string {
		if s == "" {
			return ""
		}
		return s[:1]
	}

	switch level {
	case 0:
		return path
	case 1:
		if len(parents) >= 2 {
			// abbreviate the FIRST non-empty / non-anchor parent
			// anchor = "" (absolute) or "~" (home)
			// example: ~/projects/test-projects/project-1
			//   parents=["~", "projects", "test-projects"]
			//   abbreviate parents[1] only → ["~","p","test-projects"]
			out := make([]string, len(parents))
			copy(out, parents)
			abbrevIndex := -1
			for i, p := range parents {
				if p == "" || p == "~" {
					continue
				}
				abbrevIndex = i
				break
			}
			if abbrevIndex >= 0 {
				out[abbrevIndex] = abbrevSegment(parents[abbrevIndex])
			}
			return strings.Join(out, "/") + "/" + leaf
		}
		return path
	case 2:
		// fish-style: every parent (except anchor) → first char
		out := make([]string, len(parents))
		for i, p := range parents {
			if p == "" || p == "~" {
				out[i] = p
			} else {
				out[i] = abbrevSegment(p)
			}
		}
		return strings.Join(out, "/") + "/" + leaf
	case 3:
		return "…/" + leaf
	case 4:
		if len(leaf) > 1 {
			return "…" + leaf[len(leaf)-1:]
		}
		return "…" + leaf
	default:
		return path
	}
}

// pathThreshold caps path display length. Paths above this get progressively
// abbreviated. Independent of terminal width — set the value you find readable.
const pathThreshold = 40

func fitPath(path string) string {
	for level := 0; level <= 4; level++ {
		v := abbreviatePath(path, level)
		if len([]rune(v)) <= pathThreshold {
			return v
		}
	}
	return abbreviatePath(path, 4)
}

// ==== SECTION: BAR ====

func renderBar(pct float64, width int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := int(pct / 100.0 * float64(width))
	if filled > width {
		filled = width
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

// ==== SECTION: DURATION ====

func formatDuration(secs int64) string {
	if secs < 0 {
		secs = 0
	}
	days := secs / (60 * 60 * 24)
	hours := (secs / 3600) % 24
	mins := (secs / 60) % 60
	s := secs % 60

	if days > 0 {
		if hours == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd %dh", days, hours)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh%02dm%02ds", hours, mins, s)
	}
	if mins > 0 {
		return fmt.Sprintf("%dm%02ds", mins, s)
	}
	return fmt.Sprintf("%ds", s)
}

// ==== SECTION: EFFORT/MODEL DISPLAY ====

var effortIcons = map[string]string{
	"low":       "○ low",
	"medium":    "◐ medium",
	"high":      "● high",
	"xhigh":     "◉ xhigh",
	"max":       "◈ max",
	"ultracode": "❖ ultracode",
}

func effortDisplay(level string) string {
	if v, ok := effortIcons[strings.ToLower(level)]; ok {
		return v
	}
	return effortIcons["high"]
}

// CC never emits "ultracode" in effort.level — the stdin enum is only
// low/medium/high/xhigh/max, and ultracode sessions report "xhigh". The one
// on-disk trace of ultracode is the /effort output recorded in the transcript.

const effortMarker = `<local-command-stdout>Set effort level to `

// transcriptTailBytes bounds how much of the transcript is scanned per tick.
const transcriptTailBytes = 4 << 20

// lastEffortChange returns the level word and timestamp of the most recent
// /effort entry in the given transcript JSONL bytes, or ("", zero) if there
// is none. Genuine entries are type "user" with plain-string content starting
// with effortMarker; quoted copies inside tool results have array content and
// don't match.
func lastEffortChange(data []byte) (string, time.Time) {
	lines := bytes.Split(data, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if !bytes.Contains(lines[i], []byte(effortMarker)) {
			continue
		}
		var entry struct {
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Message   struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(lines[i], &entry) != nil || entry.Type != "user" {
			continue
		}
		var content string
		if json.Unmarshal(entry.Message.Content, &content) != nil {
			continue
		}
		rest, ok := strings.CutPrefix(content, effortMarker)
		if !ok {
			continue
		}
		end := 0
		for end < len(rest) && rest[end] >= 'a' && rest[end] <= 'z' {
			end++
		}
		ts, _ := time.Parse(time.RFC3339, entry.Timestamp)
		return rest[:end], ts
	}
	return "", time.Time{}
}

// ultracodeMarkerStale reports whether a marker written at ts predates the
// owning claude process started at ccStart (unix seconds). Session-scoped
// ultracode lives in CC process memory and does not survive a restart, so a
// marker older than the process belongs to a previous run of the session.
func ultracodeMarkerStale(ts time.Time, ccStart int64) bool {
	return ccStart > 0 && !ts.IsZero() && ts.Unix() < ccStart
}

// resolveEffortLevel upgrades an xhigh level to ultracode when the
// transcript's most recent /effort entry set ultracode in the current run.
func resolveEffortLevel(level, transcriptPath string) string {
	if !strings.EqualFold(level, "xhigh") || transcriptPath == "" {
		return level
	}
	data, err := readFileTail(transcriptPath, transcriptTailBytes)
	if err != nil {
		return level
	}
	marker, ts := lastEffortChange(data)
	if marker != "ultracode" || ultracodeMarkerStale(ts, ccStartUnix()) {
		return level
	}
	return "ultracode"
}

// ccPID returns the pid of the claude process owning this statusline, found
// by walking the parent tree. Returns 0 if it can't be determined.
func ccPID() int {
	pid := os.Getppid()
	for i := 0; i < 6 && pid > 1; i++ {
		comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		if err != nil {
			return 0
		}
		exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if strings.TrimSpace(string(comm)) == "claude" || strings.Contains(exe, "/claude/") {
			return pid
		}
		pid = readPPID(pid)
	}
	return 0
}

// ccStartUnix returns the start time (unix seconds) of the claude process
// owning this statusline, or 0 if it can't be determined.
func ccStartUnix() int64 {
	if pid := ccPID(); pid > 0 {
		return processStartUnix(pid)
	}
	return 0
}

// processStartUnix converts /proc/<pid>/stat starttime (clock ticks since
// boot, USER_HZ=100) plus /proc/stat btime into wall-clock unix seconds.
func processStartUnix(pid int) int64 {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	ticks := parseStarttimeTicks(string(stat))
	sys, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	btime := parseBtime(string(sys))
	if ticks <= 0 || btime <= 0 {
		return 0
	}
	return btime + ticks/100
}

// parseStarttimeTicks extracts field 22 (starttime) from /proc/<pid>/stat.
// The comm field (2) can contain spaces and parentheses, so fields are
// counted after the last ')'.
func parseStarttimeTicks(stat string) int64 {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0
	}
	fields := strings.Fields(stat[i+1:])
	if len(fields) < 20 {
		return 0
	}
	var ticks int64
	fmt.Sscanf(fields[19], "%d", &ticks)
	return ticks
}

// parseBtime extracts the boot time (unix seconds) from /proc/stat.
func parseBtime(procStat string) int64 {
	for _, line := range strings.Split(procStat, "\n") {
		if rest, ok := strings.CutPrefix(line, "btime "); ok {
			var b int64
			fmt.Sscanf(rest, "%d", &b)
			return b
		}
	}
	return 0
}

func readFileTail(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() > n {
		if _, err := f.Seek(st.Size()-n, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(f)
}

func modelDisplay(name string) string {
	if name == "" {
		return ""
	}
	name = strings.TrimSuffix(name, " (default)")
	name = strings.ReplaceAll(name, " (1M context)", " (1M)")
	return name
}

// ==== SECTION: CTX ====

func contextPct(usedPct float64) float64 {
	return usedPct / 0.8
}

func contextDisplay(usedPct float64) string {
	return fmt.Sprintf("Ctx: %.0f%%", contextPct(usedPct))
}

// ==== SECTION: GIT ====

const gitBranchIcon = "" // Nerd Font branch glyph

// gitStatusTimeout bounds the porcelain call. `-uall` enumerates every untracked
// file, so a repo with a huge untracked tree (un-ignored build/data dir) can take
// seconds; without a ceiling the whole statusline blocks and never renders. On
// timeout we keep the branch (fetched first, instant) and drop the dirty counts.
const gitStatusTimeout = 1 * time.Second

// gitStatusUnknownMarker is appended after the branch when status couldn't be
// computed within gitStatusTimeout — signals "counts unknown", not "clean".
const gitStatusUnknownMarker = "…"

func parsePorcelain(raw string) (untracked, modified, deleted int) {
	for _, line := range strings.Split(raw, "\n") {
		if len(line) < 2 {
			continue
		}
		xy := line[:2]
		if xy == "??" {
			untracked++
			continue
		}
		// rename / copy entries (R/C) ignored entirely
		if xy[0] == 'R' || xy[0] == 'C' {
			continue
		}
		hasM := xy[0] == 'M' || xy[1] == 'M'
		hasD := xy[0] == 'D' || xy[1] == 'D'
		if hasM {
			modified++
		}
		if hasD {
			deleted++
		}
	}
	return
}

func formatGit(branch string, untracked, modified, deleted int, statusOK bool) string {
	if branch == "" {
		return ""
	}
	out := gitBranchIcon + " " + branch
	if !statusOK {
		return out + " " + gitStatusUnknownMarker
	}
	if untracked > 0 {
		out += fmt.Sprintf(" ?%d", untracked)
	}
	if modified > 0 {
		out += fmt.Sprintf(" ~%d", modified)
	}
	if deleted > 0 {
		out += fmt.Sprintf(" -%d", deleted)
	}
	return out
}

// runGitInfo fetches branch + porcelain. Returns ("", …, false) if not in a repo.
// statusOK is false when the porcelain call errored or timed out (see
// gitStatusTimeout) — the counts are then meaningless and callers show a marker.
func runGitInfo(cwd string) (branch string, untracked, modified, deleted int, statusOK bool) {
	bb, err := exec.Command("git", "-C", cwd, "branch", "--show-current").Output()
	if err != nil {
		return "", 0, 0, 0, false
	}
	branch = strings.TrimSpace(string(bb))
	if branch == "" {
		// detached HEAD or empty repo — try short SHA
		ss, err := exec.Command("git", "-C", cwd, "rev-parse", "--short", "HEAD").Output()
		if err == nil {
			branch = strings.TrimSpace(string(ss))
		}
	}
	// --no-optional-locks status is read-only and takes no index.lock, so the
	// SIGKILL exec.CommandContext sends on timeout leaves nothing to clean up.
	ctx, cancel := context.WithTimeout(context.Background(), gitStatusTimeout)
	defer cancel()
	pb, err := exec.CommandContext(ctx, "git", "-C", cwd, "--no-optional-locks", "status", "--porcelain=v1", "-uall").Output()
	if err != nil {
		return branch, 0, 0, 0, false
	}
	u, m, d := parsePorcelain(string(pb))
	return branch, u, m, d, true
}

// ==== SECTION: SEGMENT RENDERERS ====

func renderPathSegment(cwd string) string {
	home := os.Getenv("HOME")
	displayed := substituteHome(cwd, home)
	// CC's TUI renders the statusline inside a gray-styled container and
	// treats `\x1b[0m` / `\x1b[39m` (default fg) as "inherit container" —
	// so we have to pick an explicit color. Bright white tracks most
	// terminal default fg themes closely.
	return colorize(fitPath(displayed), colorDefaultFg)
}

func renderGitSegment(branch string, untracked, modified, deleted int, statusOK bool) string {
	raw := formatGit(branch, untracked, modified, deleted, statusOK)
	if raw == "" {
		return ""
	}
	return colorize(raw, colorLightYellow)
}

func renderModelSegment(name string) string {
	return colorize(modelDisplay(name), colorClaudeBold)
}

// modelHasNoEffort returns true for models that don't support effort levels.
func modelHasNoEffort(model string) bool {
	return strings.Contains(model, "Haiku")
}

func renderEffortSegment(level, model string) string {
	if modelHasNoEffort(model) {
		return ""
	}
	return colorize(effortDisplay(level), colorLightBlack)
}

// pctColor returns the threshold color for a usage percentage:
// red at >= 95, yellow at >= 80, otherwise the dim default.
func pctColor(pct float64) string {
	switch {
	case pct >= 95:
		return colorLightRed
	case pct >= 80:
		return colorLightYellow
	default:
		return colorLightBlack
	}
}

func renderContextSegment(usedPct float64) string {
	pct := contextPct(usedPct)
	return colorize("Ctx: ", colorLightBlack) +
		colorize(fmt.Sprintf("%.0f%%", pct), pctColor(pct))
}

func renderSessionSegment(pct float64, resetsAt int64) string {
	if resetsAt == 0 {
		return colorize("Session: -%", colorLightBlack)
	}
	bar := renderBar(pct, 16)
	return colorize(fmt.Sprintf("Session: [%s] ", bar), colorLightBlack) +
		colorize(fmt.Sprintf("%.1f%%", pct), pctColor(pct))
}

func renderResetSegment(resetsAt int64, now int64) string {
	if resetsAt == 0 {
		return colorize("Reset: -", colorLightBlack)
	}
	remain := resetsAt - now
	if remain < 0 {
		remain = 0
	}
	return colorize("Reset: "+formatDuration(remain), colorLightBlack)
}

func renderVersionSegment(version string) string {
	if version == "" {
		return ""
	}
	return colorize("v"+version, colorLightBlack)
}

// renderAccountSegment shows a badge when the session authenticates via
// CLAUDE_CODE_OAUTH_TOKEN (the claude-work company-account wrapper). The
// normal /login (personal) account shows nothing — absence means personal.
// tokenSet mirrors detection (see ccHasWorkToken) so the renderer stays pure.
func renderAccountSegment(tokenSet bool) string {
	if !tokenSet {
		return ""
	}
	return colorize("WORK", colorCyanBold)
}

// workTokenEnvPrefix is the auth override env var the claude-work wrapper
// injects, as it appears in a NUL-separated /proc environ block.
const workTokenEnvPrefix = "CLAUDE_CODE_OAUTH_TOKEN="

// envHasWorkToken reports whether a NUL-separated environ block sets the work
// token to a non-empty value.
func envHasWorkToken(environ []byte) bool {
	for _, kv := range bytes.Split(environ, []byte{0}) {
		if bytes.HasPrefix(kv, []byte(workTokenEnvPrefix)) && len(kv) > len(workTokenEnvPrefix) {
			return true
		}
	}
	return false
}

// ccHasWorkToken reports whether the owning claude process was launched with
// CLAUDE_CODE_OAUTH_TOKEN. CC scrubs the variable from child environments
// (including this statusline's), so our own env stays empty even in a work
// session — the truth lives in /proc/<claude-pid>/environ, the immutable
// exec-time snapshot, readable because we run as the same user. Own env is
// still checked first as a fallback for direct/manual runs.
func ccHasWorkToken() bool {
	if os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != "" {
		return true
	}
	pid := ccPID()
	if pid <= 0 {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return false
	}
	return envHasWorkToken(data)
}

func joinSegments(parts []string) string {
	sep := colorize(" │ ", colorLightBlack)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

// visibleWidth returns the rune count of s ignoring ANSI escape sequences
// (`\x1b[...<letter>`). CJK / wide characters are counted as 1 — accept the
// minor misalignment to keep the implementation dependency-free.
func visibleWidth(s string) int {
	n := 0
	inEscape := false
	for _, r := range s {
		if inEscape {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				inEscape = false
			}
			continue
		}
		if r == 0x1b {
			inEscape = true
			continue
		}
		n++
	}
	return n
}

// ccFrameMargin is the number of columns CC's TUI reserves around the
// statusline content (left + right gutter). Without this offset, right-
// aligning to the full terminal width pushes the trailing segment past CC's
// clip region and it shows up truncated as `…`. Empirically 4 (2 left + 2
// right) — bump it if the trailing segment still gets clipped.
const ccFrameMargin = 4

// widthFromPath ioctls TIOCGWINSZ on the given path and returns col, or 0.
func widthFromPath(p string) int {
	f, err := os.Open(p)
	if err != nil {
		return 0
	}
	defer f.Close()
	var ws struct {
		Row, Col, Xpixel, Ypixel uint16
	}
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		f.Fd(),
		syscall.TIOCGWINSZ,
		uintptr(unsafe.Pointer(&ws)),
	)
	if errno != 0 {
		return 0
	}
	return int(ws.Col)
}

// widthFromProcFD walks fd 0/1/2 of pid looking for a TTY symlink target,
// then queries its size.
func widthFromProcFD(pid int) int {
	for _, fd := range []string{"0", "1", "2"} {
		target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, fd))
		if err != nil {
			continue
		}
		if strings.HasPrefix(target, "/dev/pts/") || target == "/dev/tty" {
			if w := widthFromPath(target); w > 0 {
				return w
			}
		}
	}
	return 0
}

// readPPID parses /proc/<pid>/status for the PPid: field.
func readPPID(pid int) int {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "PPid:") {
			var ppid int
			fmt.Sscanf(line, "PPid: %d", &ppid)
			return ppid
		}
	}
	return 0
}

// parsePSPidTTY parses `ps -o ppid=,tty=` output ("  501 ttys004\n") into
// the parent pid and tty device path. A process without a controlling
// terminal prints "??" (some ps builds: "?" or "-") in the TT column —
// that maps to an empty path.
func parsePSPidTTY(out string) (ppid int, ttyPath string) {
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return 0, ""
	}
	fmt.Sscanf(fields[0], "%d", &ppid)
	switch fields[1] {
	case "??", "?", "-":
		return ppid, ""
	}
	return ppid, "/dev/" + fields[1]
}

// psPidTTY is the no-procfs (macOS) equivalent of readPPID+widthFromProcFD:
// one ps(1) call yields both the parent pid and the controlling terminal.
func psPidTTY(pid int) (ppid int, ttyPath string) {
	out, err := exec.Command("ps", "-o", "ppid=,tty=", "-p", fmt.Sprintf("%d", pid)).Output()
	if err != nil {
		return 0, ""
	}
	return parsePSPidTTY(string(out))
}

// termWidth returns the terminal column count. CC ≥2.1.139 often spawns the
// statusline subprocess via setsid (no controlling TTY), so /dev/tty fails.
// Fallback: walk parent process tree until we find one holding a TTY
// (typically CC itself), then ioctl that. On Linux the walk reads /proc;
// where there is no procfs (macOS) it shells out to ps(1) per ancestor.
func termWidth() int {
	if w := widthFromPath("/dev/tty"); w > 0 {
		return w
	}
	pid := os.Getppid()
	for i := 0; i < 6 && pid > 1; i++ {
		if w := widthFromProcFD(pid); w > 0 {
			return w
		}
		if next := readPPID(pid); next > 0 {
			pid = next
			continue
		}
		ppid, ttyPath := psPidTTY(pid)
		if ttyPath != "" {
			if w := widthFromPath(ttyPath); w > 0 {
				return w
			}
		}
		pid = ppid
	}
	return 0
}

// alignRight glues right flush to column totalWidth, padding with spaces.
// If width is unknown (<=0) or there's no room, falls back to a single
// space gap so version still appears.
func alignRight(left, right string, totalWidth int) string {
	if right == "" {
		return left
	}
	used := visibleWidth(left) + visibleWidth(right)
	if totalWidth <= 0 || used > totalWidth {
		return left + " " + right
	}
	return left + strings.Repeat(" ", totalWidth-used) + right
}

// ==== SECTION: MAIN ====

func main() {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintln(os.Stderr, "panic:", r)
		}
		os.Exit(0)
	}()

	in, err := parseInput(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "parse stdin:", err)
		return
	}

	gitBranch, gitU, gitM, gitD, gitOK := runGitInfo(in.Workspace.CurrentDir)

	pathSeg := renderPathSegment(in.Workspace.CurrentDir)
	gitSeg := renderGitSegment(gitBranch, gitU, gitM, gitD, gitOK)
	modelSeg := renderModelSegment(in.Model.DisplayName)
	effortSeg := renderEffortSegment(resolveEffortLevel(in.Effort.Level, in.TranscriptPath), in.Model.DisplayName)
	ctxSeg := renderContextSegment(in.ContextWindow.UsedPercentage)
	sessSeg := renderSessionSegment(in.RateLimits.FiveHour.UsedPercentage, in.RateLimits.FiveHour.ResetsAt)
	resetSeg := renderResetSegment(in.RateLimits.FiveHour.ResetsAt, time.Now().Unix())
	versionSeg := renderVersionSegment(in.Version)
	accountSeg := renderAccountSegment(ccHasWorkToken())

	// Path + git share a "where am I" unit — glue with a space, no separator.
	pathGitSeg := pathSeg
	if gitSeg != "" {
		pathGitSeg += " " + gitSeg
	}

	left := joinSegments([]string{pathGitSeg, modelSeg, effortSeg, ctxSeg, sessSeg, resetSeg})
	right := joinSegments([]string{accountSeg, versionSeg})
	width := termWidth() - ccFrameMargin
	out := alignRight(left, right, width)
	fmt.Print(out)
}
