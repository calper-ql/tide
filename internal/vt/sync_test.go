package vt

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// stepClock is a Term clock the test moves by hand.
type stepClock struct{ t time.Time }

func (c *stepClock) now() time.Time          { return c.t }
func (c *stepClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newSyncTerm(cols, rows, history int) (*Term, *stepClock) {
	term := New(cols, rows, history, nil)
	c := &stepClock{t: time.Unix(1_700_000_000, 0)}
	term.clock = c.now
	return term, c
}

// viewLines is what a compositor would paint: View at a scroll offset, one
// right-trimmed string per row.
func viewLines(term *Term, scroll int) []string {
	_, rows, _ := term.ContentSize()
	view, _ := term.View(scroll, rows)
	out := make([]string, len(view))
	for i, l := range view {
		var sb strings.Builder
		for _, g := range l {
			if g.Char == 0 {
				sb.WriteByte(' ')
			} else {
				sb.WriteRune(g.Char)
			}
		}
		out[i] = strings.TrimRight(sb.String(), " ")
	}
	return out
}

func wantLines(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s:\n got %q\nwant %q", what, got, want)
	}
}

func wantCursor(t *testing.T, what string, term *Term, x, y int, visible bool) {
	t.Helper()
	gx, gy, gv := term.CursorState()
	if gx != x || gy != y || gv != visible {
		t.Fatalf("%s: cursor (%d,%d,visible=%v), want (%d,%d,visible=%v)", what, gx, gy, gv, x, y, visible)
	}
}

// The point of the mode: between the open and the close of a synchronized
// update, a compositor reading the view API sees the screen the update
// opened with — not the cleared, half-redrawn one underneath.
func TestSyncUpdateHoldsPresentedScreen(t *testing.T) {
	term, _ := newSyncTerm(20, 4, 0)
	term.Write([]byte("one\r\ntwo\r\nthree\x1b[2;2H\x1b[5 q"))
	wantLines(t, "before", viewLines(term, 0), "one", "two", "three", "")

	// A repaint the way a clear-and-redraw application does it, cut where a
	// PTY read boundary might fall: cursor hidden, screen cleared, one row
	// back.
	term.Write([]byte("\x1b[?2026h\x1b[?25l\x1b[2 q\x1b[2J\x1b[HONE"))
	wantLines(t, "mid-update", viewLines(term, 0), "one", "two", "three", "")
	wantCursor(t, "mid-update", term, 1, 1, true)
	if s := term.CursorShape(); s != 5 {
		t.Fatalf("mid-update cursor shape = %d, want the pre-update 5", s)
	}
	if _, pending := term.SyncPending(); !pending {
		t.Fatal("an open update must report as pending")
	}
	// Only the presentation is held: the grid itself has moved on.
	term.WithLock(func(s *State) {
		if g := s.Cell(0, 0); g.Char != 'O' {
			t.Fatalf("live cell (0,0) = %q, want the repaint's 'O'", g.Char)
		}
		if g := s.Cell(0, 1); g.Char != ' ' && g.Char != 0 {
			t.Fatalf("live cell (0,1) = %q, want it cleared", g.Char)
		}
	})

	term.Write([]byte("\r\nTWO\r\nTHREE\x1b[3;4H\x1b[?25h\x1b[?2026l"))
	wantLines(t, "after", viewLines(term, 0), "ONE", "TWO", "THREE", "")
	wantCursor(t, "after", term, 3, 2, true)
	if s := term.CursorShape(); s != 2 {
		t.Fatalf("cursor shape after the update = %d, want 2", s)
	}
	if _, pending := term.SyncPending(); pending {
		t.Fatal("a closed update must not report as pending")
	}
}

// An update whose application never closes it (killed mid-repaint, hung)
// stops holding the screen after SyncTimeout; the next open starts over.
func TestSyncUpdateLapses(t *testing.T) {
	term, clock := newSyncTerm(20, 3, 0)
	term.Write([]byte("old"))
	opened := clock.now()
	term.Write([]byte("\x1b[?2026h\x1b[2J\x1b[Hnew"))

	clock.advance(SyncTimeout - time.Millisecond)
	wantLines(t, "just inside the timeout", viewLines(term, 0), "old", "", "")
	until, pending := term.SyncPending()
	if !pending || !until.Equal(opened.Add(SyncTimeout)) {
		t.Fatalf("SyncPending = (%v, %v), want (%v, true)", until, pending, opened.Add(SyncTimeout))
	}

	clock.advance(time.Millisecond)
	wantLines(t, "at the timeout", viewLines(term, 0), "new", "", "")
	wantCursor(t, "at the timeout", term, 3, 0, true)
	if _, pending := term.SyncPending(); pending {
		t.Fatal("a lapsed update must not report as pending")
	}

	// Whatever prints next is shown as it comes…
	term.Write([]byte("\r\n$ "))
	wantLines(t, "after the lapse", viewLines(term, 0), "new", "$", "")
	// …until someone opens an update again, which holds what is on screen
	// at that moment.
	term.Write([]byte("\x1b[?2026h\x1b[2J"))
	wantLines(t, "reopened", viewLines(term, 0), "new", "$", "")
	term.Write([]byte("\x1b[?2026l"))
	wantLines(t, "reopened and closed", viewLines(term, 0), "", "", "")
}

