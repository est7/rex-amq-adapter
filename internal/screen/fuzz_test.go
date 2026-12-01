package screen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

var fuzzKinds = []string{"claude", "agy", "codex", "cursor", "gemini", "opencode", "pi", "", "unknown"}

var fuzzNonHintSGR = []string{
	"",
	"\x1b[0m",
	"\x1b[1m",
	"\x1b[37m",
	"\x1b[38;5;12m",
	"\x1b[38;2;220;220;220m",
	"\x1b[1m\x1b[36m",
}

func seedFixtures(f *testing.F) []string {
	f.Helper()
	entries, err := os.ReadDir("testdata")
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".ansi") {
			continue
		}
		b, err := os.ReadFile(filepath.Join("testdata", e.Name()))
		if err != nil {
			continue
		}
		out = append(out, string(b))
	}
	return out
}

// FuzzInspectAndParsersNoPanic exercises every exported screen parser on
// arbitrary VT/ANSI/UTF-8 input across all harness kinds and asserts panic
// freedom plus cross-function consistency invariants.
func FuzzInspectAndParsersNoPanic(f *testing.F) {
	rule := strings.Repeat("─", 40)
	countdownDlg := "╌╌╌╌\n│ rm -rf /tmp/x\n╌╌╌╌\n" +
		"⚠ Claude Code will automatically block this request in 1:24, to avoid holding up an unattended session\n" +
		"Do you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel · Tab to amend\n"
	doorbell := "AMQ doorbell: 1 unread message(s) for claude-01"

	f.Add(uint8(0), "", "")
	f.Add(uint8(0), rule+"\n❯ \n"+rule+"\n", doorbell)
	f.Add(uint8(0), rule+"\n❯ half typed draft\n"+rule+"\n", doorbell)
	f.Add(uint8(0), rule+"\n❯ "+doorbell+"\n"+rule+"\n", doorbell)
	f.Add(uint8(0), countdownDlg, doorbell)
	f.Add(uint8(0), rule+"\n❯ \n"+rule+"\n"+countdownDlg, doorbell)
	f.Add(uint8(1), rule+"\n> \x1b[38;5;8mAuto mode: hint\x1b[0m\n"+rule+"\n", doorbell)
	f.Add(uint8(2), "\x1b[48;5;236m› wrapped\n  line\x1b[0m\n", "wrapped line")
	f.Add(uint8(5), "┃\n┃ \n╹▀▀▀\n", "")
	f.Add(uint8(0), "\x1b[999999C\x1b[38;2;1;2\x1b[?25C\x1b[38m\x1b[48;5", "x")
	f.Add(uint8(0), "\xff\xfe\x00\x1b[\x1b]0;title\x07\r\n", "\xff")
	for i, fx := range seedFixtures(f) {
		f.Add(uint8(i%len(fuzzKinds)), fx, doorbell)
	}

	f.Fuzz(func(t *testing.T, kindIdx uint8, vt, ours string) {
		// Cap extreme fuzz payloads so pathological repeated CUF sequences
		// stay fast within bounded fuzzing budgets.
		if len(vt) > 32768 || len(ours) > 4096 {
			return
		}
		kind := fuzzKinds[int(kindIdx)%len(fuzzKinds)]

		s := Inspect(kind, vt, ours)
		chk := Check(kind, vt)
		holds := BoxHolds(kind, vt, ours)
		trust, trustOK := TrustScreen(kind, vt)
		plain := PlainText(vt)
		cd := SelfDenyingCountdown(vt)
		_ = ShellPromptEmpty(vt)
		_ = s.Box.String()
		_ = chk.String()
		_ = plain

		// Check <-> Inspect.Box exact correspondence.
		switch chk {
		case Empty:
			if s.Box != BoxEmpty {
				t.Fatalf("kind=%q: Check=Empty but Inspect.Box=%s", kind, s.Box)
			}
		case Typed:
			if s.Box != BoxDraft {
				t.Fatalf("kind=%q: Check=Typed but Inspect.Box=%s", kind, s.Box)
			}
		case Unknown:
			if s.Box != BoxMissing {
				t.Fatalf("kind=%q: Check=Unknown but Inspect.Box=%s", kind, s.Box)
			}
		}

		// OursInBox / BoxHolds / Surface.Holds consistency.
		if ours == "" {
			if s.OursInBox || holds || s.Holds("") {
				t.Fatalf("kind=%q: empty expected text matched (OursInBox=%v BoxHolds=%v Holds=%v)", kind, s.OursInBox, holds, s.Holds(""))
			}
		} else {
			if s.OursInBox != holds || s.OursInBox != s.Holds(ours) {
				t.Fatalf("kind=%q: mismatch OursInBox=%v BoxHolds=%v Surface.Holds=%v", kind, s.OursInBox, holds, s.Holds(ours))
			}
		}
		if s.OursInBox && s.Box != BoxDraft {
			t.Fatalf("kind=%q: OursInBox=true requires BoxDraft, got %s", kind, s.Box)
		}

		// TrustScreen <-> Inspect.TrustPhrase consistency.
		if trustOK != (s.TrustPhrase != "") || trust != s.TrustPhrase {
			t.Fatalf("kind=%q: TrustScreen=(%q,%v) != Inspect.TrustPhrase=%q", kind, trust, trustOK, s.TrustPhrase)
		}
		if s.Box == BoxEmpty && s.TrustPhrase != "" {
			t.Fatalf("kind=%q: BoxEmpty must suppress TrustPhrase, got %q", kind, s.TrustPhrase)
		}

		// SelfDenyingCountdown consistency and safety: a Claude screen showing
		// an active bottom-anchored self-denying countdown dialog must never be
		// classified as BoxEmpty (which would allow injecting Enter into Yes).
		if cd != s.SelfDenyingCountdown {
			t.Fatalf("kind=%q: SelfDenyingCountdown=%v != Inspect.SelfDenyingCountdown=%v", kind, cd, s.SelfDenyingCountdown)
		}
		if kind == "claude" && s.SelfDenyingCountdown && s.Box == BoxEmpty {
			t.Fatalf("claude active SelfDenyingCountdown misclassified as BoxEmpty for vt=%q", vt)
		}
	})
}

