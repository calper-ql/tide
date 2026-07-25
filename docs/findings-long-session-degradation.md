# Long-Session Degradation — Investigation Findings

Date: 2026-07-25
Investigator: Architect (assisted by three review agents)

## Symptom

After a tide session lives for many hours, fullscreen apps (vim, lazygit, htop,
etc.) stop rendering correctly — garbled display, spurious characters, mouse
escape fragments echoing as printable text.

---

## Confirmed Issues (by severity)

### 🔴 HIGH — Mode Pollution (Root Cause)

**softReset (DECSTR, `CSI ! p`) barely resets any terminal modes.**

- File: `internal/vt/state.go:380-388`, dispatched at `internal/vt/csi.go:302-303`
- `softReset()` only resets: pen attributes, origin mode, insert mode, cursor
  visibility, and scroll region.
- It does **NOT** reset (validated against xterm's DECSTR behavior):
  - All mouse modes (DECSET 9/1000/1002/1003)
  - Application cursor keys (DECCKM, DECSET 1)
  - Application keypad (DECPAM/DECPNM, ESC `=` / ESC `>`)
  - Bracketed paste mode (DECSET 2004)
  - Focus event mode (DECSET 1004)
  - Keyboard lock / echo / CRLF modes (KAM, SRM, LNM)
  - DECSCNM reverse video (DECSET 5), DECAWM auto wrap (DECSET 7),
    SGR extended mouse (DECSET 1006), 8-bit meta (DECSET 1034)
  - Kitty keyboard protocol flags (tide-specific)
- **Note on cursor shape (DECSCUSR):** xterm's DECSTR does NOT reset this
  either, so softReset omitting it is standards-conforming. Listed here as
  a potential "clean slate" improvement, not a compliance gap.
- Effect: over many app transitions (vim → lazygit → fzf → htop → shell, etc.),
  modes accumulate. Stale mouse reporting makes the shell echo `";40M"` fragments.
  Stale app-cursor mode corrupts cursor-key sequences. This is the single most
  likely cause of the reported symptom.

### 🟡 MEDIUM — Unterminated OSC/DCS Wedges the Parser

- File: `internal/vt/parse.go:154-165`, `internal/vt/str.go:32-34`
- If an app crashes mid-OSC (`ESC ]` with no BEL or `ESC \`), the parser stays in
  `parseEscStr` forever. Every subsequent byte is absorbed into `str.buf` (64 KB cap).
- **Validated nuance:** CAN (0x18) and SUB (0x1A) do NOT help — they are never
  checked from `parseEscStr`. A solitary ESC byte DOES recover the parser (it
  transitions to `parseEscStrEnd` and then to ground), but only if the crashing
  app's output buffer contains one. A hard RIS (`ESC c`) directly does NOT work
  from the stuck state (it takes `ESC ESC c` to reach `reset()`).
- The pane becomes completely unresponsive to new terminal output until a
  terminator (BEL, ESC `\`, or any solitary ESC) arrives. No timeout or
  automatic recovery exists.

### 🟡 MEDIUM — Kitty Keyboard Stack Grows Unbounded

- File: `internal/vt/csi.go:318-321`
- `kittyStack` appends on every `CSI > flags u` push with no size cap.
- A buggy or rapidly-pushing app leaks memory until a hard reset (RIS, `ESC c`).
- Only `reset()` clears it.

### 🟢 LOW — Wasteful Timer Re-Arm Chain (not a leak)

- File: `internal/daemon/router.go:47-63`
- `armFlushLocked` uses `time.AfterFunc` for the 50ms ESC idle flush.
- When new input arrives before the timer fires, the old timer re-arms itself
  with a fresh `time.AfterFunc`. The old timer fires, sees a generation mismatch,
  creates a new timer, and its goroutine exits.
- **Validated: this is NOT a leak.** Each timer goroutine fires exactly once and
  exits. At most ~1 + (handleInput calls in a 50ms window) timers are pending
  simultaneously, bounded by input rate. After teardown, the cascade stops
  immediately (client-gone check).
- The pattern is wasteful (a lock acquisition every 50ms under sustained input
  with no work done) but not an accumulation. A single resettable `time.Timer`
  with `Reset()` would be cheaper.

### 🟡 MEDIUM — Focus Events Not Sent on Pane Close

- File: `internal/daemon/router.go:838-860`
- `actionClosePaneLocked` does NOT call `notifyFocusLocked`. Apps in the
  newly-focused pane with DECSET 1004 (focus reporting) miss `\x1b[I` (gained focus).
- Over many split/close cycles, focus-reporting apps can enter the wrong visual mode.

### 🟢 LOW — Answerback and Input Channel Drops

- Files: `internal/daemon/pane.go:153-155` (answerback, 64 slots),
  `internal/daemon/pane.go:313-317` (input, 256 slots)
- Both use non-blocking writes with silent drops when full.
- A status-line polling DSR/CPR every 100ms loses responses over hours.
- Input drops are by design but happen silently — the user never knows a keystroke
  was eaten.

### 🟢 LOW — Selection Coordinate Drift After Resize

- File: `internal/daemon/ws.go:37-43`, `internal/daemon/router.go:686-697`
- Selection coordinates are absolute content-space line numbers. After a resize,
  `popHistory` pulls lines from scrollback back onto the screen, decrementing
  `historyCount`. The saved selection now points at wrong lines, yielding wrong
  text on copy.

### 🟢 LOW — Stale Overlay Visible on Reattach

- Files: `internal/daemon/router.go:892,940` vs detach at `router.go:99-101`
- If a client detaches (Ctrl+Shift+E or `-` button) while a menu is open, the
  overlay stays set. When a new client reattaches, the old menu is still on screen.

---

## False Positives (Agents' incorrect claims)

These were flagged by review agents but verified NOT to be bugs:

- **Deadlock in `armFlushLocked`** — The function does NOT hold `w.mu`; it just
  schedules a timer. The recursive call creates a new timer and returns immediately.
  No deadlock.
- **`cpClosing` data race** — Both the timer callback and `stopCheckpoints`
  read/write `cpClosing` under `cpMu`. Properly synchronized.
- **Stale `appGrab` that never clears** — The release handler at
  `router.go:191-192` clears `appGrab` even if the pane is gone. The only edge
  case (pane closed mid-drag with no subsequent release) is practically impossible.
- **Orphan timer goroutine accumulation** — Each `time.AfterFunc` goroutine
  fires exactly once and exits. The count of pending timers is bounded by
  input rate × 50ms. After teardown the cascade stops immediately. This is
  wasteful but not a leak. (Downgraded from the initial report.)

---

## Proposed Fixes (for discussion)

1. **Broaden softReset (DECSTR)** to reset all DECSET modes to power-on defaults.
   The one change most likely to fix fullscreen rendering degradation.

2. **Add a safety timeout** in the STR parser to auto-abort a dangling OSC/DCS
   (e.g., after 1 second or after accumulating some bytes), returning the parser
   to ground.

3. **Cap `kittyStack`** at a small value (e.g., 32 entries) to bound memory from a
   runaway app.

4. **Call `notifyFocusLocked` in `actionClosePaneLocked`** so focus-reporting apps
   are properly notified when focus shifts on pane close.

5. **Clear the overlay on detach** so a fresh client never sees a stale menu.

6. **Add a render-side periodic dirty flush** — if no dirty signal arrives for N
   seconds, force a chrome refresh to clear any stale hitmap/hover state.
