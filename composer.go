package main

import (
	"math"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"

	"kero/internal/proto"
	"kero/locales"
)

// composerState holds Modern Input state across all panes in the app.
type composerState struct {
	panes   map[string]*composerPaneState
	hist    composerHistory
	aiCache aiCache
	warmed  bool // sent complete.warm once to local kerod
}

// composerPaneState holds per-pane Modern Input editor state, grouped into
// focused sub-states for Vim mode, completion popover, # Command Search, and
// inline ghost suggestions.
type composerPaneState struct {
	draft      string
	prevDraft  string
	caret      int // last committed rune caret offset
	selStart   int // last committed selection start
	selEnd     int // last committed selection end
	wantCaret  int // >= 0: move caret on next build
	wantFocus  bool
	dismissed  bool // user toggled Modern Input off for this pane via Cmd+Y
	wasVisible bool
	lastPhase  string
	input      ui.Handle

	// History browsing (-1 = editing new draft)
	histIdx    int
	savedDraft string

	vim   vimState
	comp  compMenuState
	nl    nlSearchState
	ghost ghostState
}

func (a *App) composerPane(id string) *composerPaneState {
	if a.comp.panes == nil {
		a.comp.panes = map[string]*composerPaneState{}
	}
	st := a.comp.panes[id]
	if st == nil {
		st = &composerPaneState{
			wantCaret: -1,
			histIdx:   -1,
			comp:      compMenuState{dismissedTokenStart: -1, index: -1},
		}
		a.comp.panes[id] = st
	}
	return st
}

func (a *App) dropComposer(id string) {
	if st := a.comp.panes[id]; st != nil {
		st.comp.close()
		st.nl.exit()
		st.ghost.clear()
		delete(a.comp.panes, id)
	}
}

func (st *composerPaneState) exitNLMode() {
	st.nl.exit()
	st.ghost.clear()
	st.ghost.resetDismiss()
}

// activeGhost returns the full command (or NL sentence in # mode) currently
// suggested as inline ghost text. It intentionally coexists with the floating
// completion popover so primary inline ghost text and multi-candidate
// completions are visible together.
func (a *App) activeGhost(st *composerPaneState) string {
	if st.nl.optsOpen || st.vim.normal || st.nl.loading {
		return ""
	}
	if st.ghost.dismissed && st.ghost.dismissedDraft == st.draft {
		return ""
	}
	if strings.ContainsRune(st.draft, '\n') {
		return ""
	}
	if st.caret != utf8.RuneCountInString(st.draft) {
		return ""
	}
	if st.nl.mode {
		if st.draft != "" && st.ghost.text != "" && strings.HasPrefix(st.ghost.text, st.draft) && len(st.ghost.text) > len(st.draft) {
			return st.ghost.text
		}
		return ""
	}
	if st.draft != "" {
		if h := a.comp.hist.MatchPrefix(st.draft); h != "" {
			return h
		}
		if st.ghost.text != "" && strings.HasPrefix(st.ghost.text, st.draft) && len(st.ghost.text) > len(st.draft) {
			return st.ghost.text
		}
		return ""
	}
	if a.set.ModernInputAI && st.ghost.text != "" {
		return st.ghost.text
	}
	return ""
}

func (a *App) acceptGhost(st *composerPaneState, g string, k *ui.TextKey) {
	st.comp.close()
	st.draft = g
	st.ghost.text = ""
	st.ghost.acceptMenuOpen = false
	st.wantCaret = utf8.RuneCountInString(g)
	if k != nil {
		k.SetText(g)
	} else {
		st.wantFocus = true
	}
}

// composerEligible reports whether pane p can host Modern Input right now
// (local macOS/Linux zsh idle at an interactive OSC 133;B prompt, no TUI or
// password no-echo prompt active).
func (a *App) composerEligible(p *proto.Pane) bool {
	if p == nil || !a.set.ModernInput || p.Browser() {
		return false
	}
	if h := a.hostOf(p.ID); h == nil || h.remote() || h.windows() {
		return false
	}
	if p.Status == proto.Exited || p.Process != "" || p.NoEcho {
		return false
	}
	if !strings.HasSuffix(p.Shell, "zsh") {
		return false
	}
	return p.PromptPhase == proto.PromptInput
}

func (a *App) composerVisible(p *proto.Pane) bool {
	if !a.composerEligible(p) {
		return false
	}
	return !a.composerPane(p.ID).dismissed
}

func (a *App) composerVisibleByID(id string) bool {
	for i := range a.st.Sessions {
		if p := a.st.Sessions[i].PaneByID(id); p != nil {
			return a.composerVisible(p)
		}
	}
	return false
}

