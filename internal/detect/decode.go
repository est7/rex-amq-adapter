package detect

import (
	"strings"
	"unicode"
)

// cell is one decoded character and the SGR attributes the recognizers read.
type cell struct {
	ch      rune
	dim     bool
	reverse bool
	fg      string
	bg      string
}

// line is one row of decoded cells.
type line []cell

func (l line) text() string {
	var b strings.Builder
	for _, c := range l {
		b.WriteRune(c.ch)
	}
	return b.String()
}

// Bounds keep a malformed or hostile capture from costing more than a pane.
const (
	maxAdvance  = 512   // one cursor-forward move, in columns
	maxColumn   = 4096  // the widest row kept
	maxLines    = 10000 // rows kept, the newest
	maxStringSq = 1 << 16
)

// decode reads a VT capture (`rex capture --format=vt`) into styled rows. It
// is not a terminal emulator: it keeps SGR dim, reverse and the foreground
// and background colours (both `;` and `:` parameter forms), turns a cursor
// forward (CUF) into spaces, honours erase in line (EL), and moves a bare CR
// to column 0 without erasing the row. OSC, DCS, PM and APC strings are
// consumed whole, so an OSC 8 hyperlink leaves only its display text. Every
// other escape sequence and control character is dropped.
func decode(vt string) []line {
	d := decoder{}
	rs := []rune(vt)
	for i := 0; i < len(rs); i++ {
		ch := rs[i]
		switch {
		case ch == 0x1b:
			i = d.escape(rs, i)
		case ch == '\n':
			d.newline()
		case ch == '\r':
			d.col = 0
		case ch == '\t':
			d.advance(8 - d.col%8)
		case unicode.IsControl(ch):
		default:
			d.put(ch)
		}
	}
	if len(d.cur) > 0 {
		d.lines = append(d.lines, d.cur)
	}
	return d.lines
}

type decoder struct {
	lines []line
	cur   line
	col   int
	pen   cell
}

func (d *decoder) newline() {
	d.lines = append(d.lines, d.cur)
	if len(d.lines) > maxLines {
		d.lines = d.lines[len(d.lines)-maxLines:]
	}
	d.cur, d.col = nil, 0
}

func (d *decoder) put(ch rune) {
	if d.col >= maxColumn {
		return
	}
	c := d.pen
	c.ch = ch
	for len(d.cur) < d.col {
		d.cur = append(d.cur, cell{ch: ' '})
	}
	if d.col < len(d.cur) {
		d.cur[d.col] = c
	} else {
		d.cur = append(d.cur, c)
	}
	d.col++
}

// advance moves the cursor n columns right; a move past the row's end
// draws unstyled spaces, as a capture's gaps between words are drawn.
func (d *decoder) advance(n int) {
	d.col = min(d.col+n, maxColumn)
	for len(d.cur) < d.col {
		d.cur = append(d.cur, cell{ch: ' '})
	}
}

// escape consumes the escape sequence starting at rs[i] (ESC) and returns
// the index of its last rune.
func (d *decoder) escape(rs []rune, i int) int {
	if i+1 >= len(rs) {
		return i
	}
	switch rs[i+1] {
	case '[':
		j := i + 2
		start := j
		for ; j < len(rs); j++ {
			if rs[j] >= 0x40 && rs[j] <= 0x7e {
				break
			}
		}
		if j >= len(rs) {
			return len(rs) - 1
		}
		d.csi(string(rs[start:j]), rs[j])
		return j
	case ']':
		return skipString(rs, i+2, true)
	case 'P', '^', '_', 'X':
		return skipString(rs, i+2, false)
	}
	// nF escapes (ESC ( B and the like): intermediates, then one final.
	j := i + 1
	for j < len(rs) && rs[j] >= 0x20 && rs[j] <= 0x2f {
		j++
	}
	return min(j, len(rs)-1)
}

// skipString consumes a control string from rs[j] up to its terminator, ST
// (ESC \), or BEL when bel is true (OSC). An unterminated string runs to the
// end of the capture, bounded by maxStringSq.
func skipString(rs []rune, j int, bel bool) int {
	for n := 0; j < len(rs) && n < maxStringSq; j, n = j+1, n+1 {
		switch {
		case bel && rs[j] == 0x07:
			return j
		case rs[j] == 0x1b && j+1 < len(rs) && rs[j+1] == '\\':
			return j + 1
		}
	}
	return min(j, len(rs)-1)
}

