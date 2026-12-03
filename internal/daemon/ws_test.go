package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/calper-ql/tide/internal/input"
	"github.com/calper-ql/tide/internal/layout"
	"github.com/calper-ql/tide/internal/protocol"
	"github.com/calper-ql/tide/internal/session"
)

// sink drains one client's frames so outbox writers never stall, and
// accumulates everything for content assertions.
type sink struct {
	mu     sync.Mutex
	data   bytes.Buffer
	types  []string
	copies []protocol.Message
}

func startSink(conn *protocol.Conn) *sink {
	s := &sink{}
	go func() {
		for {
			m, err := conn.Recv()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.types = append(s.types, m.Type)
			if m.Type == protocol.TypeCopy {
				s.copies = append(s.copies, m)
			}
			s.data.Write(m.Data)
			s.mu.Unlock()
		}
	}()
	return s
}

func (s *sink) sawCopy(target, text string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.copies {
		if m.Target == target && string(m.Data) == text {
			return true
		}
	}
	return false
}

func (s *sink) contains(sub string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Contains(s.data.String(), sub)
}

func (s *sink) sawType(typ string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.types {
		if t == typ {
			return true
		}
	}
	return false
}

func (s *sink) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			s.mu.Lock()
			tail := s.data.String()
			if len(tail) > 400 {
				tail = tail[len(tail)-400:]
			}
			s.mu.Unlock()
			t.Fatalf("timed out waiting for %s; tail: %q", what, tail)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// newTestWS builds a workspace over a private registry with one real shell
// pane and one attached pipe client.
func newTestWS(t *testing.T) (*ws, *protocol.Conn, *sink) {
	t.Helper()
	t.Setenv("SHELL", "/bin/sh") // hermetic panes; see start()
	root := t.TempDir()
	reg := session.NewRegistry(filepath.Join(t.TempDir(), "sessions.json"))
	if _, _, err := reg.Ensure(root); err != nil {
		t.Fatal(err)
	}
	d := &daemon{
		logf:     log.New(io.Discard, "", 0),
		registry: reg,
		socket:   filepath.Join(t.TempDir(), "test.sock"),
		sessions: map[string]*ws{},
		shutdown: make(chan struct{}),
	}
	w, err := newWS(d, root, session.Session{Root: root}, 100, 30)
	if err != nil {
		t.Fatal(err)
	}
	d.sessions[root] = w
	t.Cleanup(w.teardown)

	server, clientEnd := net.Pipe()
	sc := protocol.NewConn(server)
	cc := protocol.NewConn(clientEnd)
	s := startSink(cc)
	if _, err := w.attach(sc, 100, 30, func(frame []byte, clients, panes int) protocol.Message {
		return protocol.Message{Type: protocol.TypeRender, Data: frame}
	}); err != nil {
		t.Fatal(err)
	}
	return w, sc, s
}

func withWS(w *ws, f func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f()
}

// hitCenter returns the center cell of the first hit region of a kind.
func hitCenter(t *testing.T, w *ws, kind hitKind) (int, int) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, h := range w.hits {
		if h.kind == kind {
			return h.rect.X + h.rect.W/2, h.rect.Y + h.rect.H/2
		}
	}
	t.Fatalf("no hit region of kind %d; hits: %+v", kind, w.hits)
	return 0, 0
}

// lowerPaneSplitButton locates the [+] button on the divider bar — the
// bar (and button) belonging to the LOWER pane of a stack.
func lowerPaneSplitButton(t *testing.T, w *ws, s *sink) (int, int) {
	t.Helper()
	var sx, sy int
	s.waitFor(t, "divider [+] in hitmap", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		lower := ""
		for _, h := range w.hits {
			if h.kind == hitPaneBar && h.hasBorder {
				lower = h.pane
			}
		}
		if lower == "" {
			return false
		}
		for _, h := range w.hits {
			if h.kind == hitPaneSplit && h.pane == lower {
				sx, sy = h.rect.X+1, h.rect.Y
				return true
			}
		}
		return false
	})
	return sx, sy
}

func press(x, y int) []byte   { return []byte(fmt.Sprintf("\x1b[<0;%d;%dM", x+1, y+1)) }
func rclick(x, y int) []byte  { return []byte(fmt.Sprintf("\x1b[<2;%d;%dM", x+1, y+1)) }
func release(x, y int) []byte { return []byte(fmt.Sprintf("\x1b[<0;%d;%dm", x+1, y+1)) }
func motion(x, y int) []byte  { return []byte(fmt.Sprintf("\x1b[<32;%d;%dM", x+1, y+1)) }
func wheelUp(x, y int) []byte { return []byte(fmt.Sprintf("\x1b[<64;%d;%dM", x+1, y+1)) }