func (a *App) setTerminalComposerLock(paneID string, locked bool) {
	if e := a.terms[paneID]; e != nil && e.conn != nil {
		e.conn.locked.Store(locked)
	}
}

// sendFromComposer writes bytes initiated by Modern Input (command submit,
// Ctrl+C, Ctrl+D) straight to kerod's stream, bypassing the terminal view lock.
func (a *App) sendFromComposer(paneID string, b []byte) {
	if e := a.terms[paneID]; e != nil && e.stream != nil {
		stream := e.stream
		payload := append([]byte(nil), b...)
		go func() { _, _ = stream.Write(payload) }()
		return
	}
	if t := a.termFor(paneID); t != nil {
		t.Send(b)
	}
}

// pasteToComposer handles right-click Paste triggered on the locked terminal
// above, routing clipboard text, files, or images into Modern Input.
func (a *App) pasteToComposer(id string, d transfer.Data) {
	var p *proto.Pane
	for i := range a.st.Sessions {
		if found := a.st.Sessions[i].PaneByID(id); found != nil {
			p = found
			break
		}
	}
	if p == nil {
		return
	}
	st := a.composerPane(id)
	st.wantFocus = true
	if text, err := d.Read(transfer.Text); err == nil && len(text) > 0 {
		st.prevDraft = st.draft
		a.insertComposerText(id, string(text))
		a.onComposerDraftChanged(p, st)
		st.prevDraft = st.draft
		return
	}
	a.handleComposerPaste(p, st, "")
}

// toggleModernInput handles View > Modern Input (Cmd+Y / Ctrl+Shift+Y).
func (a *App) toggleModernInput() {
	if !a.set.ModernInput {
		s := a.set
		s.ModernInput = true
		a.applySettings(s)
		if cur := a.session(a.selected); cur != nil {
			if p := cur.PaneByID(a.focusOf(cur)); p != nil {
				st := a.composerPane(p.ID)
				st.dismissed = false
				if a.composerEligible(p) {
					st.wantFocus = true
				}
			}
		}
		return
	}
	cur := a.session(a.selected)
	if cur == nil {
		s := a.set
		s.ModernInput = false
		a.applySettings(s)
		return
	}
	p := cur.PaneByID(a.focusOf(cur))
	if p == nil || !a.composerEligible(p) {
		s := a.set
		s.ModernInput = false
		a.applySettings(s)
		return
	}
	st := a.composerPane(p.ID)
	st.dismissed = !st.dismissed
	st.comp.close()
	st.nl.closeOptions()
	st.ghost.acceptMenuOpen = false
	if st.dismissed {
		a.setTerminalComposerLock(p.ID, false)
		st.ghost.cancel()
		st.nl.cancel()
		a.focusPane(p.ID)
	} else {
		a.setTerminalComposerLock(p.ID, true)
		st.wantFocus = true
	}
}

// warmLocalCompleter asks kerod once to lazily start its shared zsh worker.
func (a *App) warmLocalCompleter() {
	if a.comp.warmed {
		return
	}
	h := a.local()
	if h == nil || h.cl == nil || h.conn != connReady {
		return
	}
	a.comp.warmed = true
	h.cl.Go("complete.warm", nil, nil)
}