// sanitizeDraft keeps printable non-control, non-delimiter runes so the
// structured draft fuzzer constructs realistic user-typed text inside a box
// without injecting raw escape sequences or structural box borders.
func sanitizeDraft(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if !utf8.ValidRune(r) || r == utf8.RuneError {
			continue
		}
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '─', '│', '┃', '╹', '╭', '╰', '❯', '›', '>', '→':
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 64 {
			break
		}
	}
	return b.String()
}

func buildBoxWithDraft(kind, draft, style string) string {
	rule := strings.Repeat("─", 40)
	styled := style + draft + "\x1b[0m"
	switch kind {
	case "claude":
		return rule + "\n❯ " + styled + "\n" + rule + "\n"
	case "agy":
		return rule + "\n> " + styled + "\n" + rule + "\n"
	case "codex":
		return "\x1b[48;5;236m› " + styled + "\x1b[0m\n"
	case "cursor":
		return "  → " + styled + "\n"
	case "gemini":
		return "╭" + rule + "╮\n│ > " + styled + " │\n╰" + rule + "╯\n"
	case "opencode":
		// OpenCode repaints its input box's background on every span (see
		// testdata/opencode-draft.ansi) so the sidebar to its right has a
		// distinct background.
		return "\x1b[48;5;236m┃ " + style + "\x1b[48;5;236m" + draft + "\x1b[0m\n\x1b[48;5;236m┃ model\x1b[0m\n╹▀▀▀\n"
	case "pi":
		return rule + "\n" + styled + "\n" + rule + "\n"
	default:
		return ""
	}
}

