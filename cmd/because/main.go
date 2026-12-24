// because surfaces known causes at the moment their symptom appears.
//
// The table (~/.claude/because.tsv, or $BECAUSE_FILE) holds one row per known cause, keyed by the
// text an agent will actually see: an error string in tool output, a token name in a command, a
// premise phrase in a reply. As a Claude Code hook it matches each row against that text and
// injects the cause, framed as a hypothesis with the command that confirms it. Rows expire, and
// `because review` retires the ones whose check no longer holds.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// version is set by `make` from the git tag; a `go install …@vX.Y.Z` build reads it from the module.
var version = "dev"

func versionString() string {
	if version == "dev" {
		if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			return bi.Main.Version
		}
	}
	return version
}

const (
	maxHits     = 3
	maxHaystack = 64 * 1024
	checkLimit  = 20 * time.Second
	seenLife    = 14 * 24 * time.Hour
	maxRowChars = 800
	maxActive   = 500
	maxMessage  = 9000
	loudWindow  = 30 * 24 * time.Hour
	loudAfter   = 10 // distinct days within loudWindow
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "hook":
		err = runHook(os.Stdin, os.Stdout, time.Now())
	case "review":
		err = runReview(os.Stdout, len(os.Args) > 2 && os.Args[2] == "--apply", time.Now())
	case "lint":
		err = runLint(os.Stdout, time.Now())
	case "match":
		if len(os.Args) != 4 {
			err = fmt.Errorf("usage: because match <in|out|reply> <text>")
			break
		}
		err = runMatch(os.Stdout, os.Args[2], os.Args[3], time.Now())
	case "add":
		err = runAdd(os.Stdout, os.Args[2:], os.Stdin)
	case "path":
		fmt.Println(tablePath())
	case "--version", "version":
		fmt.Println(versionString())
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "because:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: because <command>
  hook              Claude Code hook: reads the event JSON on stdin (PreToolUse, PostToolUse, PostToolUseFailure, Stop, SessionStart)
  review [--apply]  run each active row's check; list (or with --apply, retire) rows that lapsed or no longer hold
  lint              parse the table and report its rows
  match WHERE TEXT  show which rows TEXT would surface (WHERE is in, out or reply)
  add ID MATCH WHERE CAUSE SINCE UNTIL CHECK SOURCE
                    insert a row above the resolved marker (or pass one tab-separated row on stdin)
  path              print the table's path`)
}

func tablePath() string {
	if p := os.Getenv("BECAUSE_FILE"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "because.tsv")
}

func load() (*Table, error) {
	f, err := os.Open(tablePath())
	if err != nil {
		return nil, err
	}
	defer f.Close()
	t, err := Parse(f)
	if err == nil && len(t.Stranded) > 0 {
		fmt.Fprintf(warnOut, "because: %d row(s) below %q look live but never match: %s; move them above it\n", len(t.Stranded), resolvedMarker, t.StrandedLines())
	}
	return t, err
}

// warnOut is where load reports stranded rows; a variable so tests can read it.
var warnOut io.Writer = os.Stderr

type hookInput struct {
	Event          string          `json:"hook_event_name"`
	SessionID      string          `json:"session_id"`
	AgentID        string          `json:"agent_id"` // set when a subagent made the call; session_id is its parent's
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolResponse   json.RawMessage `json:"tool_response"`
	Error          json.RawMessage `json:"error"`  // PostToolUseFailure: the failed call's output
	Source         string          `json:"source"` // SessionStart: startup, resume, clear or compact
	TranscriptPath string          `json:"transcript_path"`
	StopHookActive bool            `json:"stop_hook_active"`
}

// seenKey names the context whose shown rows are tracked. A subagent shares its parent's session id
// but not its context, so each keeps its own.
func (h hookInput) seenKey() string {
	if h.SessionID == "" || h.AgentID == "" {
		return h.SessionID
	}
	return h.SessionID + "-" + h.AgentID
}