func (d *decoder) csi(params string, final rune) {
	switch final {
	case 'm':
		sgr(params, &d.pen)
	case 'C':
		d.advance(cufCount(params))
	case 'K':
		d.eraseInLine(params)
	}
}

func (d *decoder) eraseInLine(params string) {
	switch params {
	case "", "0":
		if d.col < len(d.cur) {
			d.cur = d.cur[:d.col]
		}
	case "1":
		for i := 0; i <= d.col && i < len(d.cur); i++ {
			d.cur[i] = cell{ch: ' '}
		}
	case "2":
		d.cur = nil
	}
}

// cufCount parses CSI Ps C's column advance (ECMA-48 default 1, 0 -> 1;
// private or multi-parameter sequences -> 0), bounded by maxAdvance.
func cufCount(params string) int {
	if params == "" {
		return 1
	}
	n := 0
	for _, r := range params {
		if r < '0' || r > '9' {
			return 0
		}
		n = min(n*10+int(r-'0'), maxAdvance)
	}
	return max(n, 1)
}

// sgr applies one SGR sequence to pen. Colours are kept in the `;` form
// ("5;8", "2;r;g;b", "31") whichever form the capture used.
func sgr(params string, pen *cell) {
	codes := []string{"0"}
	if params != "" {
		codes = strings.Split(params, ";")
	}
	for i := 0; i < len(codes); i++ {
		code := codes[i]
		if head, sub, ok := strings.Cut(code, ":"); ok {
			// ITU T.416 sub-parameters: 38:5:n, 38:2:[cs]:r:g:b, 4:3 and so on.
			if head == "38" || head == "48" {
				parts := strings.Split(sub, ":")
				colour := ""
				switch {
				case len(parts) >= 2 && parts[0] == "5":
					colour = "5;" + parts[1]
				case len(parts) == 4 && parts[0] == "2":
					colour = "2;" + strings.Join(parts[1:], ";")
				case len(parts) >= 5 && parts[0] == "2":
					colour = "2;" + strings.Join(parts[len(parts)-3:], ";")
				}
				if head == "38" {
					pen.fg = colour
				} else {
					pen.bg = colour
				}
			}
			continue
		}
		switch {
		case code == "0" || code == "":
			pen.dim, pen.reverse, pen.fg, pen.bg = false, false, "", ""
		case code == "2":
			pen.dim = true
		case code == "22":
			pen.dim = false
		case code == "7":
			pen.reverse = true
		case code == "27":
			pen.reverse = false
		case code == "39":
			pen.fg = ""
		case code == "49":
			pen.bg = ""
		case code == "38" || code == "48":
			take := 0
			if i+1 < len(codes) {
				switch codes[i+1] {
				case "5":
					take = 2
				case "2":
					take = 4
				}
			}
			end := min(i+1+take, len(codes))
			if code == "38" {
				pen.fg = strings.Join(codes[i+1:end], ";")
			} else {
				pen.bg = strings.Join(codes[i+1:end], ";")
			}
			i += take
		case len(code) == 2 && (code[0] == '3' || code[0] == '9') && code[1] >= '0' && code[1] <= '7':
			pen.fg = code
		case len(code) == 2 && code[0] == '4':
			pen.bg = code
		case len(code) == 3 && strings.HasPrefix(code, "10"):
			pen.bg = code
		}
	}
}

// plainLines are the decoded rows as text, each run of whitespace joined into
// one space (a capture draws the gaps between words as cursor moves).
func plainLines(lines []line) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = joinSpace(l.text())
	}
	return out
}

func joinSpace(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !space {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		b.WriteRune(r)
		space = false
	}
	return b.String()
}

// PlainText is a capture's display text, one row per line, escape sequences
// dropped and whitespace runs joined. It is for display (report excerpts),
// never for a decision.
func PlainText(vt string) string {
	return strings.Join(plainLines(decode(vt)), "\n")
}