// FuzzDraftNeverBoxEmpty builds valid input boxes for every supported harness
// with arbitrary user-typed draft text and non-dim/non-hint SGR styling, and
// asserts that a real user draft is never misclassified as BoxEmpty or as our
// doorbell.
func FuzzDraftNeverBoxEmpty(f *testing.F) {
	f.Add(uint8(0), "half typed draft", uint8(0))
	f.Add(uint8(1), "Auto mode: edits & safe commands", uint8(3))
	f.Add(uint8(1), "你好世界", uint8(4))
	f.Add(uint8(2), "git status", uint8(1))
	f.Add(uint8(3), "fix lint", uint8(2))
	f.Add(uint8(4), "refactor parser", uint8(5))
	f.Add(uint8(5), "add tests", uint8(6))
	f.Add(uint8(6), "x", uint8(0))

	supported := []string{"claude", "agy", "codex", "cursor", "gemini", "opencode", "pi"}
	const doorbell = "AMQ doorbell: 1 unread message(s) for peer-01"

	f.Fuzz(func(t *testing.T, kindIdx uint8, rawDraft string, styleIdx uint8) {
		kind := supported[int(kindIdx)%len(supported)]
		draft := sanitizeDraft(rawDraft)
		if draft == "" {
			return
		}
		for _, p := range placeholders(kind) {
			if strings.HasPrefix(draft, squash(p)) || strings.HasPrefix(draft, p) {
				return
			}
		}
		style := fuzzNonHintSGR[int(styleIdx)%len(fuzzNonHintSGR)]
		vt := buildBoxWithDraft(kind, draft, style)

		s := Inspect(kind, vt, doorbell)
		if s.Box == BoxEmpty {
			t.Fatalf("kind=%q draft=%q style=%q misclassified as BoxEmpty", kind, draft, style)
		}
		if s.Box != BoxDraft || Check(kind, vt) != Typed {
			t.Fatalf("kind=%q draft=%q: got Box=%s Check=%s, want BoxDraft/Typed", kind, draft, s.Box, Check(kind, vt))
		}
		if !BoxHolds(kind, vt, draft) {
			t.Fatalf("kind=%q draft=%q: BoxHolds(draft) = false", kind, draft)
		}
		if squash(draft) != squash(doorbell) && s.OursInBox {
			t.Fatalf("kind=%q draft=%q falsely matched doorbell as OursInBox", kind, draft)
		}
	})
}

func sanitizeQuestion(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if !utf8.ValidRune(r) || r == utf8.RuneError || unicode.IsControl(r) {
			continue
		}
		switch r {
		case '⚠', '│', '?':
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 48 {
			break
		}
	}
	res := strings.TrimSpace(b.String())
	if res == "" {
		return "to proceed"
	}
	return res
}

// sanitizeSafeVTPrefix preserves valid printable lines and complete closed SGR
// escape sequences (\x1b[...m) so real terminal fixtures such as
// testdata/claude-empty.ansi pass through intact, while stripping unterminated
// or non-SGR escape sequences and raw control characters so concatenated frames
// always start on a clean line boundary.
func sanitizeSafeVTPrefix(raw string) string {
	var b strings.Builder
	hasSGR := false
	rs := []rune(raw)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		if r == 0x1b {
			if i+1 < len(rs) && rs[i+1] == '[' {
				j := i + 2
				validParams := true
				for j < len(rs) && (rs[j] < 0x40 || rs[j] > 0x7e) {
					if (rs[j] < '0' || rs[j] > '9') && rs[j] != ';' {
						validParams = false
					}
					j++
				}
				if j < len(rs) && rs[j] == 'm' && validParams {
					for k := i; k <= j; k++ {
						b.WriteRune(rs[k])
					}
					hasSGR = true
					i = j
					continue
				}
				if j < len(rs) {
					i = j
				} else {
					break
				}
			}
			continue
		}
		if !utf8.ValidRune(r) || r == utf8.RuneError {
			continue
		}
		if r == '\n' {
			b.WriteByte('\n')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 8192 {
			break
		}
	}
	out := b.String()
	if out == "" {
		return ""
	}
	if hasSGR {
		out += "\x1b[0m"
	}
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
}

