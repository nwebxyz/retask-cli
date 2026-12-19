package sandbox

import (
	"context"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

// ansiRE matches CSI escape sequences (colors, cursor moves, screen clears) and
// OSC sequences (e.g. window-title sets) so they can be stripped before
// character-class normalization — otherwise their trailing letters/digits
// (e.g. the "1m" in "\x1b[1m") would survive as spurious text. The rendered
// screen from the emulator is already plain text, but stripping is cheap and
// keeps normalize robust to any residual sequences.
var ansiRE = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]|\x1b\\][^\x07]*\x07")

// Keystrokes written to the PTY to drive an agent's arrow-key menu.
const (
	keyUp      = "\x1b[A"
	keyDown    = "\x1b[B"
	keyConfirm = "\r"
)

// focusMarkers are the leading glyphs an Ink-style select list uses to mark the
// focused row. Deliberately narrow — no bare ">" — because a false marker means
// confirming the wrong option, whereas failing to find one only means the
// watcher waits and then leaves the prompt alone.
var focusMarkers = []string{"❯", "›", "▶", "▸"}

// maxFocusSteps bounds how many arrow keys a rule may send while moving focus
// onto its accepting option. A menu that never responds (or one whose option is
// off screen) exhausts the budget and the rule is abandoned untouched.
const maxFocusSteps = 12

// menuBorder is what may precede the focus marker on a menu row: indentation,
// and the side of the box that Claude Code 2.0.0 and older draw around a dialog.
const menuBorder = " \t│┃║|"

// rule describes an interactive agent prompt by the text that identifies it.
// See defaultPromptRules for the shipped set, and acceptingOption for how the
// option that accepts the prompt is found.
type rule struct {
	name  string         // log identifier
	match *regexp.Regexp // detects the prompt in normalized (see normalize) text
}

// defaultPromptRules returns the prompt-acceptance rules applied to a session's
// rendered terminal screen. Extend by appending a rule. Handles the startup
// folder/workspace-trust dialogs shipped by Claude Code and Codex.
//
// A rule only says which dialog is on screen. It deliberately does not say what
// the accepting option is called or where it sits: both are release-specific.
// Claude Code alone has shipped "Yes, proceed" and "Yes, I trust this folder",
// affirmative-first and cancel-first, and a headline ("Trust this folder?")
// that repeats the option's own wording.
func defaultPromptRules() []rule {
	return []rule{
		// "Do you trust the files in this folder?" (seen up to 2.1.0), "Yes, I trust
		// this folder" (seen from 2.1.90), and "Trust this folder?" (2.1.353).
		{name: "claude-trust", match: regexp.MustCompile(`\btrust (the files in )?this (folder|directory|workspace|project)\b`)},
		// "Do you trust the contents of this directory?"
		{name: "codex-trust", match: regexp.MustCompile(`\btrust the contents of this directory\b`)},
	}
}

// defaultPollInterval is how often the watcher samples the rendered screen.
// Matches the cadence the project shipped with for prompt handling.
const defaultPollInterval = 500 * time.Millisecond

// defaultPromptWindow bounds how long the watcher scans after a session starts.
// Startup prompts appear within seconds; stopping afterward avoids a late
// false-positive match on ordinary agent output that happens to contain a
// rule's text, and frees the goroutine for sessions whose dialog never shows
// (e.g. an already-trusted folder).
const defaultPromptWindow = 120 * time.Second

// promptWatcher polls a session's rendered terminal screen for known startup
// prompts and accepts each one once (fire-once). It reads the emulator screen
// rather than the raw byte stream, because TUI agents (e.g. Claude Code, built
// on Ink) draw with cursor positioning and in-place redraws, so the prompt text
// never appears as a contiguous run in the raw output.
//
// Acceptance is focus-aware: the watcher locates the focus marker, finds the
// accepting option within that menu, and steps focus onto it before pressing
// Enter, rather than trusting the menu's default. Agents place the default on
// the DECLINING option for consequential prompts, so a bare Enter would exit the
// agent — and the ordering has already changed once.
type promptWatcher struct {
	screen   func() []string // rendered screen provider (e.g. Runner.Lines)
	stdin    io.Writer       // PTY stdin, where keystrokes are injected
	rules    []rule
	interval time.Duration
	window   time.Duration
	log      *slog.Logger    // optional
	steps    map[string]int  // remaining focus-navigation budget, by rule name
	detected map[string]bool // rules already logged as detected, by rule name
	answered map[string]bool // rules already resolved or reported, by rule name
}

