// tide extension to the vt10x port: synchronized output (DEC private mode
// 2026).
//
// An application brackets a repaint in CSI ?2026h … CSI ?2026l to say "do
// not show the screen in between". The daemon composites panes on its own
// clock, and a repaint reaches the grid as several PTY reads, so without
// this a render tick that lands between two of them shows the repaint
// half-done: for an application that redraws by clearing, a mostly blank
// pane.
//
// While an update is open the view API — View, CursorState, CursorShape —
// keeps presenting the screen as it stood when the update opened. The grid
// underneath changes as usual and everything else (modes, history, text
// extraction, checkpoints) reads it live; only what the compositor paints
// is held back, and only until the update closes or lapses.

package vt

import "time"

// SyncTimeout bounds how long an open update holds the presented screen
// back. An application killed mid-repaint never closes its update, and
// whatever prints next (the shell prompt) must not sit behind a stale frame
// for longer than this.
const SyncTimeout = 200 * time.Millisecond

// syncMinGap is the closest two held updates may open. Holding one costs a
// copy of the screen; a stream that opens updates faster than any display
// could show them gets every one inside the gap passed through unheld —
// what all of them got before this mode was honored.
const syncMinGap = time.Millisecond

// syncState is the open update, if any, and the screen it holds.
type syncState struct {
	since  time.Time // when the open update began; zero when none is open
	copied time.Time // when the screen was last captured (see syncMinGap)
	epoch  uint64    // bumps each time an update opens or ends

	// The presented state, captured at open.
	screen     []line
	curX, curY int
	hide       bool
	shape      int
	hist       int    // history lines at open: presented row 0 follows them
	dropped    uint64 // histDropped at open, to find those lines again later
}

// syncOpen begins a synchronized update (CSI ?2026h), capturing the screen
// the view API presents until it ends. A second open inside an update that
// is still held changes nothing: the first one's screen stays the presented
// one, and its clock keeps running — a stream of opens that never close
// cannot hold the screen past SyncTimeout.
func (t *State) syncOpen() {
	s := &t.sync
	now := t.clock()
	if !s.since.IsZero() && now.Before(s.since.Add(SyncTimeout)) {
		return
	}
	if !s.since.IsZero() {
		// Reopening a lapsed update: the live screen has been the presented
		// one since the lapse, so this starts from scratch either way.
		s.since = time.Time{}
		s.epoch++
	}
	if now.Sub(s.copied) < syncMinGap {
		return
	}
	if len(s.screen) != t.rows || (t.rows > 0 && len(s.screen[0]) != t.cols) {
		s.screen = make([]line, t.rows)
		for y := range s.screen {
			s.screen[y] = make(line, t.cols)
		}
	}
	for y := range s.screen {
		copy(s.screen[y], t.lines[y])
	}
	s.curX, s.curY = t.cur.X, t.cur.Y
	s.hide = t.mode&ModeHide != 0
	s.shape = t.cursorShape
	s.hist, s.dropped = t.historyCount, t.histDropped
	s.since, s.copied = now, now
	s.epoch++
}

// syncEnd ends the open update, if any: on CSI ?2026l, and on anything that
// makes the captured screen meaningless (a resize, a reset).
func (t *State) syncEnd() {
	if t.sync.since.IsZero() {
		return
	}
	t.sync.since = time.Time{}
	t.sync.epoch++
}

// syncHeld reports whether the view API is presenting the captured screen:
// an update is open and has not lapsed.
func (t *State) syncHeld() bool {
	return !t.sync.since.IsZero() && t.clock().Before(t.sync.since.Add(SyncTimeout))
}

// syncViewLocked is View while an update is held: the same window, taken
// over the content as it stood at open — the history lines that existed
// then, followed by the captured screen. Lines the update has scrolled into
// history since are part of the repaint in progress and stay out of sight.
// The returned start is in live content coordinates, so a selection keeps
// mapping to the same text.
func (t *State) syncViewLocked(scroll, rows int) (view [][]Glyph, start int) {
	s := &t.sync
	scroll = clamp(scroll, 0, s.hist)
	// History lines dropped from the front of the ring since open: a line
	// that was at index i then is at i-gone now, or gone itself.
	gone := int(t.histDropped - s.dropped)
	top := s.hist - scroll
	view = make([][]Glyph, rows)
	for i := range view {
		var l line
		switch idx := top + i; {
		case idx < 0:
		case idx < s.hist:
			if j := idx - gone; j >= 0 && j < t.historyCount {
				l = t.historyLine(j)
			}
		case idx-s.hist < len(s.screen):
			l = s.screen[idx-s.hist]
		}
		view[i] = viewRow(l, t.cols)
	}
	return view, top - gone
}

// SyncPending reports whether a synchronized update is holding the
// presented screen back, and until when at the latest. A caller that
// repaints on change must repaint once more at that time if the update is
// still open by then: the lapse itself changes what View returns, and
// nothing else announces it.
func (t *Term) SyncPending() (until time.Time, pending bool) {
	t.State.lock()
	defer t.State.unlock()
	if !t.syncHeld() {
		return time.Time{}, false
	}
	return t.sync.since.Add(SyncTimeout), true
}

// Presented returns a counter that moves whenever a Write or Resize may
// have changed what the view API presents. Output that lands entirely
// inside one held update leaves it alone — the presented screen is still
// the one captured at open — so a caller comparing it around a Write can
// skip repaints that would resend the same picture.
func (t *Term) Presented() uint64 {
	t.State.lock()
	defer t.State.unlock()
	return t.presented
}