func sanitizeSafeCmd(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if !utf8.ValidRune(r) || r == utf8.RuneError || unicode.IsControl(r) || r == 0x1b {
			continue
		}
		switch r {
		case '⚠', '│':
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 80 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// FuzzCountdownNeverBoxEmpty constructs active Claude Code self-denying
// permission countdown dialogs with terminal-safe transcript prefixes,
// commands, questions, and timestamps, asserting that an active countdown
// dialog is never misclassified as BoxEmpty. Raw malformed VT escape fuzzing is
// covered separately by FuzzInspectAndParsersNoPanic.
func FuzzCountdownNeverBoxEmpty(f *testing.F) {
	rule := strings.Repeat("─", 40)
	f.Add("", "rm -rf /tmp/x", "to proceed", uint8(1), uint8(24))
	f.Add("⏺ Working on task\n", "git push --force", "to run this command", uint8(0), uint8(5))
	// Existing real-world scrollback patterns from screen_test.go ("box in the scrollback").
	f.Add(rule+"\n❯ \n"+rule+"\n", "rm -rf /tmp/x", "to proceed", uint8(1), uint8(24))
	if b, err := os.ReadFile(filepath.Join("testdata", "claude-empty.ansi")); err == nil {
		f.Add(string(b)+"\n", "rm -rf /tmp/x", "to proceed", uint8(1), uint8(24))
	}
	// Regression seed: unterminated CSI in fuzzed prefix must be sanitized at
	// the frame boundary so it never swallows the constructed dialog warning.
	f.Add("\x1b[", "123", "to proceed", uint8(1), uint8(24))

	f.Fuzz(func(t *testing.T, rawPrefix, rawCmd, q string, mins, secs uint8) {
		if len(rawPrefix) > 8192 || len(rawCmd) > 512 {
			return
		}
		prefix := sanitizeSafeVTPrefix(rawPrefix)
		mm := int(mins % 10)
		ss := int(secs % 60)
		question := sanitizeQuestion(q)
		cleanCmd := sanitizeSafeCmd(rawCmd)
		clock := string(rune('0'+mm)) + ":" + string(rune('0'+ss/10)) + string(rune('0'+ss%10))
		dlg := "╌╌╌╌\n│ " + cleanCmd + "\n╌╌╌╌\n" +
			"⚠ Claude Code will automatically block this request in " + clock + ", to avoid holding up an unattended session\n" +
			"Do you want " + question + "?\n" +
			"❯ 1. Yes\n  2. No\nEsc to cancel · Tab to amend\n"
		vt := prefix + dlg

		s := Inspect("claude", vt)
		if !s.SelfDenyingCountdown {
			t.Fatalf("active countdown dialog not detected: vt=%q", vt)
		}
		if s.Box == BoxEmpty || Check("claude", vt) == Empty {
			t.Fatalf("active Claude countdown dialog misclassified as BoxEmpty: Box=%s SelfDenyingCountdown=%v vt=%q", s.Box, s.SelfDenyingCountdown, vt)
		}
	})
}

// FuzzShellPromptEmptyRejectsDrafts asserts that ShellPromptEmpty never
// reports true when non-blank draft text follows a recognised shell prompt.
func FuzzShellPromptEmptyRejectsDrafts(f *testing.F) {
	f.Add(uint8(0), "echo hi")
	f.Add(uint8(1), "rm -rf /")
	f.Add(uint8(2), "echo pending # ")
	f.Add(uint8(3), "printf 100%")
	f.Add(uint8(4), "cat >")

	prompts := []string{
		"user@host:~/app$ ",
		"host% ",
		"~/app ❯ ",
		"mac:~ est9$ ",
		"[est9@box app]$ ",
	}

	f.Fuzz(func(t *testing.T, idx uint8, rawDraft string) {
		var b strings.Builder
		for _, r := range rawDraft {
			if !utf8.ValidRune(r) || r == utf8.RuneError || unicode.IsControl(r) || r == '\x1b' {
				continue
			}
			b.WriteRune(r)
			if b.Len() >= 64 {
				break
			}
		}
		draft := strings.TrimSpace(b.String())
		if draft == "" {
			return
		}
		vt := prompts[int(idx)%len(prompts)] + draft + "\r\n"
		if ShellPromptEmpty(vt) {
			t.Fatalf("ShellPromptEmpty returned true for prompt with draft: %q", vt)
		}
	})
}