// Repeating the open must not push the timeout out: a stream of opens with
// no close cannot freeze the pane.
func TestSyncReopenDoesNotExtendHold(t *testing.T) {
	term, clock := newSyncTerm(20, 2, 0)
	term.Write([]byte("old\x1b[?2026h\x1b[2J\x1b[Hnew"))
	clock.advance(SyncTimeout * 3 / 4)
	term.Write([]byte("\x1b[?2026h"))
	wantLines(t, "second open, still inside the first", viewLines(term, 0), "old", "")
	clock.advance(SyncTimeout / 2)
	wantLines(t, "past the first open's timeout", viewLines(term, 0), "new", "")
}

// Holding costs a screen copy, so opens that come faster than syncMinGap
// are passed through unheld rather than copied one by one.
func TestSyncMinGapBoundsCopies(t *testing.T) {
	term, clock := newSyncTerm(20, 2, 0)
	term.Write([]byte("a\x1b[?2026h\x1b[2J\x1b[?2026l"))
	clock.advance(syncMinGap / 2)
	term.Write([]byte("\x1b[Hb\x1b[?2026h\x1b[2J"))
	if _, pending := term.SyncPending(); pending {
		t.Fatal("an open inside the gap must not be held")
	}
	wantLines(t, "unheld update shows live", viewLines(term, 0), "", "")
	term.Write([]byte("\x1b[?2026l"))

	clock.advance(syncMinGap)
	term.Write([]byte("\x1b[Hc\x1b[?2026h\x1b[2J"))
	wantLines(t, "past the gap", viewLines(term, 0), "c", "")
}

// A scrolled-back view is held too: lines the update scrolls into history
// belong to the repaint in progress, and the window must not slide under
// the reader while it is open.
func TestSyncScrolledViewHeld(t *testing.T) {
	term, _ := newSyncTerm(10, 3, 100)
	for i := 0; i < 8; i++ {
		fmt.Fprintf(term, "line%d\r\n", i)
	}
	// history: line0..line5; screen: line6, line7, (cursor row)
	wantLines(t, "live", viewLines(term, 0), "line6", "line7", "")
	wantLines(t, "scrolled 2", viewLines(term, 2), "line4", "line5", "line6")
	_, startBefore := term.View(2, 3)

	term.Write([]byte("\x1b[?2026h"))
	for i := 8; i < 11; i++ {
		fmt.Fprintf(term, "line%d\r\n", i)
	}
	wantLines(t, "live, mid-update", viewLines(term, 0), "line6", "line7", "")
	wantLines(t, "scrolled 2, mid-update", viewLines(term, 2), "line4", "line5", "line6")
	if _, start := term.View(2, 3); start != startBefore {
		t.Fatalf("held view start = %d, want %d (same text, same content line)", start, startBefore)
	}
	// Scrolling further back than the history that existed at open clamps
	// there, exactly as it would have then.
	wantLines(t, "scrolled past the top, mid-update", viewLines(term, 50), "line0", "line1", "line2")

	term.Write([]byte("\x1b[?2026l"))
	wantLines(t, "live, closed", viewLines(term, 0), "line9", "line10", "")
	wantLines(t, "scrolled 2, closed", viewLines(term, 2), "line7", "line8", "line9")
}

// With the history ring full, lines pushed during an update overwrite the
// oldest ones. The held view keeps finding the lines it opened with — and
// shows blanks, not someone else's text, for the ones that are gone.
func TestSyncHeldViewAcrossHistoryRingWrap(t *testing.T) {
	term, _ := newSyncTerm(10, 2, 4)
	for i := 0; i < 5; i++ {
		fmt.Fprintf(term, "line%d\r\n", i)
	}
	// history (full, 4): line0..line3; screen: line4, (cursor row)
	wantLines(t, "scrolled 4", viewLines(term, 4), "line0", "line1")
	wantLines(t, "scrolled 2", viewLines(term, 2), "line2", "line3")

	term.Write([]byte("\x1b[?2026h"))
	for i := 5; i < 7; i++ {
		fmt.Fprintf(term, "line%d\r\n", i) // each drops the oldest history line
	}
	wantLines(t, "live, mid-update", viewLines(term, 0), "line4", "")
	wantLines(t, "scrolled 2, mid-update", viewLines(term, 2), "line2", "line3")
	wantLines(t, "scrolled 4, mid-update (lines gone)", viewLines(term, 4), "", "")
	if _, start := term.View(2, 2); start != 0 {
		// line2 is now the oldest line still held: live content line 0.
		t.Fatalf("held view start = %d, want 0", start)
	}

	// Clearing scrollback mid-update leaves nothing to scroll back to, and
	// must not hand out stale ring slots.
	term.Write([]byte("\x1b[3J"))
	wantLines(t, "scrolled 2, scrollback cleared", viewLines(term, 2), "", "")
	wantLines(t, "live, scrollback cleared", viewLines(term, 0), "line4", "")
}