// paneComposer renders the flush-hairline Modern Input dock below the pane's
// terminal whenever the shell is idle at a local zsh prompt (OSC 133;B).
func (a *App) paneComposer(c *ui.Context, pal *palette, s *proto.Session, p *proto.Pane, focused bool) {
	st := a.composerPane(p.ID)
	visible := a.composerVisible(p)
	a.setTerminalComposerLock(p.ID, visible)

	prevPhase := st.lastPhase
	st.lastPhase = p.PromptPhase
	if p.PromptPhase == proto.PromptRunning && prevPhase != proto.PromptRunning {
		st.comp.close()
		st.exitNLMode()
		st.vim.enterInsert()
	}

	if !visible {
		if st.wasVisible {
			st.wasVisible = false
			st.comp.close()
			st.nl.exit()
			st.ghost.clear()
			if focused && st.input.Focused(c) {
				a.paneRef(p.ID).Focus(c)
			}
		}
		return
	}

	enteredPrompt := !st.wasVisible || (prevPhase != proto.PromptInput && p.PromptPhase == proto.PromptInput)
	if enteredPrompt {
		if !st.wasVisible {
			st.wasVisible = true
			a.warmLocalCompleter()
		}
		st.ghost.resetDismiss()
		if focused {
			st.wantFocus = true
		}
		dirChanged := st.ghost.lastDir != "" && st.ghost.lastDir != p.WorkDir()
		st.ghost.lastDir = p.WorkDir()
		if st.draft == "" && !st.nl.mode && a.set.ModernInputAI && shouldTriggerEmptyAI(st.ghost.lastCmd, p.LastExit, dirChanged) {
			a.scheduleAISuggestion(p, st, aiEmptyDebounce)
		}
	}

	if !a.set.ModernInputVim && st.vim.normal {
		st.vim.enterInsert()
	}

	inputFocused := st.input.Focused(c)
	if inputFocused && a.focusOf(s) != p.ID {
		a.setFocus(s, p.ID)
	}

	// Full-bleed 1px hairline matching Kero's paper aesthetic.
	ui.Box(c.Key("composer-div-" + p.ID)).Height(1).FillWidth().Shrink(0).Background(pal.divider)

	dockTint := pal.text.Alpha(0.012)
	if pal.dark {
		dockTint = pal.text.Alpha(0.018)
	}
	if st.nl.mode {
		dockTint = pal.accent.Alpha(0.032)
		if pal.dark {
			dockTint = pal.accent.Alpha(0.05)
		}
	}
	dock := ui.Row(c.Key("composer-"+p.ID)).Shrink(0).Padding(10, 16, 12, 16).Gap(9).AlignItems(ui.Start).
		Background(dockTint).Cursor(ui.CursorText)
	if dock.Pressed() {
		st.ghost.acceptMenuOpen = false
		if !focused {
			a.setFocus(s, p.ID)
		}
		st.input.Focus(c)
	}

	if d, ok := ui.Drop[fileDrag](dock); ok {
		rel := quotePath(runtime.GOOS, p.Shell, d.path)
		a.defer_(func() { a.insertComposerText(p.ID, rel+" ") })
	}

	termFam := a.termFamily()
	fontSize := max(min(a.set.FontSize, 24), 10)
	lineH := max(float32(math.Round(float64(fontSize*1.45))), 18)
	ghost := a.activeGhost(st)
	emptyPlaceholder := ""
	ghostSuffix := ""
	if st.nl.mode && st.draft == "" {
		emptyPlaceholder = locales.ComposerNLPlaceholder()
	} else if st.draft == "" {
		emptyPlaceholder = ghost
	} else if ghost != "" && strings.HasPrefix(ghost, st.draft) {
		ghostSuffix = ghost[len(st.draft):]
	}

	dock.Children(func() {
		// Left prompt slot shares lineH with TextAreaBase's first line.
		switch {
		case st.nl.loading:
			ui.Box(c.Key("nl-spin")).Size(12, lineH).Center().Shrink(0).Children(func() {
				ui.Spinner(c).Size(11, 11)
			})
		case st.nl.mode:
			ui.Text(c, "#").Font(termFam).FontSize(fontSize).FixedLineHeight(lineH).FontWeight(600).TextColor(pal.accent).
				Width(12).TextAlign(ui.Center).SingleLine().Shrink(0)
		default:
			ic, label := chevronIcon, "❯"
			if st.vim.normal {
				ic, label = chevronLeftIcon, "❮"
			}
			glyphColor := pal.textFaint
			if inputFocused {
				glyphColor = pal.textMuted
			}
			if p.LastExit != nil && *p.LastExit != 0 {
				glyphColor = pal.danger
			}
			icSize := min(max(float32(math.Round(float64(fontSize*0.8))), 9), 13)
			ui.Box(c.Key("prompt-glyph")).Size(12, lineH).Center().Shrink(0).Children(func() {
				ui.Icon(c, ic).Size(icSize, icSize).TextColor(glyphColor).Label(label)
			})
		}

		wrap := ui.Box(c.Key("ed-wrap")).Grow(1).MinWidth(0)
		if st.vim.normal {
			wrap.ObserveInput(func(ev ui.InputEvent) {
				a.handleComposerVimInput(p, st, ev)
			})
		}
		wrap.Children(func() {
			in := ui.TextAreaBase(c.Key("ed"), &st.draft).
				Grow(1).FillWidth().MinWidth(0).
				Font(termFam).FontSize(fontSize).FixedLineHeight(lineH).TextColor(pal.text).
				CaretWidth(2).
				Lines(1, 6).
				Placeholder(emptyPlaceholder).PlaceholderColor(pal.textFaint).
				Label("Modern Input").
				Bind(&st.input)
			if a.set.FontWeight > 0 {
				in.FontWeight(a.set.FontWeight)
			}
			if st.nl.loading {
				in.TextColor(pal.textMuted).ReadOnly(true)
			} else if st.vim.normal {
				in.ReadOnly(true).InputMethod(false)
			}

			in.OnPaste(func(text string) bool {
				return a.handleComposerPaste(p, st, text)
			})
			in.OnTextKey(func(k ui.TextKey) bool {
				return a.handleComposerTextKey(p, st, k)
			})

			if st.wantFocus {
				st.wantFocus = false
				in.Focus()
			}
			if st.wantCaret >= 0 {
				n := utf8.RuneCountInString(st.draft)
				pos := min(st.wantCaret, n)
				st.wantCaret = -1
				if st.vim.normal && pos < n {
					in.SetTextSelection(pos, pos+1)
				} else {
					in.SetTextSelection(pos, pos)
				}
			}

			selStart, selEnd := in.TextSelection()
			if st.vim.normal {
				rs := []rune(st.draft)
				// Clicking inside TextAreaBase in Normal mode collapses the
				// 1-char block selection to a zero-width caret; restore the
				// block highlight immediately while preserving drag selections.
				if len(rs) > 0 && selStart == selEnd {
					pos := clampNormalCaret(rs, selStart)
					in.SetTextSelection(pos, pos+1)
					selStart, selEnd = pos, pos+1
				}
			}
			st.selStart, st.selEnd = selStart, selEnd
			if st.vim.normal {
				st.caret = selStart
			} else {
				st.caret = selEnd
			}

			if inputFocused && !st.vim.normal && !st.nl.loading {
				// Keep MyGo's 530ms caret blink alive past its 30s idle cutoff
				// (57*530ms = 30.21s lands on an odd off-phase and freezes invisible).
				c.After(265 * time.Millisecond)
			}

			if in.Changed() {
				a.onComposerDraftChanged(p, st)
			}
			st.prevDraft = st.draft

			if st.vim.normal && st.draft == "" && inputFocused {
				charW, _ := c.MeasureText(0, ui.Span{Text: "M", Font: termFam, Size: fontSize, Weight: a.set.FontWeight})
				ui.Box(c.Key("vim-empty-caret")).Absolute().Left(0).Top(1).Size(max(charW, 7), max(lineH-2, 12)).
					Radius(1.5).Background(pal.accent.Alpha(0.28)).PassThrough()
			}

			if ghostSuffix != "" && !in.Composing() {
				ui.Row(c.Key("ghost-inline")).Absolute().Left(0).Top(0).Right(0).Height(lineH).PassThrough().Children(func() {
					t1 := ui.Text(c, st.draft).Font(termFam).FontSize(fontSize).FixedLineHeight(lineH).Opacity(0).SingleLine().PreserveSpaces().Shrink(0)
					t2 := ui.Text(c, ghostSuffix).Font(termFam).FontSize(fontSize).FixedLineHeight(lineH).TextColor(pal.textFaint).SingleLine().PreserveSpaces().Ellipsis("…").MinWidth(0).Shrink(1)
					if a.set.FontWeight > 0 {
						t1.FontWeight(a.set.FontWeight)
						t2.FontWeight(a.set.FontWeight)
					}
				})
			}
		})

		// Quiet Kero-native kbd() accept badge shown ONLY while ghost text is active.
		if ghost != "" {
			keyLabel := "→"
			if a.set.ModernInputAcceptKey == "tab" {
				keyLabel = "⇥"
			}
			ui.Box(c.Key("ghost-kbd-slot")).Height(lineH).Center().Shrink(0).Children(func() {
				pill := ui.ButtonBase(c.Key("ghost-kbd")).Height(min(lineH, 19)).Padding(0, 5).Radius(4.5).Center().Shrink(0).
					Background(pal.kbd).Border(0.5, pal.kbdBorder).TextColor(pal.textMuted).Label(keyLabel)
				if st.ghost.acceptMenuOpen || pill.Hovered() {
					pill.Background(pal.accent.Alpha(0.12)).Border(0.5, ui.Transparent).TextColor(pal.accent)
				}
				pill.Children(func() {
					ui.Text(c, keyLabel).FontSize(11).SingleLine()
				})
				if pill.Clicked() {
					g := ghost
					a.defer_(func() { a.acceptGhost(st, g, nil) })
				}
				if pill.RightClicked() {
					a.defer_(func() { st.ghost.acceptMenuOpen = !st.ghost.acceptMenuOpen })
				}
			})
		} else if st.ghost.acceptMenuOpen {
			st.ghost.acceptMenuOpen = false
		}
	})

	// Popovers render after dock so they read this frame's latest caret and
	// paint cleanly above the dock.
	if st.nl.optsOpen && len(st.nl.opts) > 0 {
		a.composerAIOptionsPopover(c, pal, p.ID, st)
	} else if st.comp.open && len(st.comp.items) > 0 {
		a.composerCompletionPopover(c, pal, p.ID, st)
	}
	if st.ghost.acceptMenuOpen {
		a.composerAcceptKeyPopover(c, pal, p.ID, st)
	}
}

