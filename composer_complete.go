package main

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"

	"kero/internal/proto"
	"kero/locales"
)

type compTriggerKind int

const (
	compTriggerManual compTriggerKind = iota // explicit Tab press (0ms)
	compTriggerUpdate                        // typing while session is active (70ms zsh debounce)
	compTriggerAuto                          // passive auto-open while typing (90ms zsh debounce)
)

const (
	compZshDebounce     = 70 * time.Millisecond
	compZshAutoDebounce = 90 * time.Millisecond
)

// compMenuState holds a pane's completion session, cached candidate pool, and
// popover selection state.
type compMenuState struct {
	active              bool   // session alive for current token (survives 0-match typos)
	open                bool   // popover currently visible (len(items) > 0)
	manual              bool   // true when explicitly opened with Tab
	tokenStart          int    // byte offset where the active token started
	dismissedTokenStart int    // tokenStart dismissed by Esc (-1 = none)
	items               []proto.CompletionItem
	pool                []proto.CompletionItem // cached candidate pool for instant 0ms re-filtering
	poolDir             string                 // path directory prefix when pool was collected
	poolFromZsh         bool                   // true once kerod zsh worker populated pool
	index               int                    // -1 = passive (no row highlighted, Enter runs command)
	replaceStart        int                    // byte offset in draft
	replaceEnd          int                    // byte offset in draft
	gen                 int
	timer               *time.Timer // debounces kerod zsh RPC while typing
	scroll              ui.ScrollState
	reveal              bool
}

func (m *compMenuState) stopTimer() {
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
}

func (m *compMenuState) close() {
	m.stopTimer()
	m.active = false
	m.open = false
	m.manual = false
	m.items = nil
	m.pool = nil
	m.poolDir = ""
	m.poolFromZsh = false
	m.index = -1
	m.gen++
}

// dismiss closes the completion menu after an explicit Esc and suppresses
// auto-reopen until the user moves to a different token or presses Tab.
func (m *compMenuState) dismiss() {
	if m.active || m.open {
		m.dismissedTokenStart = m.tokenStart
	}
	m.close()
}

func (m *compMenuState) resetDismiss() {
	m.dismissedTokenStart = -1
}

// step advances (+1) or retreats (-1) selection in the open completion list.
func (m *compMenuState) step(delta int) {
	n := len(m.items)
	if n == 0 {
		return
	}
	if m.index < 0 {
		if delta >= 0 {
			m.index = 0
		} else {
			m.index = n - 1
		}
	} else {
		m.index = (m.index + delta%n + n) % n
	}
	m.reveal = true
}

func (m *compMenuState) selectedValue() string {
	if m.open && m.index >= 0 && m.index < len(m.items) {
		return m.items[m.index].Value
	}
	return ""
}

// isRedundantAutoMatch suppresses a passive 1-item popup when the user has
// already typed the exact non-directory candidate (e.g. "pwd" -> ["pwd"]).
func isRedundantAutoMatch(items []proto.CompletionItem, word string) bool {
	if len(items) != 1 || word == "" || items[0].Kind == "dir" {
		return false
	}
	v := strings.TrimSuffix(items[0].Value, "/")
	return strings.EqualFold(v, strings.TrimSuffix(word, "/"))
}

func pathDirPart(word string) string {
	if idx := strings.LastIndexByte(word, '/'); idx >= 0 {
		return word[:idx+1]
	}
	return ""
}

func mergeCompletionPool(existing, incoming []proto.CompletionItem) []proto.CompletionItem {
	if len(existing) == 0 {
		out := make([]proto.CompletionItem, len(incoming))
		copy(out, incoming)
		return out
	}
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	out := make([]proto.CompletionItem, 0, len(existing)+len(incoming))
	for _, it := range existing {
		seen[it.Value] = struct{}{}
		out = append(out, it)
	}
	for _, it := range incoming {
		if _, dup := seen[it.Value]; dup {
			continue
		}
		seen[it.Value] = struct{}{}
		out = append(out, it)
	}
	return out
}

func findCompletionIndex(items []proto.CompletionItem, value string) int {
	if value == "" {
		return 0
	}
	for i, it := range items {
		if it.Value == value {
			return i
		}
	}
	return 0
}