// menuClick runs an open overlay item by label through the real hitmap.
func menuClick(t *testing.T, w *ws, conn *protocol.Conn, label string) {
	t.Helper()
	w.mu.Lock()
	idx := -1
	if w.overlay != nil {
		for i, it := range w.overlay.items {
			if strings.HasPrefix(it.label, label) {
				idx = i
				break
			}
		}
	}
	if idx == -1 {
		w.mu.Unlock()
		t.Fatalf("no overlay item %q", label)
	}
	frame := w.renderLocked() // rebuild hitmap with the overlay present
	_ = frame
	var target *hitRegion
	for i := range w.hits {
		if w.hits[i].kind == hitMenuItem && w.hits[i].item == idx {
			target = &w.hits[i]
			break
		}
	}
	if target == nil {
		w.mu.Unlock()
		t.Fatalf("overlay item %q not in hitmap", label)
	}
	x, y := target.rect.X+1, target.rect.Y
	w.mu.Unlock()
	w.handleInput(conn, press(x, y))
	w.handleInput(conn, release(x, y))
}

func TestBarRendersAndDetachButtonWorks(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "bar with tab", func() bool { return s.contains("1:") && s.contains("detach") })

	x, y := hitCenter(t, w, hitDetach)
	w.handleInput(conn, press(x, y))
	w.handleInput(conn, release(x, y))
	s.waitFor(t, "detached frame", func() bool { return s.sawType(protocol.TypeDetached) })
}

func TestContextMenuSplitCreatesPaneAndBorder(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })

	// A click (press+release, no motion) on the outer-ring left edge opens
	// the directional split menu for the window abutting it (window-centric
	// model): the left edge defaults to splitting that pane leftward.
	w.handleInput(conn, press(0, 5))
	w.handleInput(conn, release(0, 5))
	s.waitFor(t, "edge menu", func() bool { return s.contains("← New pane left") })

	menuClick(t, w, conn, "← New pane left")
	s.waitFor(t, "two panes", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.lay.CountPanes() == 2 && len(w.borders) == 1
	})

	// The layout change is checkpointed: a stored layout exists and lists
	// both panes.
	stored, _ := w.d.registry.Get(w.root)
	if len(stored.Layout) == 0 {
		t.Fatal("layout not checkpointed after split")
	}
	var l layout.Layout
	if err := json.Unmarshal(stored.Layout, &l); err != nil || len(l.PaneIDs()) != 2 {
		t.Fatalf("stored layout = %s (%v)", stored.Layout, err)
	}
}

func TestSelectionCtrlCCopiesThenSecondCtrlCReachesShell(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })

	// Plant deterministic content straight into the pane grid and select it
	// via synthetic coordinates (the mouse path is covered separately).
	var paneID string
	withWS(w, func() {
		paneID = w.lay.FocusedPane()
		p := w.panes[paneID]
		p.term.Write([]byte("\r\nSELECT-ME-TEXT\r\n"))
		_, rows, _ := p.term.ContentSize()
		// find the marker's content line
		view, hist := p.term.View(0, rows)
		for i, line := range view {
			text := ""
			for _, g := range line {
				if g.Char != 0 {
					text += string(g.Char)
				}
			}
			if strings.Contains(text, "SELECT-ME-TEXT") {
				w.sel = selectionState{pane: paneID, exists: true, aLine: hist + i, aX: 0, eLine: hist + i, eX: 13}
				break
			}
		}
		if !w.sel.exists {
			t.Fatal("marker line not found in pane view")
		}
	})

	// Ctrl+C with a selection: copy, never SIGINT (ratified ruling).
	w.handleInput(conn, []byte{0x03})
	s.waitFor(t, "OSC 52 clipboard write", func() bool { return s.contains("\x1b]52;c;") })
	s.waitFor(t, "native clipboard copy frame", func() bool {
		return s.sawCopy(protocol.CopyClipboard, "SELECT-ME-TEXT")
	})
	withWS(w, func() {
		if w.sel.exists {
			t.Fatal("selection must clear on copy (second Ctrl+C interrupts)")
		}
		if string(w.clip) != "SELECT-ME-TEXT" {
			t.Fatalf("internal clipboard = %q", w.clip)
		}
	})
	s.waitFor(t, "copy flash", func() bool { return s.contains("copied 14 chars") })
}

func TestPasteGuardConfirmsMultilineIntoBareShell(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })

	withWS(w, func() { w.clip = []byte("rm -rf a\nrm -rf b\nrm -rf c") })
	w.handleInput(conn, []byte{0x16}) // Ctrl+V
	s.waitFor(t, "paste guard", func() bool { return s.contains("Paste 3 lines") })

	// Esc cancels; nothing reaches the shell.
	w.handleInput(conn, []byte{0x1b})
	time.Sleep(80 * time.Millisecond) // allow the ESC-flush timer to fire
	withWS(w, func() {
		if w.overlay != nil {
			t.Fatal("Esc must close the paste guard")
		}
	})
}