func (a *App) onComposerDraftChanged(p *proto.Pane, st *composerPaneState) {
	st.ghost.resetDismiss()
	st.ghost.acceptMenuOpen = false

	// Enter # AI Command Search mode when inserting '#' at the start of a
	// single-line shell draft (either empty or in front of existing text).
	if !st.nl.mode && !st.vim.normal && a.set.ModernInputAI &&
		len(st.draft) > len(st.prevDraft) &&
		strings.HasPrefix(st.draft, "#") && !strings.HasPrefix(st.prevDraft, "#") &&
		!strings.HasPrefix(st.draft, "#!") && !strings.ContainsRune(st.draft, '\n') {
		st.nl.mode = true
		rest := strings.TrimPrefix(st.draft, "#")
		dropped := 1
		if strings.HasPrefix(rest, " ") {
			rest = rest[1:]
			dropped++
		}
		curCaret := st.caret
		if st.wantCaret >= 0 {
			curCaret = st.wantCaret
		}
		st.draft = rest
		st.wantCaret = min(max(curCaret-dropped, 0), utf8.RuneCountInString(rest))
		st.comp.close()
		st.ghost.clear()
		if meetsAIPrefixMin(rest, true) {
			a.scheduleAISuggestion(p, st, aiTypingDebounce)
		}
		return
	}

	if st.nl.optsOpen {
		st.nl.closeOptions()
	}
	if st.ghost.text != "" && (st.draft == "" || !strings.HasPrefix(st.ghost.text, st.draft)) {
		st.ghost.text = ""
	}

	a.updateAutoCompletion(p, st)

	if a.set.ModernInputAI && !st.vim.normal && !st.nl.loading {
		switch {
		case st.draft == "":
			st.ghost.cancel()
		case st.nl.mode:
			if meetsAIPrefixMin(st.draft, true) && st.ghost.text == "" {
				a.scheduleAISuggestion(p, st, aiTypingDebounce)
			} else {
				st.ghost.cancel()
			}
		case meetsAIPrefixMin(st.draft, false) && !isLikelyTabCompletionPrefix(st.draft) && a.comp.hist.MatchPrefix(st.draft) == "" && st.ghost.text == "":
			a.scheduleAISuggestion(p, st, aiTypingDebounce)
		default:
			st.ghost.cancel()
		}
	}
}