// runHook never fails the session: a broken table or unreadable input is reported on stderr and at
// SessionStart, and the tool call goes ahead.
func runHook(in io.Reader, out io.Writer, now time.Time) error {
	var h hookInput
	if err := json.NewDecoder(in).Decode(&h); err != nil {
		fmt.Fprintln(os.Stderr, "because: bad hook input:", err)
		return nil
	}
	if h.Event == "SessionStart" && h.Source == "compact" {
		forgetSeen(h.seenKey())
	}
	t, err := load()
	if err != nil {
		if h.Event == "SessionStart" && !os.IsNotExist(err) {
			emitContext(out, h.Event, fmt.Sprintf("because: the known-causes table at %s does not parse, so nothing in it will surface: %v", tablePath(), err))
		} else {
			fmt.Fprintln(os.Stderr, "because:", err)
		}
		return nil
	}
	switch h.Event {
	case "SessionStart":
		sweepSeen(now)
		compactHits(now)
		hits, recent := loadHits(), recentDays(now)
		lapsed, quiet, loud := 0, 0, 0
		for _, r := range t.Active {
			switch {
			case r.Lapsed(now):
				lapsed++
			case r.Quiet(hits[r.ID], now):
				quiet++
			case isLoud(r, recent):
				loud++
			}
		}
		var parts []string
		if lapsed > 0 {
			parts = append(parts, fmt.Sprintf("%d known-cause row(s) are past their until date and no longer surface", lapsed))
		}
		if quiet > 0 {
			parts = append(parts, fmt.Sprintf("%d open row(s) have not surfaced in %d days", quiet, int(quietLife.Hours()/24)))
		}
		if loud > 0 {
			parts = append(parts, fmt.Sprintf("%d row(s) surfaced on more than %d of the last 30 days", loud, loudAfter))
		}
		if len(parts) > 0 {
			emitContext(out, h.Event, "because: "+strings.Join(parts, "; ")+". Run `because review` to retire, renew or date them.")
		}
	case "PreToolUse":
		input := haystack(h.ToolInput)
		if touchesTable(h.ToolInput) || t.Skip(h.ToolName, input) {
			return nil
		}
		hits := unseen(h.seenKey(), t.Hits("in", input, now), now)
		if len(hits) > 0 {
			emitContext(out, h.Event, render(hits, "This tool call names something with a known cause."))
		}
	case "PostToolUse", "PostToolUseFailure":
		if touchesTable(h.ToolInput) || t.Skip(h.ToolName, haystack(h.ToolInput)) {
			return nil
		}
		// A call that failed, such as a command that exits non-zero, has an error and no response.
		output := h.ToolResponse
		if h.Event == "PostToolUseFailure" {
			output = h.Error
		}
		hits := unseen(h.seenKey(), t.Hits("out", haystack(output), now), now)
		if len(hits) > 0 {
			emitContext(out, h.Event, render(hits, "That output matches a known cause."))
		}
	case "Stop":
		if h.StopHookActive || h.TranscriptPath == "" {
			return nil
		}
		text, err := lastTurnText(h.TranscriptPath)
		if err != nil || text == "" {
			return nil
		}
		hits := unseen(h.seenKey(), t.Hits("reply", prose(text), now), now)
		if len(hits) > 0 {
			msg := render(hits, "Your reply rests on a premise with a recorded correction.") +
				"\nRevise the reply if the correction applies; if it doesn't, stop as you were."
			return json.NewEncoder(out).Encode(map[string]string{"decision": "block", "reason": msg})
		}
	}
	return nil
}

func emitContext(out io.Writer, event, msg string) {
	_ = json.NewEncoder(out).Encode(map[string]any{
		"hookSpecificOutput": map[string]string{"hookEventName": event, "additionalContext": msg},
	})
}

// render frames each row as a hypothesis with the command that tests it, because a remembered cause
// acted on without its check is worse than no memory at all.
func render(rows []Row, lead string) string {
	var b strings.Builder
	b.WriteString(lead + " Treat each as a hypothesis until its check runs:\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "- [%s] since %s: %s", r.ID, r.Since, r.Cause)
		if r.Check != "" {
			fmt.Fprintf(&b, " Confirm with: `%s` (exit 0 = still true).", r.Check)
		}
		if r.Source != "" {
			fmt.Fprintf(&b, " Source: %s.", r.Source)
		}
		b.WriteString("\n")
	}
	s := strings.TrimRight(b.String(), "\n")
	// Claude Code moves hook text over 10,000 characters to a file the agent is not asked to read.
	if len(s) > maxMessage {
		s = s[:maxMessage] + " …"
	}
	return s
}