func TestWheelScrollsIntoHistoryAndKeyReturnsLive(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })

	var paneID string
	withWS(w, func() {
		paneID = w.lay.FocusedPane()
		p := w.panes[paneID]
		for i := 0; i < 120; i++ {
			fmt.Fprintf(p.term, "history-filler-%d\r\n", i)
		}
		w.dirtyPanes[paneID] = true
	})
	x, y := hitCenter(t, w, hitPane)
	for i := 0; i < 4; i++ {
		w.handleInput(conn, wheelUp(x, y))
	}
	s.waitFor(t, "scroll indicator", func() bool { return s.contains("SCROLL") })
	withWS(w, func() {
		if w.scroll[paneID] == 0 {
			t.Fatal("wheel up must scroll back")
		}
	})

	// Any key snaps back to live (and goes to the shell).
	w.handleInput(conn, []byte("x"))
	withWS(w, func() {
		if w.scroll[paneID] != 0 {
			t.Fatal("a keystroke must return the pane to live")
		}
	})
}

// TestWheelScrollDoesNotClearScreen pins the no-flash fix for scrolling: a
// wheel notch, and the snap back to live, repaint the pane and the bar's
// indicator in place. Promoting either to an all-dirty render clears the
// screen (\x1b[2J) and rebuilds it once per notch — on a fast scroll that is
// a strobe of half-drawn frames on black.
func TestWheelScrollDoesNotClearScreen(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })

	withWS(w, func() {
		paneID := w.lay.FocusedPane()
		p := w.panes[paneID]
		for i := 0; i < 120; i++ {
			fmt.Fprintf(p.term, "history-filler-%d\r\n", i)
		}
		w.renderLocked() // clean slate: nothing dirty going in

		w.wheelLocked(conn, paneID, input.Event{Type: input.EvMouse, Mouse: input.MouseWheelUp})
		if w.scroll[paneID] != wheelStep {
			t.Fatalf("scroll = %d after one notch up, want %d", w.scroll[paneID], wheelStep)
		}
		if w.allDirty {
			t.Fatal("a wheel notch was promoted to an all-dirty render (full clear + repaint)")
		}
		if !w.dirtyPanes[paneID] {
			t.Fatal("a wheel notch did not dirty the scrolled pane")
		}
		frame := w.renderLocked()
		if bytes.Contains(frame, []byte("\x1b[2J")) {
			t.Fatal("the scroll frame cleared the whole screen (the flash)")
		}
		// Everything the notch changed still paints without the clear.
		for _, want := range []string{"SCROLL 3", " +3 ", "history-filler-"} {
			if !bytes.Contains(frame, []byte(want)) {
				t.Fatalf("scroll frame is missing %q", want)
			}
		}

		w.snapLiveLocked(paneID)
		if w.allDirty {
			t.Fatal("snapping back to live was promoted to an all-dirty render")
		}
		frame = w.renderLocked()
		if bytes.Contains(frame, []byte("\x1b[2J")) {
			t.Fatal("the snap-to-live frame cleared the whole screen")
		}
		if bytes.Contains(frame, []byte("SCROLL")) || bytes.Contains(frame, []byte(" +3 ")) {
			t.Fatal("the snap-to-live frame still shows the scroll indicator")
		}
		if !bytes.Contains(frame, []byte("history-filler-119")) {
			t.Fatal("the snap-to-live frame did not repaint the live view")
		}
	})
}

func TestKittyCtrlShiftEDetaches(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	w.handleInput(conn, []byte("\x1b[101;6u")) // kitty: 'e' with Shift+Ctrl
	s.waitFor(t, "detached", func() bool { return s.sawType(protocol.TypeDetached) })
}

func TestNewTabAndSwitch(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })

	x, y := hitCenter(t, w, hitNewTab)
	w.handleInput(conn, press(x, y))
	w.handleInput(conn, release(x, y))
	s.waitFor(t, "second tab", func() bool { return s.contains("2:") })
	withWS(w, func() {
		if len(w.lay.Tabs) != 2 || w.lay.Active != 1 {
			t.Fatalf("tabs=%d active=%d", len(w.lay.Tabs), w.lay.Active)
		}
	})

	// Click the first tab label to switch back.
	w.mu.Lock()
	var tab0 *hitRegion
	for i := range w.hits {
		if w.hits[i].kind == hitTabLabel && w.hits[i].tab == 0 {
			tab0 = &w.hits[i]
			break
		}
	}
	if tab0 == nil {
		w.mu.Unlock()
		t.Fatal("tab 0 not clickable")
	}
	tx, ty := tab0.rect.X+1, tab0.rect.Y
	w.mu.Unlock()
	w.handleInput(conn, press(tx, ty))
	w.handleInput(conn, release(tx, ty))
	withWS(w, func() {
		if w.lay.Active != 0 {
			t.Fatalf("active tab = %d, want 0", w.lay.Active)
		}
	})
}