// cachedPathCmds indexes executable names on $PATH once for <5ms local command
// completion before or alongside kerod's zsh worker.
var (
	pathCmdsOnce sync.Once
	pathCmds     []string
)

func loadPathCommands() []string {
	pathCmdsOnce.Do(func() {
		seen := map[string]struct{}{}
		for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
			if dir == "" {
				continue
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				name := e.Name()
				if name == "" || strings.HasPrefix(name, ".") {
					continue
				}
				if _, ok := seen[name]; ok {
					continue
				}
				seen[name] = struct{}{}
				pathCmds = append(pathCmds, name)
			}
		}
		slices.Sort(pathCmds)
	})
	return pathCmds
}

// localComplete returns fast (<5ms) deterministic completion items from local
// files, directories (including AUTO_CD in command position), PATH executables,
// and shell history.
func localComplete(dir, line string, cursor int, hist *composerHistory) proto.CompleteResult {
	cursor = min(max(cursor, 0), len(line))
	start, end := proto.TokenBounds(line, cursor)
	word := line[start:cursor]
	res := proto.CompleteResult{
		ReplaceStart: start,
		ReplaceEnd:   end,
		Ready:        true,
	}

	segBefore := strings.TrimSpace(line[:start])
	isCmdPos := segBefore == "" || strings.HasSuffix(segBefore, "|") || strings.HasSuffix(segBefore, "&&") || strings.HasSuffix(segBefore, ";")
	looksLikePath := strings.ContainsRune(word, '/') || strings.HasPrefix(word, ".") || strings.HasPrefix(word, "~")

	var items []proto.CompletionItem
	if isCmdPos && !looksLikePath {
		var cmdItems, dirItems, histItems []proto.CompletionItem
		cmdMinTier, dirMinTier := 3, 3

		if word != "" {
			var tiers [3][]proto.CompletionItem
			for _, cmd := range loadPathCommands() {
				tier := proto.CompletionMatchTier(cmd, word)
				if tier < 0 {
					continue
				}
				if tier < cmdMinTier {
					cmdMinTier = tier
				}
				if len(tiers[tier]) >= 24 {
					continue
				}
				tiers[tier] = append(tiers[tier], proto.CompletionItem{
					Value:   cmd,
					Display: cmd,
					Detail:  locales.CompKindCommand(),
					Group:   "command",
					Kind:    "cmd",
				})
			}
			for t := range tiers {
				for _, it := range tiers[t] {
					cmdItems = append(cmdItems, it)
					if len(cmdItems) >= 24 {
						break
					}
				}
				if len(cmdItems) >= 24 {
					break
				}
			}

			// Local subdirectories in command position (zsh AUTO_CD support).
			dirItems, dirMinTier = completeLocalDirs(dir, word)
		}

		if hist != nil && word != "" {
			seen := map[string]struct{}{}
			for _, it := range cmdItems {
				seen[it.Value] = struct{}{}
			}
			var htiers [3][]proto.CompletionItem
			recent := hist.Recent(300)
			for i := len(recent) - 1; i >= 0; i-- {
				e := recent[i]
				if strings.ContainsRune(e, '\n') {
					continue
				}
				first, _, _ := strings.Cut(e, " ")
				if first == "" {
					continue
				}
				if _, dup := seen[first]; dup {
					continue
				}
				tier := proto.CompletionMatchTier(first, word)
				if tier < 0 {
					continue
				}
				seen[first] = struct{}{}
				htiers[tier] = append(htiers[tier], proto.CompletionItem{
					Value:   first,
					Display: first,
					Detail:  locales.CompKindHistory(),
					Group:   "history",
					Kind:    "history",
				})
			}
			for t := range htiers {
				for _, it := range htiers[t] {
					if len(histItems) >= 8 {
						break
					}
					histItems = append(histItems, it)
				}
			}
		}

		if len(dirItems) > 0 && dirMinTier < cmdMinTier {
			items = append(items, dirItems...)
			items = append(items, cmdItems...)
		} else {
			items = append(items, cmdItems...)
			items = append(items, dirItems...)
		}
		items = append(items, histItems...)
		if len(items) > 36 {
			items = items[:36]
		}
	} else {
		items = completeLocalPaths(dir, word)
	}

	res.Items = items
	return res
}

