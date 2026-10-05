package webui

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// vtRealCaptures are pty streams captured from the real `claude setup-token`
// (2.1.268) at 200x50, with the rendering tmux produced from the same bytes.
// They are the oracle for this replay: see TestVTScreenMatchesTmux.
var vtRealCaptures = []string{"startup", "typing", "error"}

func readCapture(t *testing.T, name, ext string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name + ext)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func renderCapture(t *testing.T, name string) *vtScreen {
	t.Helper()
	s := newVTScreen(200, 50)
	s.write(readCapture(t, name, ".bin"))
	return s
}

func wantLines(t *testing.T, name string) []string {
	t.Helper()
	lines := strings.Split(strings.TrimRight(readCapture(t, name, ".screen.txt"), "\n"), "\n")
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// TestVTScreenMatchesTmux is the whole justification for this file: the replay
// must agree with a real terminal, on bytes the real CLI actually produced.
// tmux 3.7 rendered the committed .screen.txt from the committed .bin.
func TestVTScreenMatchesTmux(t *testing.T) {
	for _, name := range vtRealCaptures {
		t.Run(name, func(t *testing.T) {
			s := renderCapture(t, name)
			got, want := s.lines(), wantLines(t, name)

			if len(s.unapplied) != 0 {
				t.Errorf("sequences in a real capture are not implemented: %v", s.unapplied)
			}
			if len(got) != len(want) {
				t.Fatalf("rendered %d lines, tmux rendered %d", len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("line %d:\n  mine: %q\n  tmux: %q", i, got[i], want[i])
				}
			}
		})
	}
}

// TestVTScreenAgainstLiveTmux regenerates the oracle when tmux is available, so
// a committed .screen.txt cannot rot into agreeing with a broken replay. Skipped
// where tmux is absent (CI), which is why the fixtures are committed at all.
func TestVTScreenAgainstLiveTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed; the committed .screen.txt fixtures stand in")
	}
	for _, name := range vtRealCaptures {
		t.Run(name, func(t *testing.T) {
			rendered := tmuxRender(t, "testdata/"+name+".bin")
			if os.Getenv("VTSCREEN_UPDATE") != "" {
				path := "testdata/" + name + ".screen.txt"
				if err := os.WriteFile(path, []byte(strings.Join(rendered, "\n")+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				t.Logf("regenerated %s from live tmux (%d lines)", path, len(rendered))
				return
			}
			committed := wantLines(t, name)
			if len(rendered) != len(committed) {
				t.Fatalf("live tmux rendered %d lines, the fixture has %d — regenerate it", len(rendered), len(committed))
			}
			for i := range committed {
				if rendered[i] != committed[i] {
					t.Errorf("line %d has drifted from live tmux:\n  fixture: %q\n  tmux:    %q", i, committed[i], rendered[i])
				}
			}
		})
	}
}

// tmuxRender replays a capture in a detached tmux pane and returns what the pane
// shows.
func tmuxRender(t *testing.T, path string) []string {
	t.Helper()
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(wd, path)
	}
	session := "vtscreen-test"
	_ = exec.Command("tmux", "kill-session", "-t", session).Run()
	// stty -echo: the capture contains device-attribute queries, and tmux answers
	// them into the pane's input — which the line discipline would echo onto the
	// screen as literal "^[P>|tmux…" text that the program never wrote.
	cmd := exec.Command("tmux", "new-session", "-d", "-s", session, "-x", "200", "-y", "50",
		"stty -echo; cat "+path+"; sleep 60")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session: %v: %s", err, out)
	}
	defer func() { _ = exec.Command("tmux", "kill-session", "-t", session).Run() }()
	// Wait for the pane to STOP changing. Returning the first non-empty capture
	// reads a half-drawn screen, which made this test flaky — and requiring it to
	// be non-empty never settles for a stream that legitimately clears the
	// screen, which is a case worth testing.
	// An empty pane needs MORE patience than a drawn one: "nothing yet" and
	// "nothing ever" look identical, and accepting the first stable pair made
	// this test flake by reading a pane before cat had drawn into it.
	const stableForDrawn, stableForEmpty = 2, 8
	var prev []string
	stable := 0
	for range 60 {
		time.Sleep(50 * time.Millisecond)
		out, err := exec.Command("tmux", "capture-pane", "-p", "-t", session).Output()
		if err != nil {
			t.Fatalf("tmux capture-pane: %v", err)
		}
		lines := trimPane(string(out))
		if !slices.Equal(lines, prev) {
			prev, stable = lines, 0
			continue
		}
		stable++
		want := stableForDrawn
		if len(lines) == 0 {
			want = stableForEmpty
		}
		if stable >= want {
			return lines
		}
	}
	t.Fatal("the tmux pane never settled")
	return nil
}