func newPromptWatcher(screen func() []string, stdin io.Writer, rules []rule, interval, window time.Duration, log *slog.Logger) *promptWatcher {
	steps := make(map[string]int, len(rules))
	for _, r := range rules {
		steps[r.name] = maxFocusSteps
	}
	return &promptWatcher{
		screen:   screen,
		stdin:    stdin,
		rules:    rules,
		interval: interval,
		window:   window,
		log:      log,
		steps:    steps,
		detected: make(map[string]bool, len(rules)),
		answered: make(map[string]bool, len(rules)),
	}
}

// Run polls the rendered screen until every rule has finished, the watch window
// elapses, or ctx is cancelled. It owns w.rules for its lifetime, so no locking
// is needed. Intended to run in its own goroutine.
func (w *promptWatcher) Run(ctx context.Context) {
	if len(w.rules) == 0 {
		return
	}
	deadline := time.Now().Add(w.window)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !time.Now().Before(deadline) {
				w.leaveRemainingForHuman("window_elapsed")
				return
			}
			lines := w.screen()
			norm := normalize([]byte(strings.Join(lines, "\n")))
			kept := w.rules[:0]
			for _, r := range w.rules {
				// A rule survives the tick unless it is finished: accepted, or
				// abandoned. Each tick advances an on-screen prompt by one step.
				if r.match.MatchString(norm) && w.advance(r, lines) {
					continue
				}
				kept = append(kept, r)
			}
			w.rules = kept
			if len(w.rules) == 0 {
				return
			}
		}
	}
}

// advance takes one step on a detected prompt: it presses Enter when the
// accepting option already holds focus, otherwise moves focus one row toward it.
// It reports whether the rule is finished — accepted, abandoned after
// maxFocusSteps, or dropped because stdin failed.
//
// Abandoning leaves the dialog untouched for a human to answer. That is the safe
// outcome: pressing Enter without knowing what holds focus is what selects
// "No, exit".
func (w *promptWatcher) advance(r rule, lines []string) (done bool) {
	if !w.detected[r.name] {
		w.detected[r.name] = true
		w.logInfo("prompt_detected", "rule", r.name, "match", r.match.String())
	}

	focus := focusedLine(lines)
	if focus < 0 {
		return false // option list not rendered yet — keep waiting
	}
	target := acceptingOption(lines, focus, r.match)
	if target < 0 {
		return false // not this prompt's menu, or only partly drawn — keep waiting
	}

	if focus == target {
		if !w.press(r, keyConfirm) {
			return true
		}
		w.logInfo("prompt_autoresponded", "rule", r.name)
		return true
	}

	if w.steps[r.name] <= 0 {
		w.leaveForHuman(r, "focus_unreachable")
		return true
	}
	w.steps[r.name]--
	key := keyDown
	if target < focus {
		key = keyUp
	}
	return !w.press(r, key)
}

// press writes keys to the PTY stdin, reporting whether the write succeeded.
func (w *promptWatcher) press(r rule, keys string) (ok bool) {
	if _, err := w.stdin.Write([]byte(keys)); err != nil {
		w.logError("prompt_autorespond_failed", "rule", r.name, "error", err)
		return false
	}
	return true
}

// leaveForHuman records that a detected prompt was deliberately NOT answered.
// The watcher never closes the PTY or ends the session, so the dialog stays on
// screen and stays interactive: an operator can attach and answer it by hand.
func (w *promptWatcher) leaveForHuman(r rule, reason string) {
	w.answered[r.name] = true // report once per rule
	w.logWarn("prompt_left_for_human",
		"rule", r.name, "reason", reason,
		"detail", "prompt not auto-accepted; session left running for a manual answer")
}