func completeLocalDirs(workDir, word string) ([]proto.CompletionItem, int) {
	baseDir := workDir
	if baseDir == "" {
		baseDir = proto.Home()
	}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return nil, 3
	}
	cleanWord := strings.ReplaceAll(word, `\ `, " ")
	showHidden := strings.HasPrefix(cleanWord, ".")
	var tiers [3][]proto.CompletionItem
	minTier := 3
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		tier := proto.CompletionMatchTier(name, cleanWord)
		if tier < 0 {
			continue
		}
		if tier < minTier {
			minTier = tier
		}
		escaped := strings.ReplaceAll(name, " ", `\ `)
		tiers[tier] = append(tiers[tier], proto.CompletionItem{
			Value:   escaped + "/",
			Display: name + "/",
			Detail:  locales.CompKindDir(),
			Group:   "file",
			Kind:    "dir",
		})
	}
	out := make([]proto.CompletionItem, 0, 12)
	for t := 0; t < 3 && len(out) < 12; t++ {
		out = append(out, tiers[t]...)
	}
	if len(out) > 12 {
		out = out[:12]
	}
	return out, minTier
}

func completeLocalPaths(workDir, word string) []proto.CompletionItem {
	baseDir := workDir
	if baseDir == "" {
		baseDir = proto.Home()
	}
	dirPart := ""
	prefix := word
	if idx := strings.LastIndexByte(word, '/'); idx >= 0 {
		dirPart = word[:idx+1]
		prefix = word[idx+1:]
	}
	cleanDir := strings.ReplaceAll(dirPart, `\ `, " ")
	cleanPrefix := strings.ReplaceAll(prefix, `\ `, " ")
	searchDir := baseDir
	if cleanDir != "" {
		expanded := cleanDir
		if expanded == "~/" || strings.HasPrefix(expanded, "~/") {
			expanded = filepath.Join(proto.Home(), expanded[2:])
		} else if !filepath.IsAbs(expanded) {
			expanded = filepath.Join(baseDir, expanded)
		}
		searchDir = expanded
	}
	entries, err := os.ReadDir(searchDir)
	if err != nil {
		return nil
	}
	showHidden := strings.HasPrefix(cleanPrefix, ".")
	var dirTiers, fileTiers [3][]proto.CompletionItem
	for _, e := range entries {
		name := e.Name()
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		tier := proto.CompletionMatchTier(name, cleanPrefix)
		if tier < 0 {
			continue
		}
		escaped := strings.ReplaceAll(name, " ", `\ `)
		val := dirPart + escaped
		if e.IsDir() {
			val += "/"
			dirTiers[tier] = append(dirTiers[tier], proto.CompletionItem{
				Value:   val,
				Display: name + "/",
				Detail:  locales.CompKindDir(),
				Group:   "file",
				Kind:    "dir",
			})
		} else {
			fileTiers[tier] = append(fileTiers[tier], proto.CompletionItem{
				Value:   val,
				Display: name,
				Detail:  locales.CompKindFile(),
				Group:   "file",
				Kind:    "file",
			})
		}
	}
	out := make([]proto.CompletionItem, 0, 36)
	for t := 0; t < 3 && len(out) < 36; t++ {
		out = append(out, dirTiers[t]...)
		out = append(out, fileTiers[t]...)
	}
	if len(out) > 36 {
		out = out[:36]
	}
	return out
}

// applyCompletion replaces [replaceStart, replaceEnd) in draft with item.Value
// and returns the new draft and new rune caret position.
func applyCompletion(draft string, start, end int, item proto.CompletionItem) (string, int) {
	start = min(max(start, 0), len(draft))
	end = min(max(end, start), len(draft))
	ins := item.Value
	if item.Kind != "dir" && !strings.HasSuffix(ins, "/") && end == len(draft) {
		ins += " "
	}
	next := draft[:start] + ins + draft[end:]
	caretRunes := len([]rune(draft[:start] + ins))
	return next, caretRunes
}