func TestBorderDragResizes(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() { w.actionSplitLocked(w.lay.FocusedPane(), layout.SplitRight) })
	// The hitmap refreshes on the next (async) render.
	s.waitFor(t, "border in hitmap", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, h := range w.hits {
			if h.kind == hitBorder {
				return true
			}
		}
		return false
	})

	var before map[string]layout.Rect
	withWS(w, func() {
		before = map[string]layout.Rect{}
		for id, r := range w.rects {
			before[id] = r
		}
	})
	bx, by := hitCenter(t, w, hitBorder)
	w.handleInput(conn, press(bx, by))
	w.handleInput(conn, motion(bx+8, by))
	w.handleInput(conn, release(bx+8, by))
	withWS(w, func() {
		changed := false
		for id, r := range w.rects {
			if before[id] != r {
				changed = true
			}
		}
		if !changed {
			t.Fatal("border drag did not resize panes")
		}
	})
}

func TestMouseDragSelectionFeedsPrimary(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })

	withWS(w, func() {
		p := w.panes[w.lay.FocusedPane()]
		p.term.Write([]byte("\rDRAG-TARGET-LINE\r\n"))
	})
	// Drag across the first content row (row 2: session bar, pane bar,
	// then content).
	w.handleInput(conn, press(1, 2))
	w.handleInput(conn, motion(10, 2))
	w.handleInput(conn, release(10, 2))
	s.waitFor(t, "primary selection write", func() bool { return s.contains("\x1b]52;p;") })
	s.waitFor(t, "native primary copy frame", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, m := range s.copies {
			if m.Target == protocol.CopyPrimary && len(m.Data) > 0 {
				return true
			}
		}
		return false
	})
	withWS(w, func() {
		if !w.sel.exists {
			t.Fatal("drag must leave a visible selection")
		}
	})
}

func TestPaneMenuButtonAndSessionMenu(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })

	// The [≡] button opens the pane menu (reachable without right-click —
	// macOS Terminal.app never forwards those).
	x, y := hitCenter(t, w, hitPaneMenu)
	w.handleInput(conn, press(x, y))
	w.handleInput(conn, release(x, y))
	s.waitFor(t, "pane menu", func() bool { return s.contains("Close Pane") })
	withWS(w, func() {
		// Splitting is spatial now (window edges), so the pane menu carries no
		// Split items; session actions never appear here either.
		for _, it := range w.overlay.items {
			if strings.HasPrefix(it.label, "Kill Session") {
				t.Fatalf("pane menu must not contain %q", it.label)
			}
			if strings.HasPrefix(it.label, "Split") {
				t.Fatalf("pane menu must not contain Split items (splitting is on window edges now): %q", it.label)
			}
		}
	})
	w.handleInput(conn, []byte{0x1b}) // Esc closes
	time.Sleep(80 * time.Millisecond)

	// The project segment opens the session menu.
	sx, sy := hitCenter(t, w, hitSessionMenu)
	w.handleInput(conn, press(sx, sy))
	w.handleInput(conn, release(sx, sy))
	s.waitFor(t, "session menu", func() bool { return s.contains("Kill Session") && s.contains("New Tab") })
}

func TestStackedSplitBarIsDividerAndDraggable(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() { w.actionSplitLocked(w.lay.FocusedPane(), layout.SplitDown) })

	// The lower pane's bar IS the divider: a hitPaneBar region carrying a
	// border must appear (and no double border row exists — rects tile).
	var barX, barY int
	s.waitFor(t, "divider bar in hitmap", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, h := range w.hits {
			if h.kind == hitPaneBar && h.hasBorder {
				barX, barY = h.rect.X+h.rect.W/2, h.rect.Y
				return true
			}
		}
		return false
	})

	var before map[string]layout.Rect
	withWS(w, func() {
		before = map[string]layout.Rect{}
		for id, r := range w.rects {
			before[id] = r
		}
	})
	// Drag the bar down: resizes.
	w.handleInput(conn, press(barX, barY))
	w.handleInput(conn, motion(barX, barY+3))
	w.handleInput(conn, release(barX, barY+3))
	withWS(w, func() {
		changed := false
		for id, r := range w.rects {
			if before[id] != r {
				changed = true
			}
		}
		if !changed {
			t.Fatal("bar-divider drag did not resize")
		}
	})

	// A click (no motion) on a pane bar focuses but NEVER opens a menu —
	// bars are focus/drag handles, i3-style: clicking a title bar focuses,
	// period. Splitting lives on the [+] button and the window's edges.
	var clickX, clickY int
	withWS(w, func() {
		for _, h := range w.hits {
			if h.kind == hitPaneBar {
				clickX, clickY = h.rect.X+2, h.rect.Y
				break
			}
		}
	})
	w.handleInput(conn, press(clickX, clickY))
	w.handleInput(conn, release(clickX, clickY))
	time.Sleep(100 * time.Millisecond)
	withWS(w, func() {
		if w.overlay != nil {
			t.Fatalf("bar click must not open a menu (bars are focus handles); got %q", w.overlay.title)
		}
	})

	// The [+] button is the visible split affordance on every bar.
	sx, sy := hitCenter(t, w, hitPaneSplit)
	w.handleInput(conn, press(sx, sy))
	w.handleInput(conn, release(sx, sy))
	s.waitFor(t, "split menu from [+]", func() bool { return s.contains("New pane") })
}

