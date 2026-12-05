package detect

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// look is one capture decoded once and read by every rule.
type look struct {
	lines []line
	plain []string // plainLines(lines)
}

func (p *profile) evaluate(in Input) Verdict {
	v := Verdict{Kind: p.kind, Screen: in.Captured}
	var l look
	if in.Captured && in.VT != "" {
		l.lines = decode(in.VT)
		l.plain = plainLines(l.lines)
		rows, ok := p.boxRows(l)
		if ok {
			v.Box = BoxEmpty
			if len(rows) > 0 {
				v.Box = BoxDraft
			}
		}
		// Every dialog is read, in order; a dialog that hides an empty box
		// (a countdown under its own prompt) does so whichever wins.
		var matched []int
		found := map[int]string{}
		for i, d := range p.dialogs {
			if t, ok := d.matches(p, l); ok {
				matched = append(matched, i)
				found[i] = t
				if d.SuppressEmptyBox && v.Box == BoxEmpty {
					v.Box = BoxMissing
				}
			}
		}
		for _, i := range matched {
			d := p.dialogs[i]
			if d.unless[v.Box] {
				continue
			}
			v.Dialog = Dialog{Kind: DialogKind(d.Kind), Trust: d.Trust, SelfDenying: d.SelfDenying, Text: found[i], Rule: d.ID}
			break
		}
		if v.Box == BoxDraft && in.Doorbell != "" {
			v.OursInBox = softWrapped(rows, in.Doorbell)
		}
	}
	for _, o := range p.override {
		if o.statusMatches(in.Status) && o.box[v.Box] && in.Captured && (!o.WithoutDialog || v.Dialog.Kind == DialogNone) {
			v.Override = OverrideAtRest
			v.RuleID = o.ID
			return v
		}
	}
	blocked := in.Status.State == statusBlocked
	switch {
	case blocked:
		v.Blocker = blockerOf(in.Status.Kind)
	case v.Dialog.Kind == DialogPermissionCountdown:
		v.Blocker = BlockerPermission
	}
	switch {
	case v.Dialog.Kind != DialogNone:
		v.RuleID = v.Dialog.Rule
	case blocked:
		v.RuleID = RuleUnmatchedOSCBlocked
	case v.Box != BoxMissing:
		v.RuleID = p.box.ID
	case !in.Captured:
		v.RuleID = RuleNoScreen
	default:
		v.RuleID = RuleNoBox
	}
	return v
}

// statusBlocked is the OSC state of an agent waiting on the user.
const statusBlocked = "blocked"

func (o override) statusMatches(st Status) bool {
	return st.State == o.State &&
		(o.Kind == "" || st.Kind == o.Kind) &&
		(o.Msg == "" || st.Msg == o.Msg)
}

// boxRows is the text typed on each row of the box, trimmed, from its first
// row with text to its last (nil for an empty box), or false when the box is
// not on screen. A blank row between two typed ones stays, as "".
func (p *profile) boxRows(l look) ([]string, bool) {
	cells, ok := p.inputBox(l)
	if !ok {
		return nil, false
	}
	var rows []string
	for _, row := range cells {
		rows = append(rows, strings.TrimSpace(p.typed(row)))
	}
	for len(rows) > 0 && rows[0] == "" {
		rows = rows[1:]
	}
	for len(rows) > 0 && rows[len(rows)-1] == "" {
		rows = rows[:len(rows)-1]
	}
	return rows, true
}

// softWrapped reports whether rows are exactly text as the renderer wraps it
// at the box's width: each row a verbatim run of text, and between two rows
// only the whitespace a wrap swallows (a row's indent and trailing spaces are
// trimmed by boxRows). Any other spacing, or a blank row, is someone's edit.
func softWrapped(rows []string, text string) bool {
	rest := text
	for i, row := range rows {
		if row == "" || !strings.HasPrefix(rest, row) {
			return false
		}
		rest = rest[len(row):]
		if i < len(rows)-1 {
			rest = strings.TrimLeft(rest, " ")
		}
	}
	return rest == ""
}