// updateAutoCompletion updates or auto-opens the completion menu as the user
// edits a single-line shell draft.
func (a *App) updateAutoCompletion(p *proto.Pane, st *composerPaneState) {
	if st.nl.mode || st.vim.normal || st.nl.optsOpen || strings.ContainsRune(st.draft, '\n') {
		if st.comp.active {
			st.comp.close()
		}
		return
	}
	cursorBytes := runeToByteOffset(st.draft, st.caret)
	start, _ := proto.TokenBounds(st.draft, cursorBytes)
	if st.draft == "" || start != st.comp.dismissedTokenStart {
		st.comp.resetDismiss()
	}
	word := st.draft[start:cursorBytes]
	switch {
	case st.comp.active:
		a.triggerCompletion(p, st, compTriggerUpdate)
	case st.draft != "" && word != "" && start != st.comp.dismissedTokenStart && cursorBytes == len(st.draft) &&
		(len(word) >= 2 || strings.HasSuffix(word, "/") || start > 0):
		a.triggerCompletion(p, st, compTriggerAuto)
	}
}

func (a *App) triggerCompletion(p *proto.Pane, st *composerPaneState, kind compTriggerKind) {
	cursorBytes := runeToByteOffset(st.draft, st.caret)
	start, end := proto.TokenBounds(st.draft, cursorBytes)

	switch kind {
	case compTriggerUpdate:
		if st.draft == "" || start != st.comp.tokenStart {
			st.comp.close()
			return
		}
	case compTriggerAuto:
		st.comp.active = true
		st.comp.manual = false
		st.comp.index = -1
		st.comp.tokenStart = start
	case compTriggerManual:
		st.comp.resetDismiss()
		st.comp.active = true
		st.comp.manual = true
		st.comp.index = 0
		st.comp.tokenStart = start
	}

	word := st.draft[start:cursorBytes]
	dirPart := pathDirPart(word)
	if dirPart != st.comp.poolDir {
		st.comp.pool = nil
		st.comp.poolDir = dirPart
		st.comp.poolFromZsh = false
	}

	prevSelected := st.comp.selectedValue()
	st.comp.replaceStart = start
	st.comp.replaceEnd = end
	st.comp.gen++
	gen := st.comp.gen

	var nextItems []proto.CompletionItem
	if st.comp.poolFromZsh && len(st.comp.pool) > 0 {
		nextItems = proto.FilterCompletionItems(st.comp.pool, word, 40)
		if len(nextItems) == 0 {
			fast := localComplete(p.WorkDir(), st.draft, cursorBytes, &a.comp.hist)
			nextItems = fast.Items
		}
	} else {
		fast := localComplete(p.WorkDir(), st.draft, cursorBytes, &a.comp.hist)
		st.comp.pool = fast.Items
		nextItems = fast.Items
	}

	if !st.comp.manual && isRedundantAutoMatch(nextItems, word) {
		nextItems = nil
	}
	if !slices.Equal(st.comp.items, nextItems) {
		st.comp.items = nextItems
		if st.comp.index >= 0 {
			st.comp.index = findCompletionIndex(nextItems, prevSelected)
		}
		st.comp.reveal = true
	}
	st.comp.open = len(nextItems) > 0

	h := a.hostOf(p.ID)
	if h == nil || h.remote() || h.cl == nil {
		return
	}
	cl := h.cl
	params := proto.CompleteParams{
		Dir:    p.WorkDir(),
		Line:   st.draft,
		Cursor: cursorBytes,
	}
	paneID := p.ID
	runZsh := func() {
		go func() {
			var res proto.CompleteResult
			if err := cl.Call("complete", params, &res); err != nil || !res.Ready {
				return
			}
			a.update(func() {
				cur := a.composerPane(paneID)
				if cur.comp.gen != gen || !cur.comp.active || cur.nl.mode {
					return
				}
				if len(res.Items) == 0 {
					if len(cur.comp.items) == 0 {
						cur.comp.open = false
					}
					return
				}
				if cur.comp.poolFromZsh && cur.comp.poolDir == dirPart {
					cur.comp.pool = mergeCompletionPool(cur.comp.pool, res.Items)
				} else {
					cur.comp.pool = mergeCompletionPool(nil, res.Items)
					cur.comp.poolDir = dirPart
					cur.comp.poolFromZsh = true
				}
				cur.comp.replaceStart = res.ReplaceStart
				cur.comp.replaceEnd = res.ReplaceEnd
				shown := res.Items
				if !cur.comp.manual && isRedundantAutoMatch(shown, word) {
					shown = nil
				}
				if !slices.Equal(cur.comp.items, shown) {
					sel := cur.comp.selectedValue()
					cur.comp.items = shown
					if cur.comp.index >= 0 {
						cur.comp.index = findCompletionIndex(shown, sel)
					}
					cur.comp.reveal = true
				}
				cur.comp.open = len(shown) > 0
			})
		}()
	}

	st.comp.stopTimer()
	delay := time.Duration(0)
	switch kind {
	case compTriggerUpdate:
		delay = compZshDebounce
	case compTriggerAuto:
		delay = compZshAutoDebounce
	}
	if delay == 0 {
		runZsh()
		return
	}
	st.comp.timer = time.AfterFunc(delay, func() {
		a.update(func() {
			cur := a.composerPane(paneID)
			if cur.comp.gen != gen || !cur.comp.active || cur.nl.mode {
				return
			}
			runZsh()
		})
	})
}