// touchesTable is true for a call that reads or edits the table itself, whose text matches every
// row's own regex by construction.
func touchesTable(raw json.RawMessage) bool {
	var in struct {
		FilePath string `json:"file_path"`
		Command  string `json:"command"`
	}
	_ = json.Unmarshal(raw, &in)
	p := tablePath()
	return in.FilePath == p || strings.Contains(in.Command, filepath.Base(p)) || strings.HasPrefix(strings.TrimSpace(in.Command), "because ")
}

// haystack flattens a JSON value to the text an agent reads: every string leaf, unescaped, joined
// by newlines in key order, capped at maxHaystack. Matching the raw JSON would see `\"x\"` where the
// agent sees `"x"`.
func haystack(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return capped(string(raw))
	}
	var b strings.Builder
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case string:
			b.WriteString(t)
			b.WriteByte('\n')
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(t[k])
			}
		}
	}
	walk(v)
	return capped(b.String())
}

// capped keeps the head and the tail of a long text, since a build or test log puts its error at
// the end.
func capped(s string) string {
	if len(s) > maxHaystack {
		return s[:maxHaystack/2] + "\n" + s[len(s)-maxHaystack/2:]
	}
	return s
}

// unseen keeps the first maxHits rows this session has not been shown, and records them, so one
// cause surfaces once per session (again after a compaction) rather than on every matching call. A
// subagent counts as its own session: see seenKey. It also stamps each shown row's last-hit date,
// which is what review's quiet check reads.
func unseen(session string, rows []Row, now time.Time) []Row {
	if len(rows) == 0 {
		return nil
	}
	if session == "" {
		return firstUnseen(rows, nil)
	}
	dir := stateDir()
	_ = os.MkdirAll(dir, 0o700)
	// Parallel tool calls run their hooks at once: hold an exclusive lock across the
	// read and the append, or two of them both read "unseen" and both inject.
	f, err := os.OpenFile(filepath.Join(dir, "seen-"+safe(session)), os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return firstUnseen(rows, nil)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err == nil {
		defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}
	seen := map[string]bool{}
	if b, err := io.ReadAll(f); err == nil {
		for _, id := range strings.Fields(string(b)) {
			seen[id] = true
		}
	}
	out := firstUnseen(rows, seen)
	if len(out) > 0 {
		for _, r := range out {
			fmt.Fprintln(f, r.ID)
		}
		recordHits(out, now)
	}
	return out
}

// forgetSeen empties a session's seen file, so its rows can surface again. Compaction replaces the
// messages that carried them with a summary that may not mention them.
func forgetSeen(session string) {
	if session == "" {
		return
	}
	_ = os.Truncate(filepath.Join(stateDir(), "seen-"+safe(session)), 0)
}

// firstUnseen keeps up to maxHits rows whose id is not in seen.
func firstUnseen(rows []Row, seen map[string]bool) []Row {
	var out []Row
	for _, r := range rows {
		if !seen[r.ID] && len(out) < maxHits {
			out = append(out, r)
		}
	}
	return out
}

// isLoud reports a row that surfaced on more than loudAfter days within loudWindow, which
// usually means its match is wider than its cause. `never` rows are exempt: that is how a row whose
// error genuinely recurs opts out.
func isLoud(r Row, recent map[string]int) bool {
	return r.Until != "never" && recent[r.ID] > loudAfter
}

func hitsPath() string { return filepath.Join(stateDir(), "hits.tsv") }

// readHits returns the hit log: one "id<TAB>YYYY-MM-DD" line each time a row surfaced.
func readHits() [][2]string {
	b, err := os.ReadFile(hitsPath())
	if err != nil {
		return nil
	}
	var out [][2]string
	for _, line := range strings.Split(string(b), "\n") {
		if id, day, ok := strings.Cut(line, "\t"); ok {
			out = append(out, [2]string{id, day})
		}
	}
	return out
}

// loadHits returns the last date each row surfaced, as id → YYYY-MM-DD.
func loadHits() map[string]string {
	m := map[string]string{}
	for _, h := range readHits() {
		if h[1] > m[h[0]] {
			m[h[0]] = h[1]
		}
	}
	return m
}

// recentDays counts, per row, the distinct days it surfaced on during the last loudWindow. Days,
// not sessions, so parallel sessions on one day count once.
func recentDays(now time.Time) map[string]int {
	from := now.Add(-loudWindow).Format(dateLayout)
	seen := map[[2]string]bool{}
	m := map[string]int{}
	for _, h := range readHits() {
		if h[1] >= from && !seen[h] {
			seen[h] = true
			m[h[0]]++
		}
	}
	return m
}

func recordHits(rows []Row, now time.Time) {
	f, err := os.OpenFile(hitsPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	for _, r := range rows {
		fmt.Fprintf(f, "%s\t%s\n", r.ID, now.Format(dateLayout))
	}
}

// compactHits drops log lines older than loudWindow, keeping each row's latest so quiet is still
// measured from it.
func compactHits(now time.Time) {
	hits := readHits()
	if len(hits) == 0 {
		return
	}
	from := now.Add(-loudWindow).Format(dateLayout)
	last := loadHits()
	var b strings.Builder
	kept := map[string]bool{}
	for _, h := range hits {
		if h[1] >= from || (h[1] == last[h[0]] && !kept[h[0]]) {
			kept[h[0]] = true
			fmt.Fprintf(&b, "%s\t%s\n", h[0], h[1])
		}
	}
	tmp := hitsPath() + ".tmp"
	if os.WriteFile(tmp, []byte(b.String()), 0o600) == nil {
		_ = os.Rename(tmp, hitsPath())
	}
}

// sweepSeen removes per-session seen files untouched for seenLife, so the state directory does not
// grow by one file per session forever.
func sweepSeen(now time.Time) {
	paths, _ := filepath.Glob(filepath.Join(stateDir(), "seen-*"))
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil && now.Sub(fi.ModTime()) > seenLife {
			_ = os.Remove(p)
		}
	}
}

func stateDir() string {
	if d := os.Getenv("BECAUSE_STATE_DIR"); d != "" {
		return d
	}
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "because")
}