func isClearScreenShortcut(mods ui.Modifiers, key ui.Key) bool {
	if key != ui.KeyK {
		return false
	}
	if runtime.GOOS == "darwin" {
		return mods == ui.Cmd
	}
	return mods == ui.Ctrl|ui.Shift
}

func (a *App) clearTerminalPane(paneID string) {
	e := a.terms[paneID]
	if e == nil {
		return
	}
	if e.stream != nil {
		stream := e.stream
		go func() { _ = stream.Clear(proto.ClearScreen) }()
		return
	}
	if e.term != nil {
		e.term.ClearScreen()
	}
}

func (a *App) handleComposerTextKey(p *proto.Pane, st *composerPaneState, k ui.TextKey) bool {
	if isClearScreenShortcut(k.Mods, k.Key) {
		a.clearTerminalPane(p.ID)
		return true
	}
	if a.handleComposerAIOptionsKey(st, k) {
		return true
	}
	if a.handleComposerCompletionKey(st, k) {
		return true
	}
	if k.Key == ui.KeyEscape && k.Mods == 0 {
		return a.handleComposerEscapeKey(st, k)
	}
	// Backspace at index 0 in # mode exits # mode while preserving remaining text.
	if st.nl.mode && k.Key == ui.KeyBackspace && k.Mods == 0 && (k.Text() == "" || (k.Text() == st.draft && st.selStart == 0 && st.selEnd == 0)) {
		st.exitNLMode()
		return true
	}
	// Enter submits (or triggers # Command Search). Shift/Alt+Enter inserts newline.
	if k.Key == ui.KeyEnter && k.Mods == 0 {
		if st.nl.mode {
			if query := strings.TrimSpace(k.Text()); query != "" && !st.nl.loading {
				st.draft = k.Text()
				a.runAICommandSearch(p, st, query)
			}
			return true
		}
		cmd := k.Text()
		st.draft = ""
		st.wantCaret = 0
		k.SetText("")
		a.submitComposer(p, st, cmd)
		return true
	}
	if k.Key == ui.KeyEnter && (k.Mods == ui.Shift || k.Mods == ui.Alt) {
		return false
	}
	if a.handleComposerGhostKey(p, st, k) {
		return true
	}
	// History navigation on first/last line (shell mode only).
	if !st.nl.mode && k.Mods == 0 && (k.Key == ui.KeyUp || k.Key == ui.KeyDown) {
		cur := k.Text()
		if k.Key == ui.KeyUp && isOnFirstLine(cur, st.caret) {
			if next, ok := a.historyStep(st, cur, -1); ok {
				st.draft = next
				st.wantCaret = utf8.RuneCountInString(next)
				k.SetText(next)
				return true
			}
		} else if k.Key == ui.KeyDown && isOnLastLine(cur, st.caret) {
			if next, ok := a.historyStep(st, cur, 1); ok {
				st.draft = next
				st.wantCaret = utf8.RuneCountInString(next)
				k.SetText(next)
				return true
			}
		}
		return false
	}
	return a.handleComposerCtrlKey(p, st, k)
}

