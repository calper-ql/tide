package daemon

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/calper-ql/tide/internal/vt"
)

// Synchronized output (DEC private mode 2026) inside a pane: an application
// brackets a repaint so nobody sees it half-done. The compositor renders on
// its own clock, so it is the pane VT that has to hold the picture — these
// tests pin that it does, all the way from the PTY to the composed frame.

func (s *sink) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.String()
}

// waitPrompt waits for the pane's shell to print its first prompt, so a
// late one cannot land in the middle of what a test writes.
func waitPrompt(t *testing.T, s *sink) {
	t.Helper()
	s.waitFor(t, "shell prompt", func() bool { return s.contains("$ ") })
}

// TestOpenSyncUpdateIsNotComposited: a render tick that lands inside a
// pane's open update paints the screen the update opened with, whichever
// kind of frame it is, and the finished repaint once it closes.
func TestOpenSyncUpdateIsNotComposited(t *testing.T) {
	w, _, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	waitPrompt(t, s)

	withWS(w, func() {
		paneID := w.lay.FocusedPane()
		p := w.panes[paneID]
		paint := func(full bool) []byte {
			w.dirtyPanes[paneID] = true
			w.allDirty = full
			return w.renderLocked()
		}
		has := func(frame []byte, sub string) bool { return bytes.Contains(frame, []byte(sub)) }

		fmt.Fprint(p.term, "\x1b[2J\x1b[Hsettled-frame")
		if frame := paint(false); !has(frame, "settled-frame") {
			t.Fatal("setup: the pane's content did not render")
		}

		// The next repaint starts — clear, then the first few cells — and
		// the PTY read ends there.
		fmt.Fprint(p.term, "\x1b[?2026h\x1b[2J\x1b[Hhalf-")
		for _, full := range []bool{false, true} {
			frame := paint(full)
			if has(frame, "half-") {
				t.Fatalf("a frame (full=%v) composited a repaint its application had not finished", full)
			}
			if !has(frame, "settled-frame") {
				t.Fatalf("a frame (full=%v) lost the screen the open update should be holding", full)
			}
		}

		fmt.Fprint(p.term, "drawn\x1b[?2026l")
		frame := paint(false)
		if !has(frame, "half-drawn") || has(frame, "settled-frame") {
			t.Fatal("the finished repaint was not composited once its update closed")
		}
	})
}

// TestSyncUpdateAcrossReadsIsShownWhole drives it through a real PTY: the
// shell opens an update, prints half, pauses for longer than several render
// ticks, prints the rest and closes. No frame may show the first half
// without the second.
func TestSyncUpdateAcrossReadsIsShownWhole(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	waitPrompt(t, s)

	// The marker halves are assembled by printf, so the echoed command line
	// never contains them.
	start := time.Now()
	w.handleInput(conn, []byte(`printf '\033[?2026hPART-%s' ONE; sleep 0.03; printf 'PART-%s\033[?2026l' TWO`+"\r"))
	s.waitFor(t, "the finished update", func() bool { return s.contains("PART-ONEPART-TWO") })
	if elapsed := time.Since(start); elapsed > vt.SyncTimeout/2 {
		// The update may have been open long enough to lapse, in which case
		// showing it part-done is the correct behavior and proves nothing.
		t.Skipf("machine too slow to judge (%v from keystroke to frame)", elapsed)
	}
	out := s.text()
	if halves, wholes := strings.Count(out, "PART-ONE"), strings.Count(out, "PART-ONEPART-TWO"); halves != wholes {
		t.Fatalf("%d of %d frames showed the update before it closed", halves-wholes, halves)
	}
}

// TestLapsedSyncUpdateRepaintsPane: an update nobody closes stops being
// held after vt.SyncTimeout — and since no output announces that moment,
// the pane has to schedule the repaint itself.
func TestLapsedSyncUpdateRepaintsPane(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	waitPrompt(t, s)

	start := time.Now()
	w.handleInput(conn, []byte(`printf '\033[?2026hLAPSE-%s' MARK`+"\r"))
	s.waitFor(t, "the lapsed update's output", func() bool { return s.contains("LAPSE-MARK") })
	if elapsed := time.Since(start); elapsed < vt.SyncTimeout {
		t.Fatalf("output inside an open update was shown after %v; it should be held for %v", elapsed, vt.SyncTimeout)
	}
}