func safe(s string) string {
	if s == "" {
		return "nosession"
	}
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == '.' {
			return '_'
		}
		return r
	}, s)
}

// Transcripts run to several GB, so the last turn is read from the end of the file: a window of
// tailStart bytes, quadrupled until it holds a real user prompt, and never past tailMax. A window
// that stops short of any prompt yields the assistant text it does hold.
const (
	tailStart = 4 << 20
	tailMax   = 256 << 20
)

// lastTurnText returns the assistant text written since the last real user prompt (a prompt, not a
// tool result).
func lastTurnText(path string) (string, error) {
	return lastTurnTextWindow(path, tailStart, tailMax)
}

func lastTurnTextWindow(path string, window, max int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	for {
		lines, whole, err := readTail(f, fi.Size(), window)
		if err != nil {
			return "", err
		}
		// Walk back to the newest prompt; its line and everything after it is the turn.
		first := -1
		for i := len(lines) - 1; i >= 0; i-- {
			if isPrompt, _ := turnEntry(lines[i]); isPrompt {
				first = i
				break
			}
		}
		if first < 0 && !whole && window < max {
			window *= 4
			continue
		}
		var parts []string
		for _, l := range lines[max0(first):] {
			if isPrompt, texts := turnEntry(l); !isPrompt {
				parts = append(parts, texts...)
			}
		}
		return strings.Join(parts, "\n"), nil
	}
}

func max0(i int) int {
	if i < 0 {
		return 0
	}
	return i
}

// readTail returns the complete lines in the last window bytes of the file, dropping a partial
// first line. whole reports that the window reached the start of the file.
func readTail(f *os.File, size, window int64) (lines [][]byte, whole bool, err error) {
	start := size - window
	if start < 0 {
		start = 0
	}
	buf := make([]byte, size-start)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return nil, false, err
	}
	if start > 0 {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			return nil, false, nil
		}
		buf = buf[i+1:]
	}
	for _, l := range bytes.Split(buf, []byte{'\n'}) {
		if len(l) > 0 {
			lines = append(lines, l)
		}
	}
	return lines, start == 0, nil
}