func (a *App) applyCompItem(st *composerPaneState, idx int, k *ui.TextKey) bool {
	if !st.comp.open || idx < 0 || idx >= len(st.comp.items) {
		return false
	}
	if k != nil {
		st.draft = k.Text()
	}
	next, caret := applyCompletion(st.draft, st.comp.replaceStart, st.comp.replaceEnd, st.comp.items[idx])
	st.comp.close()
	st.comp.resetDismiss()
	st.draft = next
	st.wantCaret = caret
	if k != nil {
		k.SetText(next)
	} else {
		st.wantFocus = true
	}
	return true
}

func (a *App) acceptCompletion(paneID string, idx int) {
	a.applyCompItem(a.composerPane(paneID), idx, nil)
}

// localizeCompGroup maps common group names from local sources and zsh compadd
// to Kero's localized group labels while leaving specialized upstream group
// names readable as-is.
func localizeCompGroup(group, kind string) string {
	g := strings.ToLower(strings.TrimSpace(group))
	switch {
	case g == "branch" || strings.Contains(g, "local head") || strings.Contains(g, "branch") || strings.Contains(g, "head"):
		return locales.CompGroupBranch()
	case g == "option" || strings.Contains(g, "option"):
		return locales.CompGroupOption()
	case g == "file" || strings.Contains(g, "file") || strings.Contains(g, "director"):
		return locales.CompGroupFile()
	case g == "command" || strings.Contains(g, "command") || strings.Contains(g, "alias") || strings.Contains(g, "builtin"):
		return locales.CompGroupCommand()
	case g == "history":
		return locales.CompGroupHistory()
	case group != "":
		return group
	}
	switch kind {
	case "branch":
		return locales.CompGroupBranch()
	case "flag":
		return locales.CompGroupOption()
	case "dir", "file":
		return locales.CompGroupFile()
	case "cmd":
		return locales.CompGroupCommand()
	case "history":
		return locales.CompGroupHistory()
	}
	return ""
}

func completionKindIcon(kind string) *ui.SVG {
	switch kind {
	case "branch":
		return branchIcon
	case "dir":
		return folderIcon
	case "file":
		return fileIcon
	case "cmd":
		return terminalIcon
	default:
		return returnIcon
	}
}

func measurePrefixWidth(c *ui.Context, family string, fontSize float32, weight int, prefix string) float32 {
	if prefix == "" {
		return 0
	}
	wAll, _ := c.MeasureText(0, ui.Span{Text: prefix + "M", Font: family, Size: fontSize, Weight: weight})
	wM, _ := c.MeasureText(0, ui.Span{Text: "M", Font: family, Size: fontSize, Weight: weight})
	return max(wAll-wM, 0)
}

func (a *App) composerPopoverBottom(c *ui.Context, st *composerPaneState) float32 {
	if edR := st.input.Bounds(c); edR.H > 0 {
		return edR.H + 29
	}
	return 48
}