func TestCornerDragResizesBothAxes(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() {
		a := w.lay.FocusedPane()
		w.actionSplitLocked(a, layout.SplitRight) // A | B (focus B)
		w.actionSplitLocked(w.lay.FocusedPane(), layout.SplitDown)
	})

	// Corner: the vertical border column at the stacked divider's row.
	var cx, cy int
	s.waitFor(t, "corner in layout", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		var vb, hb *layout.Border
		for i := range w.borders {
			if w.borders[i].Vertical {
				vb = &w.borders[i]
			} else {
				hb = &w.borders[i]
			}
		}
		if vb == nil || hb == nil {
			return false
		}
		cx, cy = vb.Rect.X, hb.Rect.Y
		return true
	})
	// The hitmap rebuilds on the next coalesced render; pressing before
	// that would hit the pre-split regions.
	s.waitFor(t, "hitmap rebuilt", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, h := range w.hits {
			if h.kind == hitBorder {
				return true
			}
		}
		return false
	})

	type dims struct{ w, h int }
	snap := func() map[string]dims {
		out := map[string]dims{}
		for id, r := range w.rects {
			out[id] = dims{r.W, r.H}
		}
		return out
	}
	var before map[string]dims
	withWS(w, func() { before = snap() })

	w.handleInput(conn, press(cx, cy))
	w.handleInput(conn, motion(cx-5, cy+3))
	w.handleInput(conn, release(cx-5, cy+3))

	withWS(w, func() {
		after := snap()
		widthChanged, heightChanged := false, false
		for id, d := range after {
			if before[id].w != d.w {
				widthChanged = true
			}
			if before[id].h != d.h {
				heightChanged = true
			}
		}
		if !widthChanged || !heightChanged {
			t.Fatalf("corner drag must resize both axes: width=%v height=%v\nbefore=%v\nafter=%v",
				widthChanged, heightChanged, before, after)
		}
	})
}

// TestEdgeMenuSplitsOneWindow pins the window-centric model: the [+] on
// the divider bar belongs to the LOWER pane, and "new pane right" from it
// splits just that one window — the new pane sits beside the lower pane
// only, not the whole stack at full height.
func TestEdgeMenuSplitsOneWindow(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() { w.actionSplitLocked(w.lay.FocusedPane(), layout.SplitDown) })

	sx, sy := lowerPaneSplitButton(t, w, s)
	w.handleInput(conn, press(sx, sy))
	w.handleInput(conn, release(sx, sy))
	s.waitFor(t, "split menu", func() bool { return s.contains("→ New pane right") })
	menuClick(t, w, conn, "→ New pane right")

	s.waitFor(t, "three panes", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.lay.CountPanes() == 3
	})
	withWS(w, func() {
		r, ok := w.rects[w.lay.FocusedPane()]
		if !ok {
			t.Fatal("new pane has no rect")
		}
		if r.Y <= w.area.Y || r.H >= w.area.H {
			t.Fatalf("new pane rect = %+v; a window-scoped split must sit beside the LOWER pane only (Y>%d, H<%d)",
				r, w.area.Y, w.area.H)
		}
	})
}

func TestBoxGlyphResolvesArms(t *testing.T) {
	cases := []struct {
		up, down, left, right int
		want                  string
	}{
		{armNone, armLight, armLight, armLight, "┬"},  // border drops below only
		{armLight, armLight, armLight, armLight, "┼"}, // continuous cross
		{armLight, armLight, armNone, armLight, "├"},  // left ring at a divider row
		{armLight, armLight, armLight, armNone, "┤"},  // right ring at a divider row
		{armNone, armLight, armNone, armLight, "╭"},   // top-left corner (rounded)
		{armNone, armLight, armLight, armNone, "╮"},   // top-right corner (rounded)
		{armLight, armNone, armLight, armLight, "┴"},  // border dead-ending into a bar
		{armLight, armNone, armHeavy, armHeavy, "┷"},  // …into a HOVERED bar
		{armHeavy, armHeavy, armNone, armNone, "┃"},   // hovered border, plain run
		{armHeavy, armHeavy, armLight, armNone, "┨"},  // hovered border, bar tees in left
		{armHeavy, armHeavy, armNone, armLight, "┠"},  // hovered border, bar tees in right
		{armHeavy, armHeavy, armLight, armLight, "╂"}, // hovered border, bars both sides
		{armLight, armNone, armHeavy, armHeavy, "┷"},  // hovered bottom ring over a ┴
		{armLight, armNone, armNone, armHeavy, "┕"},   // hovered bottom ring, left corner
		{armLight, armNone, armHeavy, armNone, "┙"},   // hovered bottom ring, right corner
		{armNone, armNone, armLight, armHeavy, "╼"},   // strip end tapering into the light run
		{armHeavy, armLight, armNone, armNone, "╿"},   // hovered border tapering into the ring ┴
		{armNone, armNone, armNone, armNone, " "},     // no arms at all
	}
	for _, c := range cases {
		if g := boxGlyph(c.up, c.down, c.left, c.right); g != c.want {
			t.Errorf("boxGlyph(%d,%d,%d,%d) = %q, want %q", c.up, c.down, c.left, c.right, g, c.want)
		}
	}
	for i, g := range boxGlyphs {
		if g == "" {
			t.Errorf("boxGlyphs[%d] is empty — every arm combination must resolve", i)
		}
	}
}