// turnEntry classifies one transcript line: a user prompt (string content or a text part, not a
// tool result), or an assistant entry with its text parts.
func turnEntry(line []byte) (isPrompt bool, texts []string) {
	type part struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	var e struct {
		Type    string `json:"type"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil {
		return false, nil
	}
	c := e.Message.Content
	switch e.Type {
	case "user":
		var s string
		if json.Unmarshal(c, &s) == nil {
			return true, nil
		}
		var ps []part
		if json.Unmarshal(c, &ps) == nil {
			for _, p := range ps {
				if p.Type == "text" {
					return true, nil
				}
			}
		}
	case "assistant":
		var ps []part
		if json.Unmarshal(c, &ps) == nil {
			for _, p := range ps {
				if p.Type == "text" {
					texts = append(texts, p.Text)
				}
			}
		}
	}
	return false, texts
}

// prose drops fenced blocks and inline code spans, so a quoted log line or command never counts as
// the reply asserting it.
func prose(text string) string {
	var b strings.Builder
	fenced := false
	for _, line := range strings.Split(text, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		in := false
		for _, r := range line {
			if r == '`' {
				in = !in
				continue
			}
			if !in {
				b.WriteRune(r)
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func runLint(out io.Writer, now time.Time) error {
	save := warnOut
	warnOut = io.Discard // lint fails on stranded rows below, so skip the duplicate warning
	t, err := load()
	warnOut = save
	if err != nil {
		return err
	}
	ids := map[string]int{}
	for _, r := range append(append([]Row{}, t.Active...), t.Resolved...) {
		if prev, ok := ids[r.ID]; ok {
			return fmt.Errorf("line %d: id %q already used on line %d", r.Line, r.ID, prev)
		}
		ids[r.ID] = r.Line
	}
	hits, recent := loadHits(), recentDays(now)
	for _, r := range t.Active {
		state := "active"
		switch {
		case r.Lapsed(now):
			state = "LAPSED"
		case r.Quiet(hits[r.ID], now):
			state = "QUIET"
		case isLoud(r, recent):
			state = "LOUD"
		}
		fmt.Fprintf(out, "%-6s %-24s %-5s until %-10s last hit %s\n", state, r.ID, r.Where, expiryText(r), orNone(hits[r.ID]))
	}
	fmt.Fprintf(out, "%d active, %d resolved\n", len(t.Active), len(t.Resolved))
	for _, r := range t.Active {
		if n := len(r.Cause) + len(r.Check) + len(r.Source); n > maxRowChars {
			fmt.Fprintf(out, "warning: %s injects %d characters; keep a row under %d so three fit well inside one hook message\n", r.ID, n, maxRowChars)
		}
	}
	if len(t.Stranded) > 0 {
		return fmt.Errorf("%d row(s) below %q are not marked resolved and never match: %s; move them above the %q line", len(t.Stranded), resolvedMarker, t.StrandedLines(), resolvedMarker)
	}
	if len(t.Active) > maxActive {
		fmt.Fprintf(out, "warning: %d active rows; every hooked call parses all of them; retire rows that no longer earn a place past %d\n", len(t.Active), maxActive)
	}
	return nil
}

func runMatch(out io.Writer, where, text string, now time.Time) error {
	t, err := load()
	if err != nil {
		return err
	}
	if where == "reply" {
		text = prose(text)
	}
	hits := t.Hits(where, text, now)
	if len(hits) == 0 {
		fmt.Fprintln(out, "no row matches")
		return nil
	}
	fmt.Fprintln(out, render(hits, "Matches:"))
	return nil
}

type verdict struct {
	row    Row
	retire bool
	quiet  bool
	loud   bool
	why    string
}

// runReview runs every active row's check. A row retires when its until date has passed or its
// check exits non-zero; a check that cannot run (timeout, missing binary) is reported and the row
// kept, since "could not test" is not "no longer true".
func runReview(out io.Writer, apply bool, now time.Time) error {
	t, err := load()
	if err != nil {
		return err
	}
	hits, recent := loadHits(), recentDays(now)
	var vs []verdict
	for _, r := range t.Active {
		v := verdict{row: r}
		quiet := r.Quiet(hits[r.ID], now)
		switch {
		case r.Lapsed(now):
			v.retire, v.why = true, "past until "+r.Expiry().Format(dateLayout)
		case r.Check != "":
			code, err := runCheck(r.Check)
			switch {
			case err != nil:
				v.why = "check could not run: " + err.Error()
			case code != 0:
				v.retire, v.why = true, fmt.Sprintf("check exited %d", code)
			default:
				v.why = "check holds"
			}
		default:
			v.why = "no check; in force until " + expiryText(r)
		}
		if quiet && !v.retire {
			v.quiet = true
			v.why += fmt.Sprintf("; quiet: no hit since %s", orNone(hits[r.ID]))
		}
		if isLoud(r, recent) && !v.retire {
			v.loud = true
			v.why += fmt.Sprintf("; loud: surfaced on %d of the last %d days", recent[r.ID], int(loudWindow.Hours()/24))
		}
		vs = append(vs, v)
	}
	retiring, quiet, loud := 0, 0, 0
	for _, v := range vs {
		mark := "keep  "
		if v.quiet {
			mark, quiet = "QUIET ", quiet+1
		}
		if v.loud {
			mark, loud = "LOUD  ", loud+1
		}
		if v.retire {
			mark, retiring = "RETIRE", retiring+1
		}
		fmt.Fprintf(out, "%s %-24s %s\n", mark, v.row.ID, v.why)
	}
	if quiet > 0 {
		fmt.Fprintf(out, "%d open row(s) quiet for %d days. Each still matches; give it an until date, `never`, or a failing check, or move it under %q yourself.\n", quiet, int(quietLife.Hours()/24), resolvedMarker)
	}
	if loud > 0 {
		fmt.Fprintf(out, "%d row(s) loud. Check each match is as narrow as its cause; mark a row whose error genuinely recurs `never`.\n", loud)
	}
	if retiring == 0 || !apply {
		if retiring > 0 {
			fmt.Fprintf(out, "%d row(s) would retire; rerun with --apply to move them under %q.\n", retiring, resolvedMarker)
		}
		return nil
	}
	return retire(t, vs, now)
}

func expiryText(r Row) string {
	switch {
	case r.Until == "":
		return "open"
	case r.Until == "never":
		return "never"
	}
	return r.Until
}

func orNone(day string) string {
	if day == "" {
		return "none"
	}
	return day
}

func runCheck(cmd string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), checkLimit)
	defer cancel()
	c := exec.CommandContext(ctx, "sh", "-c", cmd)
	// nil Stdout and Stderr go to the null device with no pipe, so a check that leaves a background
	// process running cannot hold Wait open past the timeout.
	c.Stdout, c.Stderr = nil, nil
	c.WaitDelay = time.Second
	c.Dir, _ = os.UserHomeDir()
	err := c.Run()
	if ctx.Err() != nil {
		return -1, fmt.Errorf("timed out after %s", checkLimit)
	}
	if ee, ok := err.(*exec.ExitError); ok {
		if ee.ExitCode() == 127 {
			return -1, fmt.Errorf("command not found")
		}
		return ee.ExitCode(), nil
	}
	return 0, err
}