func trimPane(pane string) []string {
	var out []string
	for _, l := range strings.Split(pane, "\n") {
		l = strings.TrimRight(l, " \t")
		// Belt and braces alongside stty -echo: tmux renders an escape byte as
		// the two characters "^[", so an echoed reply is literal text.
		if strings.HasPrefix(l, "^[P>|tmux") {
			continue
		}
		out = append(out, l)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

// TestVTScreenRendersWhatStrippingDestroys pins the two mechanisms that cost a
// credential in prod, on real bytes: the renderer positions words with CHA
// instead of printing spaces, and advances rows without a newline. Deleting
// those (stripANSI) runs words together and joins rows; replaying them does not.
func TestVTScreenRendersWhatStrippingDestroys(t *testing.T) {
	screen := strings.Join(renderCapture(t, "error").lines(), "\n")
	stripped := stripANSI(readCapture(t, "error", ".bin"))

	// Words: the screen has them spaced, stripANSI has them fused.
	const spaced = "This will guide you through long-lived (1-year) auth token setup"
	const fused = "Thiswillguideyouthroughlong-lived(1-year)authtokensetup"
	if !strings.Contains(screen, spaced) {
		t.Errorf("the screen does not read as words:\n%s", screen)
	}
	if !strings.Contains(stripped, fused) {
		t.Error("stripANSI no longer fuses CHA-positioned words; this test's premise is gone")
	}

	// Rows: two separate rows on screen, one line after stripping. A token on
	// the first of them acquires the second's text.
	const row1 = "OAuth error: Request failed with status code 400"
	const row2 = "Press Enter to retry."
	var screenRows int
	for _, l := range strings.Split(screen, "\n") {
		if strings.Contains(l, row1) || strings.Contains(l, row2) {
			screenRows++
		}
		if strings.Contains(l, row1) && strings.Contains(l, row2) {
			t.Errorf("two screen rows were joined: %q", l)
		}
	}
	if screenRows != 2 {
		t.Errorf("found %d of the 2 error rows on screen:\n%s", screenRows, screen)
	}
	for _, l := range strings.Split(stripped, "\n") {
		if strings.Contains(l, row1) && strings.Contains(l, row2) {
			return // premise intact: stripping joined them
		}
	}
	t.Error("stripANSI no longer joins those rows; this test's premise is gone")
}

// TestVTScreenRecordsSequencesItCannotApply: the replay must not quietly ignore
// something that moves the cursor, because the caller's whole reason to use it
// is that the rendered text is trustworthy.
func TestVTScreenRecordsSequencesItCannotApply(t *testing.T) {
	s := newVTScreen(20, 3)
	// L is insert-line: structural, and not implemented.
	s.write("ab\x1b[2Lcd")

	if len(s.unapplied) == 0 {
		t.Fatal("an unimplemented structural sequence was ignored silently")
	}
	if !strings.Contains(s.unapplied[0], "L") {
		t.Errorf("unapplied = %v, want the CSI L", s.unapplied)
	}

	// Colours, modes and queries change no cell, so they must NOT be recorded.
	q := newVTScreen(20, 3)
	q.write("\x1b[38;5;246mx\x1b[39m\x1b[?25l\x1b[>4;2m\x1b[0q\x1b[<u")
	if len(q.unapplied) != 0 {
		t.Errorf("cosmetic sequences were recorded as unapplied: %v", q.unapplied)
	}
}

// TestVTScreenCursorMotion covers the primitives the renderer leans on. Note
// that LF moves down WITHOUT returning to column one — which is why the CLI
// always sends CR LF, and why a replay that reset the column would drift.
func TestVTScreenCursorMotion(t *testing.T) {
	for _, tc := range []struct {
		name string
		cols int
		in   string
		want []string
	}{
		{"CHA positions words instead of spaces", 20, "\x1b[2GThis\x1b[7Gwill\x1b[12Gguide", []string{" This will guide"}},
		{"CUD advances a row without a newline", 10, "one\x1b[1B\rtwo", []string{"one", "two"}},
		{"CUU goes back up", 10, "one\r\ntwo\x1b[1A\rX", []string{"Xne", "two"}},
		{"LF keeps the column", 10, "one\ntwo", []string{"one", "   two"}},
		{"CR returns to column one", 10, "abc\rX", []string{"Xbc"}},
		{"CUF skips cells, leaving them blank", 10, "a\x1b[3Cb", []string{"a   b"}},
		{"EL 2 clears the row", 10, "abc\x1b[2K", nil},
		{"EL 0 clears to the end", 10, "abcdef\x1b[4G\x1b[0K", []string{"abc"}},
		{"EL 1 clears to the start", 10, "abcdef\x1b[3G\x1b[1K", []string{"   def"}},
		{"backspace steps back", 10, "abc\bX", []string{"abX"}},
		{"pending wrap defers to the next character", 5, "abcdeX", []string{"abcde", "X"}},
		{"ESC 7/8 saves and restores the position", 10, "ab\x1b7\r\ncd\x1b8X", []string{"abX", "cd"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newVTScreen(tc.cols, 4)
			s.write(tc.in)

			got := s.lines()
			if len(got) != len(tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("line %d = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestVTScreenMatchesTmuxOnSequencesTheCapturesLack checks the replay against
// live tmux on grammar the three fixtures happen not to contain. Every case here
// was a divergence found by review: a silent one is worse than an unimplemented
// one, because the credential read off the screen is then wrong rather than
// refused.
func TestVTScreenMatchesTmuxOnSequencesTheCapturesLack(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed; this test IS the oracle")
	}
	for name, stream := range map[string]string{
		"DECSC and DECRC":            "ab\x1b[s\r\ncd\x1b[uX\r\n",
		"zero-parameter CUF":         "a\x1b[0Cb\r\n",
		"zero-parameter CUU":         "x\r\n\x1b[0Ay\r\n",
		"zero-parameter CHA":         "abc\x1b[0GZ\r\n",
		"OSC ended by ST, BEL later": "\x1b]0;title\x1b\\ABC\x07DEF\r\n",
		"OSC ended by BEL":           "\x1b]8;;http://x\x07link\r\n",
		"CUP":                        "\x1b[2;3Hx\r\n",
		"ED to end of screen":        "a\r\nb\r\nc\x1b[1;1H\x1b[0J\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "stream.bin")
			if err := os.WriteFile(path, []byte(stream), 0o600); err != nil {
				t.Fatal(err)
			}
			want := tmuxRender(t, path)

			s := newVTScreen(200, 50)
			s.write(stream)
			got := s.lines()

			if len(s.unapplied) != 0 {
				t.Fatalf("recorded %v as unapplied; tmux applies it, so the screen would be refused for nothing", s.unapplied)
			}
			if len(got) != len(want) {
				t.Fatalf("rendered %q, tmux rendered %q", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("line %d:\n  mine: %q\n  tmux: %q", i, got[i], want[i])
				}
			}
		})
	}
}

// TestVTScreenRecordsWhatItCannotModel: sequences tmux honours and this replay
// does not must be RECORDED, so the caller refuses the screen rather than
// reading a credential off a render that is subtly not what the operator saw.
func TestVTScreenRecordsWhatItCannotModel(t *testing.T) {
	for name, stream := range map[string]string{
		"scroll region (DECSTBM)": "\x1b[1;2r",
		"alternate screen":        "\x1b[?1049h",
		"soft reset (DECSTR)":     "\x1b[!p",
		"window manipulation":     "\x1b[8;24;80t",
		"repeat (REP)":            "\x1b[3b",
		"insert line (IL)":        "\x1b[2L",
		"delete character (DCH)":  "\x1b[2P",
		"unreadable parameter":    "\x1b[99999999999999999999G",
		// Review found each of these passing through unrecorded.
		"autowrap off (DECAWM)": "\x1b[?7l",
		"selective erase":       "\x1b[?25J",
		"erase behind a mode":   "\x1b[?1K",
		"margins (DECSLRM)":     "\x1b[1;5s",
		"erase behind > prefix": "\x1b[>2J",
	} {
		t.Run(name, func(t *testing.T) {
			s := newVTScreen(20, 4)
			s.write("x" + stream + "y")
			if len(s.unapplied) == 0 {
				t.Errorf("%s passed through unrecorded", name)
			}
		})
	}
	// And the modes that really are harmless stay quiet, or every screen would
	// be refused: these appear in every real capture.
	quiet := newVTScreen(20, 4)
	quiet.write("\x1b[?25l\x1b[?2004h\x1b[?1004h\x1b[?2031h\x1b[?25h\x1b[38;5;246mx\x1b[39m\x1b[0q\x1b[c" +
		// Several modes in one sequence, and a scroll region that is explicitly
		// the whole screen: both are what the renderer really emits, and both
		// used to be refused for nothing.
		"\x1b[?25;2004h\x1b[1;4r\x1b[r\x1b[s\x1b[u")
	if len(quiet.unapplied) != 0 {
		t.Errorf("harmless sequences from real output were recorded: %v", quiet.unapplied)
	}
}