// composerCompletionPopover renders the Kero-native floating completion menu
// above the Modern Input dock, anchored horizontally to the active caret and
// clamped cleanly inside the pane card.
func (a *App) composerCompletionPopover(c *ui.Context, pal *palette, paneID string, st *composerPaneState) {
	m := &st.comp
	if !m.open || len(m.items) == 0 {
		return
	}
	if m.index >= len(m.items) {
		m.index = len(m.items) - 1
	}

	distinctGroups := 0
	lastG := ""
	for _, it := range m.items {
		g := localizeCompGroup(it.Group, it.Kind)
		if g != "" && g != lastG {
			distinctGroups++
			lastG = g
		}
	}
	showGroups := distinctGroups > 1

	const popW float32 = 344
	const margin float32 = 12

	cardR := a.paneRef("card-" + paneID).Bounds(c)
	edR := st.input.Bounds(c)

	cursorBytes := runeToByteOffset(st.draft, st.caret)
	lineStart := strings.LastIndexByte(st.draft[:cursorBytes], '\n') + 1
	fontSize := max(min(a.set.FontSize, 24), 10)
	prefixW := measurePrefixWidth(c, a.termFamily(), fontSize, a.set.FontWeight, st.draft[lineStart:cursorBytes])

	edOffsetX := float32(37)
	if cardR.W > 0 && edR.W > 0 {
		edOffsetX = edR.X - cardR.X
		if prefixW > edR.W {
			prefixW = float32(math.Mod(float64(prefixW), float64(edR.W)))
		}
	}

	left := edOffsetX + prefixW - 14
	width := popW
	if cardR.W > 0 {
		width = min(popW, max(cardR.W-margin*2, 180))
		maxLeft := max(cardR.W-width-margin, margin)
		left = min(max(left, margin), maxLeft)
	} else {
		left = max(left, margin)
	}

	bottom := a.composerPopoverBottom(c, st)
	box := ui.Column(c.Key("comp-pop-"+paneID)).Absolute().Left(left).Bottom(bottom).Width(width).MaxHeight(260).
		Radius(12).Background(pal.popover).Padding(6).Clip().Label("Completion Popover")
	floating(box, pal).Children(func() {
		list := ui.Scroll(c.Key("comp-list")).Grow(1).MinHeight(0).TrackScroll(&m.scroll)
		reveal := m.reveal
		m.reveal = false
		list.Children(func() {
			prevGroup := ""
			for i, it := range m.items {
				g := localizeCompGroup(it.Group, it.Kind)
				if showGroups && g != "" && g != prevGroup {
					padTop := float32(6)
					if i == 0 {
						padTop = 2
					}
					ui.Text(c, g).FontSize(11).FontWeight(600).TextColor(pal.textFaint).Padding(padTop, 8, 3, 8)
				}
				prevGroup = g

				sel := i == m.index
				row := ui.Row(c.Key(i)).Height(30).Padding(0, 8).Gap(8).AlignItems(ui.Center).Radius(7)
				if sel {
					row.Background(pal.accent.Alpha(0.12))
					if reveal {
						row.ScrollIntoView()
					}
				} else if row.Hovered() {
					row.Background(pal.rowHover)
				}
				if row.Clicked() {
					idx := i
					a.defer_(func() { a.acceptCompletion(paneID, idx) })
				}
				row.Children(func() {
					icoColor := pal.textFaint
					if sel {
						icoColor = pal.accent
					}
					ui.Icon(c, completionKindIcon(it.Kind)).Size(13, 13).TextColor(icoColor).Shrink(0)
					disp := it.Display
					if disp == "" {
						disp = it.Value
					}
					ui.Text(c, disp).Font(a.termFamily()).FontSize(12.5).TextColor(pal.text).SingleLine().Ellipsis("…").Shrink(0).MaxWidth(210)
					if it.Detail != "" {
						ui.Text(c, it.Detail).FontSize(11.5).TextColor(pal.textFaint).SingleLine().Ellipsis("…").Grow(1).MinWidth(0).TextAlign(ui.End)
					}
				})
			}
		})
	})
}