// TestMisalignedBarJunctionHasNoPhantomArm pins the phantom-arm fix: with the
// left column stacked (upper/lower) beside one tall right pane, the lower-left
// bar's junction into the shared border must be a ┤ — the old code assumed a
// line continued to the right of any interior column and stamped a ┼ whose
// right arm poked into the right pane's row.
func TestMisalignedBarJunctionHasNoPhantomArm(t *testing.T) {
	w, _, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() {
		left := w.lay.FocusedPane()
		w.actionSplitLocked(left, layout.SplitRight) // L | R (focus moves to R)
		w.actionSplitLocked(left, layout.SplitDown)  // stack the left column
	})
	s.waitFor(t, "three panes", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.lay.CountPanes() == 3
	})
	withWS(w, func() {
		w.allDirty = true
		frame := string(w.renderLocked())
		if strings.Contains(frame, "┼") {
			t.Fatal("frame contains a ┼ — a junction grew an arm into a pane with no line there")
		}
		if !strings.Contains(frame, "┤") {
			t.Fatal("frame has no ┤ — the lower-left bar should tee into the shared border")
		}
	})
}

// TestBorderDeadEndIntoWiderBarGetsTee pins the mid-span junction: a vertical
// border between two top panes that ends at a full-width pane's bar below
// must land on a ┴ in that bar, not hang over a flat ─.
func TestBorderDeadEndIntoWiderBarGetsTee(t *testing.T) {
	w, _, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() {
		top := w.lay.FocusedPane()
		w.actionSplitLocked(top, layout.SplitDown)  // top / bottom (full width)
		w.actionSplitLocked(top, layout.SplitRight) // top becomes A | B
	})
	s.waitFor(t, "three panes", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.lay.CountPanes() == 3
	})
	withWS(w, func() {
		var vb *layout.Border
		for i := range w.borders {
			if w.borders[i].Vertical {
				vb = &w.borders[i]
			}
		}
		if vb == nil {
			t.Fatal("no vertical border between the top panes")
		}
		barRow := vb.Rect.Y + vb.Rect.H
		if barRow >= w.rows-1 {
			t.Fatalf("border reaches the bottom ring (ends at %d) — layout does not exercise the mid-span case", barRow)
		}
		if !w.lineAboveLocked(vb.Rect.X, barRow) {
			t.Fatal("no line above the bar row at the border column — test premise broken")
		}
		w.allDirty = true
		frame := string(w.renderLocked())
		if !strings.Contains(frame, "┴") {
			t.Fatal("frame has no ┴ — the border dead-ends into the full-width bar over a flat ─")
		}
	})
}

// TestSplitAboveLeavesTeeNotCross pins the junction fix: after dropping a
// full-width pane above an L|R split, the L|R border starts at the divider
// row with nothing above it, so its top junction is a ┬ (no line above), not
// a ├/┤/┼ poking up into the new pane.
func TestSplitAboveLeavesTeeNotCross(t *testing.T) {
	w, _, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() {
		w.actionSplitLocked(w.lay.FocusedPane(), layout.SplitRight) // L | R
		w.actionSplitNodeLocked(w.lay.Active, w.lay.ActiveTab().Root, layout.SplitUp)
	})
	withWS(w, func() {
		var vb *layout.Border
		for i := range w.borders {
			if w.borders[i].Vertical {
				vb = &w.borders[i]
			}
		}
		if vb == nil {
			t.Fatal("no vertical border between L and R")
		}
		if w.lineAboveLocked(vb.Rect.X, vb.Rect.Y) {
			t.Fatalf("border at (%d,%d) reports a line above it — its top junction would render ┼/├/┤, not ┬",
				vb.Rect.X, vb.Rect.Y)
		}
	})
}