// typed is the text in a box's cells: not blank, not in ink the harness
// paints its own hints in, and not a harness-drawn cursor on such a hint.
func (p *profile) typed(cells line) string {
	drawn := func(c cell) bool { return (p.box.IgnoreDim && c.dim) || p.ignoreFg[c.fg] }
	var b strings.Builder
	for i, c := range cells {
		if drawn(c) || unicode.IsSpace(c.ch) || (c.reverse && i+1 < len(cells) && drawn(cells[i+1])) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(c.ch)
	}
	return b.String()
}

func (p *profile) inputBox(l look) ([]line, bool) {
	lines := l.lines
	switch p.box.Recognizer {
	case recRuled:
		return p.ruledBox(l, []rune(p.box.Glyph)[0])
	case recGlyphBg:
		// The glyph's row, continued over the rows that share its background:
		// a long input wraps onto indented rows painted like the first, and
		// the status line below is unpainted. Without a background only the
		// glyph's row counts.
		glyph := []rune(p.box.Glyph)[0]
		at := lastIndex(lines, func(_ int, l line) bool { return trimmedStarts(l, p.box.Glyph) })
		if at < 0 {
			return nil, false
		}
		first, ok := after(lines[at], glyph)
		if !ok {
			return nil, false
		}
		rows := []line{first}
		bg := lines[at][0].bg
		for i := at + 1; bg != "" && i < len(lines) && len(lines[i]) > 0 && lines[i][0].bg == bg; i++ {
			rows = append(rows, lines[i])
		}
		return rows, true
	case recBetweenRules:
		// The editor between the last two rules.
		bottom := lastIndex(lines, func(_ int, l line) bool { return isRule(l) })
		if bottom < 0 {
			return nil, false
		}
		top := lastIndex(lines[:bottom], func(_ int, l line) bool { return isRule(l) })
		if top < 0 {
			return nil, false
		}
		return lines[top+1 : bottom], true
	case recShellPrompt:
		if shellPromptEmpty(l.plain) {
			return nil, true
		}
	}
	return nil, false
}

