package client

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/chancez/cm/internal/vt"
)

// A click presses the button drawn under it, wherever the layout put it, and a click beside a button
// presses nothing.
//
// Found on the screen the paint produces rather than from the notice's own record of where it drew, so a
// layout change that moves a button without moving its hit area fails here.
func TestShelvedNoticeClickPressesTheButtonUnderIt(t *testing.T) {
	for _, size := range [][2]int{{24, 80}, {10, 40}} {
		rows, cols := size[0], size[1]
		t.Run(fmt.Sprintf("%dx%d", rows, cols), func(t *testing.T) {
			n := &shelvedNotice{session: "agent", lines: []string{"$ make", "ok"}}
			screen := paintedScreen(t, n, rows, cols)

			for _, tc := range []struct {
				label string
				want  shelvedChoice
			}{
				{"[ Restore  r ]", shelvedRestore},
				{"[ Detach  d ]", shelvedDetach},
			} {
				row, col := find(t, screen, tc.label)
				if got, ok := n.feed(click(row, col+len(tc.label)/2), nil); !ok || got != tc.want {
					t.Errorf("click on %q = %v, %v; want %v\nscreen:\n%s", tc.label, got, ok, tc.want, screen)
				}
				if got, ok := n.feed(click(row, col-1), nil); ok {
					t.Errorf("click left of %q = %v, want nothing", tc.label, got)
				}
			}
		})
	}
}

// The notice draws the last screen and the box over it, and names the session.
func TestShelvedNoticeShowsTheLastScreen(t *testing.T) {
	n := &shelvedNotice{session: "agent", lines: []string{"$ make", "ok"}}
	screen := paintedScreen(t, n, 24, 80)
	lines := strings.Split(screen, "\n")
	if lines[0] != "$ make" || lines[1] != "ok" {
		t.Errorf("first rows = %q, want the last screen\nscreen:\n%s", lines[:2], screen)
	}
	find(t, screen, "agent is shelved")
}

// paintedScreen runs the notice's paint through a terminal and returns the text on screen.
func paintedScreen(t *testing.T, n *shelvedNotice, rows, cols int) string {
	t.Helper()
	term, err := vt.New(uint16(rows), uint16(cols), vt.Callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()
	if err := term.Write([]byte(n.paint(rows, cols))); err != nil {
		t.Fatal(err)
	}
	plain, err := term.Plain()
	if err != nil {
		t.Fatal(err)
	}
	return string(plain)
}

// find returns the 1-based row and column of text on a screen.
func find(t *testing.T, screen, text string) (row, col int) {
	t.Helper()
	for i, line := range strings.Split(screen, "\n") {
		if j := strings.Index(line, text); j >= 0 {
			return i + 1, j + 1
		}
	}
	t.Fatalf("%q is not on the screen:\n%s", text, screen)
	return 0, 0
}

// click is a left-button press at a 1-based cell, as a terminal reports it in SGR mode.
func click(row, col int) []byte {
	return fmt.Appendf(nil, "\x1b[<0;%d;%dM", col, row)
}

// The notice for a session its server has no record of offers a new session under the window's name, by key
// and by click, and draws over what the window shows rather than clearing it.
func TestGoneNoticeOffersANewSession(t *testing.T) {
	n := &shelvedNotice{session: "work", gone: true, startAs: "work", keepScreen: true}
	term, err := vt.New(24, 80, vt.Callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()
	if err := term.Write([]byte("$ make\r\nLAST-OUTPUT\r\n" + n.paint(24, 80))); err != nil {
		t.Fatal(err)
	}
	plain, err := term.Plain()
	if err != nil {
		t.Fatal(err)
	}
	screen := string(plain)
	if lines := strings.Split(screen, "\n"); lines[1] != "LAST-OUTPUT" {
		t.Errorf("second row = %q, want the session's last screen left under the box\nscreen:\n%s", lines[1], screen)
	}
	find(t, screen, "work is gone")
	find(t, screen, "New session starts work again.")

	row, col := find(t, screen, "[ New session  n ]")
	got := []shelvedChoice{}
	for _, p := range [][]byte{[]byte("n"), []byte("N"), []byte("d"), click(row, col+3)} {
		c, ok := n.feed(p, nil)
		if !ok {
			t.Fatalf("feed(%q) chose nothing", p)
		}
		got = append(got, c)
	}
	if want := []shelvedChoice{shelvedStart, shelvedStart, shelvedDetach, shelvedStart}; !slices.Equal(got, want) {
		t.Errorf("choices for n, N, d, a click on New = %v, want %v", got, want)
	}
	if c, ok := n.feed([]byte("r"), nil); ok {
		t.Errorf("r on a gone notice = %v, want nothing: there is nothing to restore", c)
	}
}

// With no name to start, as for a follower or a session that never had one, the gone notice offers only a
// detach, and says why a refusal happened when there was one.
func TestGoneNoticeWithNothingToStart(t *testing.T) {
	n := &shelvedNotice{session: "@mnd59ns4", gone: true, reason: "directory /x does not exist"}
	screen := paintedScreen(t, n, 24, 80)
	find(t, screen, "@mnd59ns4 is gone")
	find(t, screen, "directory /x does not exist")
	if strings.Contains(screen, "New session") {
		t.Errorf("screen offers a new session with nothing to start:\n%s", screen)
	}
	if c, ok := n.feed([]byte("n"), nil); ok {
		t.Errorf("n = %v, want nothing", c)
	}
	if c, ok := n.feed([]byte("\r"), nil); !ok || c != shelvedDetach {
		t.Errorf("enter = %v, %v; want detach, the only button", c, ok)
	}
}

// A note wider than the box is wrapped at spaces, and a word wider than a line is split.
func TestWrapWords(t *testing.T) {
	got := [][]string{
		wrapWords("directory /a/b does not exist", 15),
		wrapWords("averyveryverylongword x", 10),
		wrapWords("", 10),
	}
	want := [][]string{
		{"directory /a/b", "does not exist"},
		{"averyveryv", "erylongwor", "d x"},
		{""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("wrapWords = %q, want %q", got, want)
	}
}