// TestRingHoverLightsOnlyThePaneSegment pins that hovering a flat ring edge
// previews only the abutting window's own segment — hovering under the right
// pane must not light the left pane's bottom.
func TestRingHoverLightsOnlyThePaneSegment(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() { w.actionSplitLocked(w.lay.FocusedPane(), layout.SplitRight) }) // L | R

	var rx, rw, ry int
	s.waitFor(t, "right pane laid out", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		if len(w.borders) == 0 {
			return false
		}
		for _, r := range w.rects {
			if r.X > w.area.X && r.X+r.W == w.area.X+w.area.W { // the right column
				rx, rw, ry = r.X, r.W, w.rows-1
				return true
			}
		}
		return false
	})
	// Hover the bottom ring under the right pane's mid-column (clear of the ┴).
	hx := rx + rw/2
	w.handleInput(conn, []byte(fmt.Sprintf("\x1b[<35;%d;%dM", hx+1, ry+1)))
	withWS(w, func() {
		if len(w.hover.strips) != 1 {
			t.Fatalf("ring hover strips = %+v, want exactly the right pane's segment", w.hover.strips)
		}
		st := w.hover.strips[0]
		if st.X != rx || st.W != rw {
			t.Fatalf("bottom hover strip = %+v, want X=%d W=%d (only the right pane)", st, rx, rw)
		}
		if st.X == 0 && st.W == w.cols {
			t.Fatal("bottom hover lit the whole edge instead of one window")
		}
	})
}

// TestHoverRepaintDoesNotClearScreen pins the no-flicker fix: a hover
// transition is a chrome-only repaint — it must NOT emit a full-screen clear
// (\x1b[2J) or be promoted to an all-dirty render, which would blank and
// rebuild the whole screen (incl. every pane's content) on each pointer step.
func TestHoverRepaintDoesNotClearScreen(t *testing.T) {
	w, _, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() { w.actionSplitLocked(w.lay.FocusedPane(), layout.SplitRight) }) // L | R

	var bx, by int
	s.waitFor(t, "vertical border", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, b := range w.borders {
			if b.Vertical {
				bx, by = b.Rect.X, b.Rect.Y+b.Rect.H/2 // mid-border, clear of junctions
				return true
			}
		}
		return false
	})

	withWS(w, func() {
		w.renderLocked() // rebuild the hitmap for the post-split layout
		// Clean slate, then move the pointer onto the divider.
		w.hover = hoverState{}
		w.allDirty, w.chromeDirty = false, false
		w.updateHoverLocked(bx, by)
		if len(w.hover.strips) == 0 {
			t.Fatalf("hover over the divider lit nothing; strips=%+v", w.hover.strips)
		}
		if w.allDirty {
			t.Fatal("hover promoted to an all-dirty render (full clear + content redraw)")
		}
		if !w.chromeDirty {
			t.Fatal("hover did not request a chrome repaint")
		}
		frame := w.renderLocked()
		if bytes.Contains(frame, []byte("\x1b[2J")) {
			t.Fatal("hover frame cleared the whole screen (the flicker)")
		}
		if !bytes.Contains(frame, []byte("┃")) {
			t.Fatal("chrome repaint did not draw the hover highlight")
		}
	})
}

// TestFramesAreSynchronizedUpdates pins that every composed frame — full
// repaint, chrome-only, content-only, nothing-dirty — is exactly one
// synchronized update (mode 2026): opened first, closed last. A client
// terminal that honors the mode then never presents a frame half-drawn,
// which matters most for the full repaints that still clear the screen.
func TestFramesAreSynchronizedUpdates(t *testing.T) {
	w, _, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	if !s.contains(syncBegin) || !s.contains(syncEnd) {
		t.Fatal("the attach frame is not a synchronized update")
	}

	withWS(w, func() {
		paneID := w.lay.FocusedPane()
		check := func(kind string, frame []byte) {
			t.Helper()
			if !bytes.HasPrefix(frame, []byte(syncBegin)) {
				t.Fatalf("%s frame does not open a synchronized update first: %q", kind, frame[:min(len(frame), 24)])
			}
			if !bytes.HasSuffix(frame, []byte(syncEnd)) {
				t.Fatalf("%s frame does not close its synchronized update last", kind)
			}
			if n := bytes.Count(frame, []byte(syncBegin)); n != 1 {
				t.Fatalf("%s frame opens %d synchronized updates, want 1", kind, n)
			}
			if n := bytes.Count(frame, []byte(syncEnd)); n != 1 {
				t.Fatalf("%s frame closes %d synchronized updates, want 1", kind, n)
			}
		}
		w.allDirty = true
		full := w.renderLocked()
		check("full", full)
		if !bytes.Contains(full, []byte("\x1b[2J")) {
			t.Fatal("a full repaint no longer clears; this test assumed it does")
		}
		w.chromeDirty = true
		check("chrome", w.renderLocked())
		w.dirtyPanes[paneID] = true
		check("content", w.renderLocked())
		check("idle", w.renderLocked())
	})
}