// ruledBox is an input box whose first row starts with glyph right under a
// top border, continued until the closing rule. With below_guard, an
// interactive prompt, dialog, menu or trust phrase below the closing rule
// means the matched box sits in scrollback, not at the live bottom.
func (p *profile) ruledBox(l look, glyph rune) ([]line, bool) {
	lines := l.lines
	at := lastIndex(lines, func(i int, ln line) bool {
		return trimmedStarts(ln, string(glyph)) && i > 0 && isTopBorder(lines[i-1], p.box.TitledTop)
	})
	if at < 0 {
		return nil, false
	}
	end := -1
	for i := at + 1; i < len(lines); i++ {
		if isRule(lines[i]) {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, false
	}
	if p.box.BelowGuard && p.dialogBelow(look{lines: lines[end+1:], plain: l.plain[end+1:]}) {
		return nil, false
	}
	first, ok := after(lines[at], glyph)
	if !ok {
		return nil, false
	}
	return append([]line{first}, lines[at+1:end]...), true
}

// dialogBelow reports whether the rows below a ruled box hold something
// waiting for input instead of the pane's status chrome: an interactive
// line, a dialog footer, or one of the profile's trust dialogs.
func (p *profile) dialogBelow(below look) bool {
	var parts []string
	for _, t := range below.plain {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if p.chrome.interactive(t) || strings.Contains(t, p.chrome.footer) {
			return true
		}
		parts = append(parts, t)
	}
	if len(parts) == 0 {
		return false
	}
	region := strings.Join(parts, "\n")
	for _, d := range p.dialogs {
		if DialogKind(d.Kind) == DialogTrust && d.Region == regionWhole {
			if _, ok := d.match.eval(region); ok {
				return true
			}
		}
	}
	return false
}

// interactive reports whether l belongs to something waiting for input (an
// input box, a dialog, a menu) rather than the pane's chrome.
func (c *chrome) interactive(l string) bool {
	for _, p := range c.prefixes {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return c.option.MatchString(l) || strings.HasSuffix(l, "?")
}

// matches evaluates d over its region of l, returning the matched text.
func (d dialog) matches(p *profile, l look) (string, bool) {
	switch d.Region {
	case regionWhole:
		return d.match.eval(strings.Join(l.plain, "\n"))
	case regionBottomLines:
		ne := nonEmpty(l.plain)
		return d.match.eval(strings.Join(ne[max(0, len(ne)-d.Lines):], "\n"))
	case regionFooterDialog:
		lead, ok := footerLead(p.chrome, *d.FooterDialog, nonEmpty(l.plain))
		if !ok {
			return "", false
		}
		return d.match.eval(lead)
	}
	return "", false
}

func nonEmpty(plain []string) []string {
	var out []string
	for _, l := range plain {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// footerLead finds the bottom dialog by its footer and returns its lead
// paragraph and question as one line: the last footer near the bottom with
// only chrome below it, its first option above it, and right above those a
// line starting with the lead prefix. A footer of an earlier dialog between
// them means the bottom one has no options.
func footerLead(c *chrome, f footerParams, lines []string) (string, bool) {
	foot := -1
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-f.FooterReach; i-- {
		if strings.Contains(lines[i], c.footer) {
			foot = i
			break
		}
	}
	if foot < 0 || slices.ContainsFunc(lines[foot+1:], c.interactive) {
		return "", false
	}
	first := -1
	for i := foot - 1; i >= 0 && i >= foot-f.OptionsReach; i-- {
		if strings.Contains(lines[i], c.footer) {
			break
		}
		if c.firstOption.MatchString(lines[i]) {
			first = i
			break
		}
	}
	for w := first - 1; w >= 0 && w >= first-f.LeadReach; w-- {
		if strings.HasPrefix(lines[w], f.LeadPrefix) {
			return strings.Join(strings.Fields(strings.Join(lines[w:first], " ")), " "), true
		}
	}
	return "", false
}

// eval reports whether c matches region, and the text that matched.
func (c compiled) eval(region string) (string, bool) {
	switch {
	case c.contains != "":
		return c.contains, strings.Contains(region, c.contains)
	case c.re != nil:
		m := c.re.FindString(region)
		return m, c.re.MatchString(region)
	case c.lineRe != nil:
		for _, l := range strings.Split(region, "\n") {
			if m := c.lineRe.FindString(l); c.lineRe.MatchString(l) {
				return m, true
			}
		}
		return "", false
	case c.not != nil:
		_, ok := c.not.eval(region)
		return "", !ok
	case c.all != nil:
		text := ""
		for _, s := range c.all {
			t, ok := s.eval(region)
			if !ok {
				return "", false
			}
			if text == "" {
				text = t
			}
		}
		return text, true
	default:
		for _, s := range c.any {
			if t, ok := s.eval(region); ok {
				return t, true
			}
		}
		return "", false
	}
}

// after returns the cells after the first glyph on l, the anchor dropped.
func after(l line, glyph rune) (line, bool) {
	for i, c := range l {
		if c.ch == glyph {
			return append(line(nil), l[i+1:]...), true
		}
	}
	return nil, false
}

func trimmedStarts(l line, prefix string) bool {
	return strings.HasPrefix(strings.TrimLeftFunc(l.text(), unicode.IsSpace), prefix)
}

// isRule reports a horizontal rule: a line of box-drawing `─` only.
func isRule(l line) bool {
	t := strings.TrimSpace(l.text())
	return utf8.RuneCountInString(t) >= 10 && strings.Trim(t, "─") == ""
}

// isTopBorder reports an input box's top border: a plain rule, or, when
// titled borders are allowed (Claude Code draws a session title or Ink
// borderText in its top edge), a line starting with `─` or the title's
// single-space left pad and capped at the right with ` ─` (or Ink's
// start-aligned `─── <label> ───`).
func isTopBorder(l line, allowTitle bool) bool {
	if isRule(l) {
		return true
	}
	if !allowTitle || len(l) < 2 {
		return false
	}
	if l[0].ch != '─' && (l[0].ch != ' ' || unicode.IsSpace(l[1].ch)) {
		return false
	}
	t := strings.TrimSpace(l.text())
	if utf8.RuneCountInString(t) < 10 {
		return false
	}
	if strings.HasSuffix(t, " ─") {
		return true
	}
	return strings.HasPrefix(t, "─── ") && strings.HasSuffix(t, "─")
}

// lastIndex is the last line index matching pred, or -1.
func lastIndex(lines []line, pred func(int, line) bool) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if pred(i, lines[i]) {
			return i
		}
	}
	return -1
}

// promptGlyphs end a shell's prompt: sh and bash ($, # for root), zsh (%),
// fish and csh (>), and the glyphs common prompt themes draw.
var promptGlyphs = []string{"$", "%", "#", ">", "❯", "➜", "λ", "»", "›", "➤", "▶", "∴"}

// promptShapes are the prompts the shell recognizer knows, each the text
// before its glyph and the glyphs that shell draws after it: a theme's glyph
// alone; user@host and a path (bash's Linux default, fish's); a bracketed one
// (Fedora's bash); macOS bash's host:dir user; a bare hostname (zsh's
// default); and a bare path (fish's and themes').
var promptShapes = []struct {
	before *regexp.Regexp
	glyphs string
}{
	{regexp.MustCompile(`^$`), "$%#>❯➜λ»›➤▶∴"},
	{regexp.MustCompile(`^[\w.-]+@[\w.-]+:[~/]\S*$`), "$#"},
	{regexp.MustCompile(`^[\w.-]+@[\w.-]+ [~/]\S*$`), ">$#"},
	{regexp.MustCompile(`^\[[\w.-]+@[\w.-]+ [^\]\s]+\]$`), "$#"},
	{regexp.MustCompile(`^[\w.-]+:\S+ [\w.-]+$`), "$#"},
	{regexp.MustCompile(`^[\w.-]+$`), "%#"},
	{regexp.MustCompile(`^[~/]\S*$`), ">$%❯➜"},
}

// shellPromptEmpty reports a freshly started shell waiting at an empty prompt
// it positively recognizes: the whole screen holds exactly one prompt glyph,
// it ends the last line with text on it, and what precedes it on that line
// is a known prompt shape.
//
// The screen alone cannot tell a prompt from a draft typed after one, so it
// accepts only what it can tell: a second glyph means a draft that ends in
// one, a multi-line draft or continuation prompt, or a command run before;
// an unknown line may hold a draft. Anything else is not empty, and nothing
// should be typed into it.
func shellPromptEmpty(plain []string) bool {
	last := -1
	for i := len(plain) - 1; i >= 0; i-- {
		if strings.TrimSpace(plain[i]) != "" {
			last = i
			break
		}
	}
	if last < 0 {
		return false
	}
	glyphs := 0
	for _, l := range plain[:last+1] {
		for _, g := range promptGlyphs {
			glyphs += strings.Count(l, g)
		}
	}
	if glyphs != 1 {
		return false
	}
	end := strings.TrimSpace(plain[last])
	for _, g := range promptGlyphs {
		if before, ok := strings.CutSuffix(end, g); ok {
			before = strings.TrimSpace(before)
			for _, shape := range promptShapes {
				if strings.Contains(shape.glyphs, g) && shape.before.MatchString(before) {
					return true
				}
			}
			return false
		}
	}
	return false
}
