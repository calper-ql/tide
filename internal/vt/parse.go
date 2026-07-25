// Ported from vt10x (github.com/hinshun/vt10x), MIT licensed — see LICENSE-vt10x.
// Local changes are marked with "tide:" comments.

package vt

import "github.com/mattn/go-runewidth"

func isControlCode(c rune) bool {
	return c < 0x20 || c == 0177
}

func (t *State) parse(c rune) {
	t.logf("%q", string(c))
	if isControlCode(c) {
		if t.handleControlCodes(c) || t.cur.Attr.Mode&attrGfx == 0 {
			// tide: a control code at ground ends the run of printable text,
			// so REP (CSI b) has no glyph to repeat (matches st's term.lastc).
			// ESC starts a sequence, though — it must NOT clear lastChar, or
			// the very CSI b that follows would find nothing to repeat.
			if c != 033 {
				t.lastChar = 0
			}
			return
		}
	}
	// TODO: update selection; see st.c:2450

	if t.mode&ModeWrap != 0 && t.cur.State&cursorWrapNext != 0 {
		t.lines[t.cur.Y][t.cur.X].Mode |= attrWrap
		t.newline(true)
	}

	// tide: double-width glyphs occupy a lead cell plus a dummy cell, like
	// real terminals; zero-width runes (combining marks) are not modeled.
	switch runewidth.RuneWidth(c) {
	case 0:
		return
	case 2:
		if t.cur.X >= t.cols-1 {
			if t.mode&ModeWrap != 0 {
				t.lines[t.cur.Y][t.cur.X].Mode |= attrWrap
				t.newline(true)
			} else if t.cols >= 2 {
				t.moveTo(t.cols-2, t.cur.Y)
			} else {
				return
			}
		}
		// tide: IRM (insert mode) shifts the tail right before placing.
		if t.mode&ModeInsert != 0 {
			t.insertBlanks(2)
		}
		x, y := t.cur.X, t.cur.Y
		t.setChar(c, &t.cur.Attr, x, y)
		t.lines[y][x].Mode |= attrWide
		t.setChar(0, &t.cur.Attr, x+1, y)
		t.lines[y][x+1].Char = 0
		t.lines[y][x+1].Mode |= attrWideDummy
		t.lastChar = c
		if x+2 < t.cols {
			t.moveTo(x+2, y)
		} else {
			t.moveTo(t.cols-1, y)
			t.cur.State |= cursorWrapNext
		}
		return
	}

	if t.mode&ModeInsert != 0 { // tide: IRM
		t.insertBlanks(1)
	}
	t.setChar(c, &t.cur.Attr, t.cur.X, t.cur.Y)
	t.lastChar = c
	if t.cur.X+1 < t.cols {
		t.moveTo(t.cur.X+1, t.cur.Y)
	} else {
		t.cur.State |= cursorWrapNext
	}
}

func (t *State) parseEsc(c rune) {
	if t.handleControlCodes(c) {
		return
	}
	next := t.parse
	t.logf("%q", string(c))
	switch c {
	case '[':
		next = t.parseEscCSI
	case '#':
		next = t.parseEscTest
	case 'P', // DCS - Device Control String
		'_', // APC - Application Program Command
		'^', // PM - Privacy Message
		']', // OSC - Operating System Command
		'k': // old title set compatibility
		t.str.reset()
		t.str.typ = c
		next = t.parseEscStr
	case '(': // set primary charset G0
		next = t.parseEscAltCharset
	case ')', // set secondary charset G1 (ignored)
		'*', // set tertiary charset G2 (ignored)
		'+': // set quaternary charset G3 (ignored)
		// tide: still consume the selector byte that follows, or it prints to
		// the screen as literal text (e.g. the '0' in ESC ) 0).
		next = t.parseEscIgnoreCharset
	case 'D': // IND - linefeed
		if t.cur.Y == t.bottom {
			t.scrollUp(t.top, 1)
		} else {
			t.moveTo(t.cur.X, t.cur.Y+1)
		}
	case 'E': // NEL - next line
		t.newline(true)
	case 'H': // HTS - horizontal tab stop
		t.tabs[t.cur.X] = true
	case 'M': // RI - reverse index
		if t.cur.Y == t.top {
			t.scrollDown(t.top, 1)
		} else {
			t.moveTo(t.cur.X, t.cur.Y-1)
		}
	case 'Z': // DECID - identify terminal
		// TODO: write to our writer our id
	case 'c': // RIS - reset to initial state
		t.reset()
	case '=': // DECPAM - application keypad
		t.mode |= ModeAppKeypad
	case '>': // DECPNM - normal keypad
		t.mode &^= ModeAppKeypad
	case '7': // DECSC - save cursor
		t.saveCursor()
	case '8': // DECRC - restore cursor
		t.restoreCursor()
	case '\\': // ST - stop
	default:
		t.logf("unknown ESC sequence '%c'\n", c)
	}
	t.state = next
}