func (a *App) handleComposerAIOptionsKey(st *composerPaneState, k ui.TextKey) bool {
	if !st.nl.optsOpen || len(st.nl.opts) == 0 {
		return false
	}
	mods := k.Mods &^ ui.Shift
	shift := k.Mods&ui.Shift != 0
	switch {
	case k.Key == ui.KeyEscape && k.Mods == 0:
		st.nl.closeOptions()
		return true
	case (k.Key == ui.KeyDown && k.Mods == 0) || (k.Key == ui.KeyN && mods == ui.Ctrl && !shift) || (k.Key == ui.KeyTab && k.Mods == 0):
		st.nl.optsIdx = (st.nl.optsIdx + 1) % len(st.nl.opts)
		st.nl.optsReveal = true
		return true
	case (k.Key == ui.KeyUp && k.Mods == 0) || (k.Key == ui.KeyP && mods == ui.Ctrl && !shift) || (k.Key == ui.KeyTab && k.Mods == ui.Shift):
		st.nl.optsIdx = (st.nl.optsIdx - 1 + len(st.nl.opts)) % len(st.nl.opts)
		st.nl.optsReveal = true
		return true
	case k.Key == ui.KeyEnter && k.Mods == 0:
		cmd := st.nl.opts[st.nl.optsIdx].Cmd
		st.exitNLMode()
		st.draft = cmd
		st.wantCaret = utf8.RuneCountInString(cmd)
		k.SetText(cmd)
		return true
	}
	return false
}

func (a *App) handleComposerCompletionKey(st *composerPaneState, k ui.TextKey) bool {
	if !st.comp.open || len(st.comp.items) == 0 {
		return false
	}
	mods := k.Mods &^ ui.Shift
	shift := k.Mods&ui.Shift != 0
	switch {
	case k.Key == ui.KeyEscape && k.Mods == 0:
		st.draft = k.Text()
		st.comp.dismiss()
		if a.activeGhost(st) != "" {
			st.ghost.dismiss(st.draft)
		}
		return true
	case (k.Key == ui.KeyDown && k.Mods == 0) || (k.Key == ui.KeyN && mods == ui.Ctrl && !shift) || (k.Key == ui.KeyTab && k.Mods == 0):
		st.comp.step(1)
		return true
	case (k.Key == ui.KeyUp && k.Mods == 0) || (k.Key == ui.KeyP && mods == ui.Ctrl && !shift) || (k.Key == ui.KeyTab && k.Mods == ui.Shift):
		st.comp.step(-1)
		return true
	case k.Key == ui.KeyEnter && k.Mods == 0 && st.comp.index >= 0 && st.comp.index < len(st.comp.items):
		return a.applyCompItem(st, st.comp.index, &k)
	}
	return false
}

// handleComposerEscapeKey enforces the strict Esc priority stack:
// accept-key menu -> cancel # loading -> clear ghost text -> exit # mode -> Vim Normal.
func (a *App) handleComposerEscapeKey(st *composerPaneState, k ui.TextKey) bool {
	st.draft = k.Text()
	if st.ghost.acceptMenuOpen {
		st.ghost.acceptMenuOpen = false
		return true
	}
	if st.nl.loading {
		st.nl.cancel()
		return true
	}
	if a.activeGhost(st) != "" {
		st.ghost.dismiss(st.draft)
		return true
	}
	if st.nl.mode {
		st.exitNLMode()
		st.draft = ""
		st.wantCaret = 0
		k.SetText("")
		return true
	}
	if a.set.ModernInputVim {
		st.comp.dismiss()
		if st.vim.normal {
			st.vim.pending = 0
		} else {
			st.wantCaret = st.vim.enterNormal(st.draft, st.caret)
		}
		return true
	}
	if st.comp.active {
		st.comp.dismiss()
		return true
	}
	return false
}

