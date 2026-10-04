package webui

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A terminal screen, replayed from the bytes a program wrote to its pty.
//
// Reading a credential out of pty output requires RENDERING it. The CLI's
// renderer writes only the cells that changed and reaches the rest with cursor
// motion -- it positions words with CHA instead of printing spaces, advances
// rows with CUD instead of newlines, and on a repaint it omits any cell whose
// character already matches the screen. So the bytes are not the text:
//
//   - deleting the motion (stripANSI) joins what the screen keeps apart and
//     splices shut the gaps where an unchanged cell was never re-sent, which is
//     how a token can come out one character short and still look valid;
//   - matching the raw bytes sees a token interrupted by its own colour change
//     and stops early.
//
// Both produce a shape-valid wrong credential, which parks the fleet (#1456 and
// the PR closed against it, #1457). A row buffer is the only form that answers
// "what did the screen say" -- which is the question the operator answered when
// they consented.
//
// This is deliberately not a terminal emulator. It implements the sequences the
// real binary emits, verified by enumerating every escape in captured pty
// streams (internal/webui/testdata/*.bin), and RECORDS anything else that could
// have moved the cursor or changed a cell, so a caller that needs certainty can
// refuse the render instead of trusting a guess.
type vtScreen struct {
	cols, rows int
	cells      [][]rune
	row, col   int
	// pendingWrap marks "the last column has been written": the next printable
	// character moves to the next row first. Real terminals defer the wrap this
	// way, and tmux is the oracle these tests compare against.
	pendingWrap        bool
	savedRow, savedCol int

	// unapplied names sequences that could have changed what the screen says and
	// that this replay does not implement. A non-empty list means the render may
	// not match what the operator saw.
	unapplied []string
}

// vtCosmeticFinals are the CSI finals that cannot change the text: colours and
// attributes (m), mode set/reset (h, l), the keyboard-protocol stack (u),
// scroll-region reset and device queries. Listed explicitly so a new final is
// recorded as unapplied rather than silently ignored.
var vtCosmeticFinals = map[byte]bool{
	'm': true, 'h': true, 'l': true, 'u': true, 'q': true, 'c': true,
	'r': true, 'n': true, 's': true, 't': true, 'p': true,
}

func newVTScreen(cols, rows int) *vtScreen {
	s := &vtScreen{cols: cols, rows: rows}
	s.cells = make([][]rune, rows)
	for i := range s.cells {
		s.cells[i] = blankVTRow(cols)
	}
	return s
}

func blankVTRow(cols int) []rune {
	row := make([]rune, cols)
	for i := range row {
		row[i] = ' '
	}
	return row
}

// write replays p onto the screen.
func (s *vtScreen) write(p string) {
	for i := 0; i < len(p); {
		c := p[i]
		switch {
		case c == 0x1b:
			i += s.escape(p[i:])
		case c == '\n':
			s.lineFeed()
			i++
		case c == '\r':
			s.col, s.pendingWrap = 0, false
			i++
		case c == '\b':
			if s.col > 0 {
				s.col--
			}
			s.pendingWrap = false
			i++
		case c == '\t':
			s.col = min((s.col/8+1)*8, s.cols-1)
			s.pendingWrap = false
			i++
		case c < 0x20 || c == 0x7f:
			// BEL and friends: nothing on screen.
			i++
		default:
			r, n := decodeRune(p[i:])
			s.put(r)
			i += n
		}
	}
}

// escape handles one escape sequence and returns how many bytes it consumed.
// An incomplete sequence at the end of p consumes the rest: a partial read is
// not a sequence to apply, and the next write will carry it whole.
func (s *vtScreen) escape(p string) int {
	if len(p) < 2 {
		return len(p)
	}
	switch p[1] {
	case '[':
		return s.csi(p)
	case ']':
		// OSC: ends at BEL or ST. The authorize URL arrives inside one of these
		// as a hyperlink target, and it must not land on the screen.
		if end := strings.IndexByte(p, 0x07); end >= 0 {
			return end + 1
		}
		if end := strings.Index(p, "\x1b\\"); end > 0 {
			return end + 2
		}
		return len(p)
	case '(', ')', '*', '+', '#':
		if len(p) < 3 {
			return len(p)
		}
		return 3
	case '7':
		s.savedRow, s.savedCol = s.row, s.col
		return 2
	case '8':
		s.row, s.col, s.pendingWrap = s.savedRow, s.savedCol, false
		return 2
	case '=', '>', '<':
		return 2
	default:
		s.unapplied = append(s.unapplied, fmt.Sprintf("ESC %q", p[1]))
		return 2
	}
}