func (t *State) parseEscCSI(c rune) {
	if t.handleControlCodes(c) {
		return
	}
	t.logf("%q", string(c))
	if t.csi.put(byte(c)) {
		t.state = t.parse
		t.handleCSI()
	}
}

func (t *State) parseEscStr(c rune) {
	t.logf("%q", string(c))
	switch c {
	case '\033':
		t.state = t.parseEscStrEnd
	case '\a': // backwards compatiblity to xterm
		t.state = t.parse
		t.handleSTR()
	case '\x18', '\x1a': // CAN, SUB — abort the sequence per ECMA-48 8.3.30
		t.str.reset()
		t.state = t.parse
	default:
		// tide: if the STR buffer is full (stuck sequence, e.g. an app
		// crashed mid-OSC), abort to ground so the pane is not permanently
		// wedged. The overflowed sequence is discarded.
		if !t.str.put(c) {
			t.str.reset()
			t.state = t.parse
		}
	}
}

func (t *State) parseEscStrEnd(c rune) {
	if t.handleControlCodes(c) {
		return
	}
	t.logf("%q", string(c))
	t.state = t.parse
	if c == '\\' {
		t.handleSTR()
	}
}

func (t *State) parseEscAltCharset(c rune) {
	if t.handleControlCodes(c) {
		return
	}
	t.logf("%q", string(c))
	switch c {
	case '0': // line drawing set
		t.cur.Attr.Mode |= attrGfx
	case 'B': // USASCII
		t.cur.Attr.Mode &^= attrGfx
	case 'A', // UK (ignored)
		'<', // multinational (ignored)
		'5', // Finnish (ignored)
		'C', // Finnish (ignored)
		'K': // German (ignored)
	default:
		t.logf("unknown alt. charset '%c'\n", c)
	}
	t.state = t.parse
}

// parseEscIgnoreCharset consumes (and discards) the selector byte after an
// ESC ) / ESC * / ESC + G1/G2/G3 charset designation.
func (t *State) parseEscIgnoreCharset(c rune) {
	if t.handleControlCodes(c) {
		return
	}
	t.logf("%q", string(c))
	t.state = t.parse
}

func (t *State) parseEscTest(c rune) {
	if t.handleControlCodes(c) {
		return
	}
	// DEC screen alignment test
	if c == '8' {
		for y := 0; y < t.rows; y++ {
			for x := 0; x < t.cols; x++ {
				t.setChar('E', &t.cur.Attr, x, y)
			}
		}
		t.moveTo(0, 0) // tide: DECALN homes the cursor after the fill
	}
	t.state = t.parse
}

func (t *State) handleControlCodes(c rune) bool {
	if !isControlCode(c) {
		return false
	}
	switch c {
	// HT
	case '\t':
		t.putTab(true)
	// BS
	case '\b':
		t.moveTo(t.cur.X-1, t.cur.Y)
	// CR
	case '\r':
		t.moveTo(0, t.cur.Y)
	// LF, VT, LF
	case '\f', '\v', '\n':
		// go to first col if mode is set
		t.newline(t.mode&ModeCRLF != 0)
	// BEL
	case '\a':
		// TODO: emit sound
		// TODO: window alert if not focused
	// ESC
	case 033:
		t.csi.reset()
		t.state = t.parseEsc
	// SO, SI
	case 016, 017:
		// different charsets not supported. apps should use the correct
		// alt charset escapes, probably for line drawing
	// SUB, CAN
	case 032, 030:
		// tide: abort any in-flight escape/CSI and return to ground. Upstream
		// reset the CSI buffer but left t.state mid-CSI, so the next byte was
		// swallowed and could fire a spurious command.
		t.csi.reset()
		t.state = t.parse
	// ignore ENQ, NUL, XON, XOFF, DEL
	case 005, 000, 021, 023, 0177:
	default:
		return false
	}
	return true
}