func (a *App) handleComposerGhostKey(p *proto.Pane, st *composerPaneState, k ui.TextKey) bool {
	// Option+Right accepts ghost text word-by-word.
	if k.Key == ui.KeyRight && k.Mods == ui.Alt {
		st.draft = k.Text()
		if g := a.activeGhost(st); g != "" {
			next := acceptGhostWord(st.draft, g)
			st.draft = next
			if next == g {
				st.ghost.text = ""
			}
			st.wantCaret = utf8.RuneCountInString(next)
			k.SetText(next)
			return true
		}
		return false
	}

	acceptWithTab := a.set.ModernInputAcceptKey == "tab"
	if k.Key == ui.KeyRight && k.Mods == 0 && !acceptWithTab {
		st.draft = k.Text()
		if g := a.activeGhost(st); g != "" {
			a.acceptGhost(st, g, &k)
			return true
		}
		return false
	}

	if k.Key == ui.KeyTab && k.Mods == 0 {
		st.draft = k.Text()
		if acceptWithTab {
			if g := a.activeGhost(st); g != "" {
				a.acceptGhost(st, g, &k)
				return true
			}
		}
		if st.nl.mode {
			if g := a.activeGhost(st); g != "" {
				a.acceptGhost(st, g, &k)
			}
			return true
		}
		a.triggerCompletion(p, st, compTriggerManual)
		return true
	}
	return false
}

func (a *App) handleComposerCtrlKey(p *proto.Pane, st *composerPaneState, k ui.TextKey) bool {
	if k.Mods != ui.Ctrl {
		return false
	}
	switch k.Key {
	case ui.KeyA:
		s := k.Text()
		start, _ := vimLineBounds([]rune(s), st.caret)
		st.wantCaret = start
		return true
	case ui.KeyE:
		s := k.Text()
		_, end := vimLineBounds([]rune(s), st.caret)
		st.wantCaret = end
		return true
	case ui.KeyU:
		rs := []rune(k.Text())
		c := clampCaret(rs, st.caret)
		start, _ := vimLineBounds(rs, c)
		next := string(rs[:start]) + string(rs[c:])
		st.draft = next
		st.wantCaret = start
		k.SetText(next)
		return true
	case ui.KeyK:
		rs := []rune(k.Text())
		c := clampCaret(rs, st.caret)
		_, end := vimLineBounds(rs, c)
		next := string(rs[:c]) + string(rs[end:])
		st.draft = next
		st.wantCaret = c
		k.SetText(next)
		return true
	case ui.KeyW:
		rs := []rune(k.Text())
		c := clampCaret(rs, st.caret)
		i := c
		for i > 0 && (rs[i-1] == ' ' || rs[i-1] == '\t') {
			i--
		}
		for i > 0 && rs[i-1] != ' ' && rs[i-1] != '\t' && rs[i-1] != '\n' {
			i--
		}
		next := string(rs[:i]) + string(rs[c:])
		st.draft = next
		st.wantCaret = i
		k.SetText(next)
		return true
	case ui.KeyC:
		if st.nl.mode {
			st.exitNLMode()
			st.draft = ""
			st.wantCaret = 0
			k.SetText("")
			return true
		}
		if k.Text() != "" {
			st.draft = ""
			st.histIdx = -1
			st.savedDraft = ""
			st.ghost.clear()
			st.ghost.resetDismiss()
			st.comp.close()
			st.wantCaret = 0
			k.SetText("")
			return true
		}
		a.sendFromComposer(p.ID, []byte{0x03})
		return true
	case ui.KeyD:
		if !st.nl.mode && k.Text() == "" {
			a.sendFromComposer(p.ID, []byte{0x04})
			return true
		}
	}
	return false
}

// vimRuneFromKey maps an InputKeyDown event to the Vim Normal command rune.
// Because TextAreaBase is ReadOnly(true) in Normal mode, real macOS/Linux/
// Windows hosts disable text input (no InputText events arrive), so Normal
// mode must decode InputKeyDown directly.
func vimRuneFromKey(key ui.Key, mods ui.Modifiers) (rune, bool) {
	if mods&(ui.Cmd|ui.Ctrl|ui.Alt) != 0 {
		return 0, false
	}
	shift := mods&ui.Shift != 0
	switch {
	case key >= ui.KeyA && key <= ui.KeyZ:
		if shift {
			return 'A' + rune(key-ui.KeyA), true
		}
		return 'a' + rune(key-ui.KeyA), true
	case key == ui.Key0 && !shift:
		return '0', true
	case key == ui.Key4 && shift:
		return '$', true
	case key == ui.Key6 && shift:
		return '^', true
	case key == ui.KeyBackspace && !shift:
		return 'h', true
	}
	return 0, false
}