// leaveRemainingForHuman reports every prompt that was detected but never
// answered — e.g. an agent release that renamed the option we accept on.
func (w *promptWatcher) leaveRemainingForHuman(reason string) {
	for _, r := range w.rules {
		if w.detected[r.name] && !w.answered[r.name] {
			w.leaveForHuman(r, reason)
		}
	}
}

func (w *promptWatcher) logInfo(msg string, args ...any) {
	if w.log != nil {
		w.log.Info(msg, args...)
	}
}

func (w *promptWatcher) logWarn(msg string, args ...any) {
	if w.log != nil {
		w.log.Warn(msg, args...)
	}
}

func (w *promptWatcher) logError(msg string, args ...any) {
	if w.log != nil {
		w.log.Error(msg, args...)
	}
}

// Option labels as optionLabel returns them. acceptRE lists the accepting labels
// in order of preference: "Trust ..." only counts in a menu with no "Yes ...",
// because a headline directly above the menu can start with "Trust" as well.
var (
	optionNumberRE = regexp.MustCompile(`^\d+ `)
	acceptRE       = []*regexp.Regexp{regexp.MustCompile(`^yes\b`), regexp.MustCompile(`^trust\b`)}
	leaveAgentRE   = regexp.MustCompile(`^(no )?(exit|quit)\b`)
)

// optionLabel returns a menu row's normalized text without its option number.
func optionLabel(line string) string {
	return optionNumberRE.ReplaceAllString(normalize([]byte(line)), "")
}

// acceptingOption returns the index of the line holding the option that accepts
// the prompt detected by match, or -1 when the focused menu has none.
//
// Only the menu itself is searched — the unbroken run of non-blank lines around
// the focused one — because the rest of the dialog may use the same words.
//
// Finding a "Yes" is not enough: match can also hit unrelated text, such as the
// session's own seed prompt, while a tool-permission menu has focus. So the menu
// must prove it is the trust dialog, either by naming the trust in the accepting
// option or by offering to leave the agent ("No, exit", "No, quit").
func acceptingOption(lines []string, focus int, match *regexp.Regexp) int {
	start, end := focus, focus+1
	for start > 0 && optionLabel(lines[start-1]) != "" {
		start--
	}
	for end < len(lines) && optionLabel(lines[end]) != "" {
		end++
	}
	find := func(re *regexp.Regexp) int {
		for i := start; i < end; i++ {
			if re.MatchString(optionLabel(lines[i])) {
				return i
			}
		}
		return -1
	}

	for _, re := range acceptRE {
		target := find(re)
		if target < 0 {
			continue
		}
		if match.MatchString(optionLabel(lines[target])) || find(leaveAgentRE) >= 0 {
			return target
		}
		return -1
	}
	return -1
}

// focusedLine returns the index of the first line whose leading glyph is a
// focus marker, or -1 when no option is focused (or the menu has not rendered).
func focusedLine(lines []string) int {
	for i, l := range lines {
		trimmed := strings.TrimLeft(string(ansiRE.ReplaceAll([]byte(l), nil)), menuBorder)
		for _, m := range focusMarkers {
			if strings.HasPrefix(trimmed, m) {
				return i
			}
		}
	}
	return -1
}

// normalize reduces terminal text to lowercase ASCII words separated by single
// spaces so prompt text matches despite ANSI escapes, box-drawing characters,
// and word wrapping. Every rune outside [a-z0-9 ] (after lowercasing) becomes a
// space; whitespace runs collapse to one space; leading/trailing spaces are
// trimmed.
func normalize(b []byte) string {
	b = ansiRE.ReplaceAll(b, nil)
	var sb strings.Builder
	sb.Grow(len(b))
	space := true // suppresses leading and repeated spaces
	for _, r := range string(b) {
		switch {
		case r >= 'A' && r <= 'Z':
			sb.WriteRune(r + ('a' - 'A'))
			space = false
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			sb.WriteRune(r)
			space = false
		default:
			if !space {
				sb.WriteByte(' ')
				space = true
			}
		}
	}
	return strings.TrimRight(sb.String(), " ")
}