// retire rewrites the table with each retiring row moved under the resolved marker, its source
// stamped with the date and reason. Everything else keeps its place.
func retire(t *Table, vs []verdict, now time.Time) error {
	gone := map[int]string{}
	for _, v := range vs {
		if v.retire {
			gone[v.row.Line] = v.why
		}
	}
	var keep, moved []string
	hasMarker := false
	for i, line := range t.Lines {
		if why, ok := gone[i+1]; ok {
			f := strings.Split(line, "\t")
			f[len(f)-1] = strings.TrimSpace(f[len(f)-1]) + fmt.Sprintf(" · resolved %s (%s)", now.Format(dateLayout), why)
			moved = append(moved, strings.Join(f, "\t"))
			continue
		}
		if strings.EqualFold(strings.TrimSpace(line), resolvedMarker) {
			hasMarker = true
		}
		keep = append(keep, line)
	}
	if !hasMarker {
		keep = append(keep, "", resolvedMarker)
	}
	keep = append(keep, moved...)
	var buf bytes.Buffer
	buf.WriteString(strings.Join(keep, "\n") + "\n")
	if _, err := Parse(bytes.NewReader(buf.Bytes())); err != nil {
		return fmt.Errorf("rewritten table would not parse, left unchanged: %w", err)
	}
	// Write through a symlink (a table kept in a dotfiles repo) rather than replacing it, and keep
	// the file's mode.
	p, err := filepath.EvalSymlinks(tablePath())
	if err != nil {
		return err
	}
	unlock, err := lockTable(p)
	if err != nil {
		return err
	}
	defer unlock()
	// A row added while the checks ran would be lost by writing the table read before them.
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	current, err := Parse(f)
	f.Close()
	if err != nil || !slices.Equal(current.Lines, t.Lines) {
		return fmt.Errorf("the table changed while review ran, left unchanged; rerun review --apply")
	}
	return writeTable(p, buf.Bytes())
}