// The held screen is whichever one was showing: an update that switches to
// the alternate screen keeps the main one up until it closes.
func TestSyncHoldsAcrossAltScreenSwitch(t *testing.T) {
	term, _ := newSyncTerm(20, 2, 0)
	term.Write([]byte("shell"))
	term.Write([]byte("\x1b[?2026h\x1b[?1049h\x1b[Hfull-screen app"))
	wantLines(t, "mid-update", viewLines(term, 0), "shell", "")
	term.Write([]byte("\x1b[?2026l"))
	wantLines(t, "closed", viewLines(term, 0), "full-screen app", "")
}

// A captured screen cannot stand in for a resized one, and a reset is not
// part of anyone's repaint: both end the hold.
func TestSyncEndsOnResizeAndReset(t *testing.T) {
	for name, end := range map[string]func(*Term){
		"resize":     func(term *Term) { term.Resize(30, 5) },
		"hard reset": func(term *Term) { term.Write([]byte("\x1bc")) },
		"soft reset": func(term *Term) { term.Write([]byte("\x1b[!p")) },
	} {
		term, _ := newSyncTerm(20, 3, 0)
		term.Write([]byte("old\x1b[?2026h\x1b[2J\x1b[Hnew"))
		if _, pending := term.SyncPending(); !pending {
			t.Fatalf("%s: update did not open", name)
		}
		end(term)
		if _, pending := term.SyncPending(); pending {
			t.Fatalf("%s must end the held update", name)
		}
		if got := viewLines(term, 0)[0]; got == "old" {
			t.Fatalf("%s: view still shows the captured screen", name)
		}
	}
}

// Applications ask (DECRQM) before they use the mode; silence reads as
// unsupported. Only 2026 is answered.
func TestSyncModeQuery(t *testing.T) {
	var ans bytes.Buffer
	term := New(20, 2, 0, &ans)
	query := func() string {
		ans.Reset()
		term.Write([]byte("\x1b[?2026$p"))
		return ans.String()
	}
	if got := query(); got != "\x1b[?2026;2$y" {
		t.Fatalf("idle: reply %q, want reset (2)", got)
	}
	term.Write([]byte("\x1b[?2026h"))
	if got := query(); got != "\x1b[?2026;1$y" {
		t.Fatalf("open: reply %q, want set (1)", got)
	}
	term.Write([]byte("\x1b[?2026l"))
	if got := query(); got != "\x1b[?2026;2$y" {
		t.Fatalf("closed: reply %q, want reset (2)", got)
	}
	ans.Reset()
	term.Write([]byte("\x1b[?25$p\x1b[4$p"))
	if ans.Len() != 0 {
		t.Fatalf("other modes must stay unanswered, got %q", ans.String())
	}
}

// Presented is what lets a pane skip repaints that would resend the held
// picture: it stands still for output wholly inside one held update, and
// moves for everything else.
func TestSyncPresentedCounter(t *testing.T) {
	term, clock := newSyncTerm(20, 2, 0)
	moved := func(what string, write string, want bool) {
		t.Helper()
		was := term.Presented()
		term.Write([]byte(write))
		if got := term.Presented() != was; got != want {
			t.Fatalf("%s: presented moved = %v, want %v", what, got, want)
		}
	}
	moved("plain output", "a", true)
	moved("the read that opens an update", "b\x1b[?2026h\x1b[2J", true)
	moved("a read wholly inside it", "\x1b[Hpartial", false)
	moved("another", " more", false)
	moved("the read that closes it", "\x1b[?2026l", true)

	clock.advance(10 * time.Millisecond)
	moved("opening again", "\x1b[?2026h\x1b[2J", true)
	clock.advance(10 * time.Millisecond)
	// One read carrying the end of a frame and the start of the next: the
	// finished frame is now the presented one.
	moved("close and reopen in one read", "\x1b[Hframe\x1b[?2026l\x1b[?2026h\x1b[2J", true)
	wantLines(t, "the finished frame is held", viewLines(term, 0), "frame", "")
	moved("inside the second update", "\x1b[Hx", false)

	clock.advance(SyncTimeout)
	moved("a read after the update lapsed", "y", true)

	was := term.Presented()
	term.Resize(30, 4)
	if term.Presented() == was {
		t.Fatal("a resize must move presented")
	}
}