// csi applies one CSI sequence.
func (s *vtScreen) csi(p string) int {
	i := 2
	start := i
	for i < len(p) && p[i] >= 0x30 && p[i] <= 0x3f {
		i++
	}
	params := p[start:i]
	for i < len(p) && p[i] >= 0x20 && p[i] <= 0x2f {
		i++
	}
	if i >= len(p) {
		return len(p) // incomplete: wait for the rest
	}
	final := p[i]
	i++

	// Private-parameter sequences (CSI > … , CSI < …) are the keyboard and
	// version protocols; they never touch a cell.
	if strings.HasPrefix(params, ">") || strings.HasPrefix(params, "<") || strings.HasPrefix(params, "?") {
		if !vtCosmeticFinals[final] {
			s.unapplied = append(s.unapplied, fmt.Sprintf("CSI %s%c", params, final))
		}
		return i
	}

	n := vtParam(params, 0, 1)
	switch final {
	case 'A': // CUU
		s.row, s.pendingWrap = max(s.row-n, 0), false
	case 'B': // CUD
		s.row, s.pendingWrap = min(s.row+n, s.rows-1), false
	case 'C': // CUF
		s.col, s.pendingWrap = min(s.col+n, s.cols-1), false
	case 'D': // CUB
		s.col, s.pendingWrap = max(s.col-n, 0), false
	case 'G': // CHA, the one the renderer uses for every word boundary
		s.col, s.pendingWrap = clamp(n-1, 0, s.cols-1), false
	case 'd': // VPA
		s.row, s.pendingWrap = clamp(n-1, 0, s.rows-1), false
	case 'H', 'f': // CUP
		s.row = clamp(vtParam(params, 0, 1)-1, 0, s.rows-1)
		s.col = clamp(vtParam(params, 1, 1)-1, 0, s.cols-1)
		s.pendingWrap = false
	case 'K': // EL
		s.eraseLine(vtParam(params, 0, 0))
	case 'J': // ED
		s.eraseDisplay(vtParam(params, 0, 0))
	default:
		if !vtCosmeticFinals[final] {
			s.unapplied = append(s.unapplied, fmt.Sprintf("CSI %s%c", params, final))
		}
	}
	return i
}

func (s *vtScreen) put(r rune) {
	if s.pendingWrap {
		s.col = 0
		s.lineFeed()
		s.pendingWrap = false
	}
	s.cells[s.row][s.col] = r
	if s.col == s.cols-1 {
		s.pendingWrap = true
		return
	}
	s.col++
}

func (s *vtScreen) lineFeed() {
	s.pendingWrap = false
	if s.row < s.rows-1 {
		s.row++
		return
	}
	// Scroll: the screen is a window, and the token's row can be scrolled by
	// output that follows it.
	s.cells = append(s.cells[1:], blankVTRow(s.cols))
}

func (s *vtScreen) eraseLine(mode int) {
	row := s.cells[s.row]
	switch mode {
	case 0:
		for i := s.col; i < s.cols; i++ {
			row[i] = ' '
		}
	case 1:
		for i := 0; i <= s.col && i < s.cols; i++ {
			row[i] = ' '
		}
	case 2:
		s.cells[s.row] = blankVTRow(s.cols)
	}
}

func (s *vtScreen) eraseDisplay(mode int) {
	switch mode {
	case 0:
		s.eraseLine(0)
		for r := s.row + 1; r < s.rows; r++ {
			s.cells[r] = blankVTRow(s.cols)
		}
	case 1:
		s.eraseLine(1)
		for r := range s.row {
			s.cells[r] = blankVTRow(s.cols)
		}
	case 2:
		for r := range s.cells {
			s.cells[r] = blankVTRow(s.cols)
		}
	}
}

// lines returns the screen as text: trailing blanks trimmed per row, trailing
// blank rows dropped. This is what the operator read.
func (s *vtScreen) lines() []string {
	out := make([]string, 0, s.rows)
	for _, row := range s.cells {
		out = append(out, strings.TrimRight(string(row), " "))
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

// vtParam reads the idx-th numeric parameter, or def when it is absent or empty
// (which is how a terminal reads a missing parameter).
func vtParam(params string, idx, def int) int {
	fields := strings.Split(params, ";")
	if idx >= len(fields) || fields[idx] == "" {
		return def
	}
	n, err := strconv.Atoi(fields[idx])
	if err != nil {
		return def
	}
	return n
}

func clamp(v, lo, hi int) int {
	return min(max(v, lo), hi)
}

// decodeRune returns the first rune of s and its width in bytes, mapping an
// invalid byte to one replacement rune so a single bad byte cannot shift every
// column after it.
func decodeRune(s string) (rune, int) {
	r, n := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && n <= 1 {
		return '\uFFFD', 1
	}
	return r, n
}