func (a *App) handleComposerVimInput(p *proto.Pane, st *composerPaneState, ev ui.InputEvent) {
	if !st.vim.normal {
		return
	}
	switch ev.Kind {
	case ui.InputKeyDown:
		if isClearScreenShortcut(ev.Mods, ev.Key) {
			a.clearTerminalPane(p.ID)
			return
		}
		if ev.Mods&(ui.Cmd|ui.Alt) != 0 {
			return
		}
		if ev.Key == ui.KeyEscape {
			st.vim.pending = 0
			return
		}
		if ev.Mods == ui.Ctrl && ev.Key == ui.KeyR {
			res := st.vim.handleNormalKey(st.draft, st.caret, 'r', true)
			a.applyVimResult(st, res)
			return
		}
		if ch, ok := vimRuneFromKey(ev.Key, ev.Mods); ok {
			st.vim.lastKeyRune = ch
			res := st.vim.handleNormalKey(st.draft, st.caret, ch, false)
			a.applyVimResult(st, res)
			return
		}
	case ui.InputText:
		if ev.Text == "" {
			return
		}
		if st.vim.lastKeyRune != 0 {
			dup := string(st.vim.lastKeyRune)
			st.vim.lastKeyRune = 0
			if ev.Text == dup {
				return
			}
		}
		for _, ch := range ev.Text {
			res := st.vim.handleNormalKey(st.draft, st.caret, ch, false)
			a.applyVimResult(st, res)
			if !st.vim.normal {
				break
			}
		}
	}
}

func (a *App) applyVimResult(st *composerPaneState, res vimResult) {
	if res.textChanged {
		st.draft = res.text
	}
	if res.moveCaret {
		st.wantCaret = res.caret
	}
}

func (a *App) handleComposerPaste(p *proto.Pane, st *composerPaneState, text string) bool {
	if text != "" {
		return false
	}
	if files, err := mygo.Clipboard.ReadFiles(); err == nil && len(files) > 0 {
		quoted := make([]string, len(files))
		for i, f := range files {
			quoted[i] = quotePath(runtime.GOOS, p.Shell, f)
		}
		a.insertComposerText(p.ID, strings.Join(quoted, " "))
		return true
	}
	if img := mygo.Clipboard.ReadImage(); len(img) > 0 {
		path, err := savePastedImage(img, ".png")
		if err != nil {
			a.toast(pasteImageError(err, pasteDir()))
			return true
		}
		a.insertComposerText(p.ID, quotePath(runtime.GOOS, p.Shell, path))
		return true
	}
	return false
}

func (a *App) insertComposerText(paneID, s string) {
	st := a.composerPane(paneID)
	rs := []rune(st.draft)
	c := clampCaret(rs, st.caret)
	st.draft = string(rs[:c]) + s + string(rs[c:])
	st.wantCaret = c + utf8.RuneCountInString(s)
}

func (a *App) submitComposer(p *proto.Pane, st *composerPaneState, cmd string) {
	st.histIdx = -1
	st.savedDraft = ""
	st.comp.close()
	st.comp.resetDismiss()
	st.exitNLMode()
	st.vim.enterInsert()

	t := a.termFor(p.ID)
	if t == nil {
		return
	}
	trimmed := strings.TrimSpace(cmd)
	st.ghost.recordCommand(trimmed)
	if trimmed != "" {
		a.comp.hist.Add(trimmed)
		if e := a.terms[p.ID]; e != nil && e.stream != nil {
			if strings.ContainsAny(cmd, "\r\n") {
				payload := make([]byte, 0, len(cmd)+13)
				payload = append(payload, "\x1b[200~"...)
				payload = append(payload, cmd...)
				payload = append(payload, "\x1b[201~\r"...)
				a.sendFromComposer(p.ID, payload)
			} else {
				a.sendFromComposer(p.ID, []byte(cmd+"\r"))
			}
			return
		}
		t.Paste(cmd)
	}
	a.sendFromComposer(p.ID, []byte("\r"))
}

func (a *App) historyStep(st *composerPaneState, cur string, dir int) (string, bool) {
	n := a.comp.hist.Len()
	if n == 0 {
		return "", false
	}
	if dir < 0 {
		if st.histIdx < 0 {
			st.savedDraft = cur
			st.histIdx = n - 1
		} else if st.histIdx > 0 {
			st.histIdx--
		} else {
			return "", false
		}
		return a.comp.hist.At(st.histIdx), true
	}
	if st.histIdx < 0 {
		return "", false
	}
	if st.histIdx+1 < n {
		st.histIdx++
		return a.comp.hist.At(st.histIdx), true
	}
	st.histIdx = -1
	return st.savedDraft, true
}

func runeToByteOffset(s string, runePos int) int {
	if runePos <= 0 {
		return 0
	}
	i := 0
	for off := range s {
		if i == runePos {
			return off
		}
		i++
	}
	return len(s)
}