// TestRingCornerSplitsFullWidth pins the container-level (full-span) split:
// from the ┴ where the L|R divider meets the bottom ring, "below — full
// width" drops a pane spanning BOTH columns, not just one window.
func TestRingCornerSplitsFullWidth(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() { w.actionSplitLocked(w.lay.FocusedPane(), layout.SplitRight) }) // L | R

	var bx, by int
	s.waitFor(t, "vertical border", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, b := range w.borders {
			if b.Vertical {
				bx, by = b.Rect.X, w.rows-1 // the ┴ on the bottom ring
				return true
			}
		}
		return false
	})
	w.handleInput(conn, press(bx, by))
	w.handleInput(conn, release(bx, by))
	s.waitFor(t, "span menu", func() bool { return s.contains("↓ New pane below — full width") })
	menuClick(t, w, conn, "↓ New pane below — full width")

	s.waitFor(t, "three panes", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.lay.CountPanes() == 3
	})
	withWS(w, func() {
		r, ok := w.rects[w.lay.FocusedPane()]
		if !ok {
			t.Fatal("new pane has no rect")
		}
		if r.W != w.area.W {
			t.Fatalf("new pane width = %d, want full area width %d (spans both columns)", r.W, w.area.W)
		}
		root := w.lay.ActiveTab().Root
		if root.Dir != layout.SplitDown || len(root.Children) != 2 {
			t.Fatalf("root should be a 2-child stack after a full-width split below, got %+v", root)
		}
	})
}

// TestDividerTopEdgeInsertsAbove pins that a stacked divider belongs to
// the LOWER pane: "new pane above" from its [+] menu inserts a pane
// between the two, keeping one full-width stack.
func TestDividerTopEdgeInsertsAbove(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() { w.actionSplitLocked(w.lay.FocusedPane(), layout.SplitDown) })
	sx, sy := lowerPaneSplitButton(t, w, s)
	w.handleInput(conn, press(sx, sy))
	w.handleInput(conn, release(sx, sy))
	s.waitFor(t, "split menu", func() bool { return s.contains("↑ New pane above") })
	menuClick(t, w, conn, "↑ New pane above")
	s.waitFor(t, "three stacked panes", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.lay.CountPanes() == 3
	})
	withWS(w, func() {
		// All three tile the full width: still one stack, new pane between.
		root := w.lay.ActiveTab().Root
		if root.Dir != layout.SplitDown || len(root.Children) != 3 {
			t.Fatalf("expected a 3-run stack, got %+v", root)
		}
		if root.Children[1].Pane != w.lay.FocusedPane() {
			t.Fatalf("new pane must sit at the boundary (middle), got order %+v", root.Children)
		}
	})
}

func TestHoverHighlightsBorderAndCorner(t *testing.T) {
	w, conn, s := newTestWS(t)
	s.waitFor(t, "first frame", func() bool { return s.contains("1:") })
	withWS(w, func() {
		a := w.lay.FocusedPane()
		w.actionSplitLocked(a, layout.SplitRight)
		w.actionSplitLocked(w.lay.FocusedPane(), layout.SplitDown)
	})
	var vbX, vbY, hbY int
	s.waitFor(t, "borders in layout", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		var v, h *layout.Border
		for i := range w.borders {
			if w.borders[i].Vertical {
				v = &w.borders[i]
			} else {
				h = &w.borders[i]
			}
		}
		if v == nil || h == nil {
			return false
		}
		vbX, vbY, hbY = v.Rect.X, v.Rect.Y+2, h.Rect.Y
		return true
	})
	s.waitFor(t, "hitmap rebuilt", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, h := range w.hits {
			if h.kind == hitBorder {
				return true
			}
		}
		return false
	})

	// Bare motion over the border (no button): the strip lights up heavy.
	w.handleInput(conn, []byte(fmt.Sprintf("\x1b[<35;%d;%dM", vbX+1, vbY+1)))
	s.waitFor(t, "border hover", func() bool { return s.contains("┃") })
	withWS(w, func() {
		if len(w.hover.strips) != 1 {
			t.Fatalf("border hover strips = %+v", w.hover)
		}
	})

	// Motion to the corner: the bar joins the highlight (both axes shown).
	w.handleInput(conn, []byte(fmt.Sprintf("\x1b[<35;%d;%dM", vbX+1, hbY+1)))
	withWS(w, func() {
		if len(w.hover.strips) != 1 || len(w.hover.bars) != 1 {
			t.Fatalf("corner hover must carry border AND bar: %+v", w.hover)
		}
	})

	// Motion into content clears it.
	w.handleInput(conn, []byte("\x1b[<35;5;5M"))
	withWS(w, func() {
		if w.hover.key != "" {
			t.Fatalf("content hover must clear: %+v", w.hover)
		}
	})
}
