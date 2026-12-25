package main

import (
	"strings"
	"unicode"
)

// vimState holds per-pane Vim editing state for Modern Input.
type vimState struct {
	normal      bool
	pending     rune // pending operator: 'd', 'c', 'y', 'g'
	lastKeyRune rune // dedup guard if both InputKeyDown and InputText fire for one key
	yank        string
	undo        []vimSnap
	redo        []vimSnap
}

type vimSnap struct {
	text  string
	caret int
}

// vimResult describes the outcome of processing one key in Vim Normal mode.
type vimResult struct {
	handled     bool
	text        string
	textChanged bool
	caret       int
	moveCaret   bool
	submit      bool
}

func (v *vimState) pushUndo(text string, caret int) {
	if len(v.undo) > 0 && v.undo[len(v.undo)-1].text == text {
		return
	}
	v.undo = append(v.undo, vimSnap{text: text, caret: caret})
	if len(v.undo) > 100 {
		v.undo = v.undo[len(v.undo)-100:]
	}
	v.redo = nil
}

func (v *vimState) enterNormal(text string, caret int) int {
	v.normal = true
	v.pending = 0
	rs := []rune(text)
	if caret > 0 && caret == len(rs) {
		return caret - 1
	}
	return clampCaret(rs, caret)
}

func (v *vimState) enterInsert() {
	v.normal = false
	v.pending = 0
}

// handleNormalKey processes a single key press in Vim Normal mode.
// ch is the typed rune (0 for non-character keys); ctrl indicates Ctrl modifier.
func (v *vimState) handleNormalKey(text string, caret int, ch rune, ctrl bool) vimResult {
	rs := []rune(text)
	n := len(rs)
	caret = clampCaret(rs, caret)

	if ctrl {
		if ch == 'r' || ch == 'R' {
			if len(v.redo) == 0 {
				return vimResult{handled: true}
			}
			v.undo = append(v.undo, vimSnap{text: text, caret: caret})
			s := v.redo[len(v.redo)-1]
			v.redo = v.redo[:len(v.redo)-1]
			return vimResult{handled: true, text: s.text, textChanged: true, caret: s.caret, moveCaret: true}
		}
		return vimResult{handled: false}
	}

	// Operator-pending sequences: dd, dw, d$, d0, cc, cw, c$, yy, gg.
	if v.pending != 0 {
		op := v.pending
		v.pending = 0
		switch op {
		case 'g':
			if ch == 'g' {
				return vimResult{handled: true, caret: 0, moveCaret: true}
			}
			return vimResult{handled: true}
		case 'd', 'c', 'y':
			start, end, ok := vimOperatorRange(rs, caret, op, ch)
			if !ok {
				return vimResult{handled: true}
			}
			yanked := string(rs[start:end])
			v.yank = yanked
			if op == 'y' {
				return vimResult{handled: true}
			}
			v.pushUndo(text, caret)
			next := string(rs[:start]) + string(rs[end:])
			nextCaret := start
			if op == 'c' {
				v.enterInsert()
			} else {
				nextCaret = clampNormalCaret([]rune(next), start)
			}
			return vimResult{handled: true, text: next, textChanged: true, caret: nextCaret, moveCaret: true}
		}
	}

	switch ch {
	case 'h':
		ls, _ := vimLineBounds(rs, caret)
		if caret > ls {
			caret--
		}
		return vimResult{handled: true, caret: caret, moveCaret: true}
	case 'l':
		_, le := vimLineBounds(rs, caret)
		if caret+1 < le {
			caret++
		}
		return vimResult{handled: true, caret: caret, moveCaret: true}
	case 'j':
		return vimResult{handled: true, caret: vimMoveVertical(rs, caret, 1), moveCaret: true}
	case 'k':
		return vimResult{handled: true, caret: vimMoveVertical(rs, caret, -1), moveCaret: true}
	case '0':
		ls, _ := vimLineBounds(rs, caret)
		return vimResult{handled: true, caret: ls, moveCaret: true}
	case '^':
		ls, le := vimLineBounds(rs, caret)
		for ls < le && (rs[ls] == ' ' || rs[ls] == '\t') {
			ls++
		}
		return vimResult{handled: true, caret: ls, moveCaret: true}
	case '$':
		ls, le := vimLineBounds(rs, caret)
		if le > ls {
			return vimResult{handled: true, caret: le - 1, moveCaret: true}
		}
		return vimResult{handled: true, caret: le, moveCaret: true}
	case 'w':
		return vimResult{handled: true, caret: vimNextWord(rs, caret), moveCaret: true}
	case 'b':
		return vimResult{handled: true, caret: vimPrevWord(rs, caret), moveCaret: true}
	case 'e':
		return vimResult{handled: true, caret: vimEndWord(rs, caret), moveCaret: true}
	case 'G':
		if n == 0 {
			return vimResult{handled: true, caret: 0, moveCaret: true}
		}
		ls, _ := vimLineBounds(rs, n-1)
		return vimResult{handled: true, caret: ls, moveCaret: true}
	case 'g', 'd', 'c', 'y':
		v.pending = ch
		return vimResult{handled: true}

	// Mode transitions to Insert
	case 'i':
		v.enterInsert()
		return vimResult{handled: true, caret: caret, moveCaret: true}
	case 'a':
		v.enterInsert()
		_, le := vimLineBounds(rs, caret)
		if caret < le {
			caret++
		}
		return vimResult{handled: true, caret: caret, moveCaret: true}
	case 'I':
		v.enterInsert()
		ls, le := vimLineBounds(rs, caret)
		for ls < le && (rs[ls] == ' ' || rs[ls] == '\t') {
			ls++
		}
		return vimResult{handled: true, caret: ls, moveCaret: true}
	case 'A':
		v.enterInsert()
		_, le := vimLineBounds(rs, caret)
		return vimResult{handled: true, caret: le, moveCaret: true}
	case 'o':
		v.pushUndo(text, caret)
		v.enterInsert()
		_, le := vimLineBounds(rs, caret)
		next := string(rs[:le]) + "\n" + string(rs[le:])
		return vimResult{handled: true, text: next, textChanged: true, caret: le + 1, moveCaret: true}
	case 'O':
		v.pushUndo(text, caret)
		v.enterInsert()
		ls, _ := vimLineBounds(rs, caret)
		next := string(rs[:ls]) + "\n" + string(rs[ls:])
		return vimResult{handled: true, text: next, textChanged: true, caret: ls, moveCaret: true}

	// Single-key edits
	case 'x':
		_, le := vimLineBounds(rs, caret)
		if caret >= le || n == 0 {
			return vimResult{handled: true}
		}
		v.pushUndo(text, caret)
		v.yank = string(rs[caret : caret+1])
		next := string(rs[:caret]) + string(rs[caret+1:])
		return vimResult{handled: true, text: next, textChanged: true, caret: clampNormalCaret([]rune(next), caret), moveCaret: true}
	case 'X':
		ls, _ := vimLineBounds(rs, caret)
		if caret <= ls || n == 0 {
			return vimResult{handled: true}
		}
		v.pushUndo(text, caret)
		v.yank = string(rs[caret-1 : caret])
		next := string(rs[:caret-1]) + string(rs[caret:])
		return vimResult{handled: true, text: next, textChanged: true, caret: caret - 1, moveCaret: true}
	case 'D':
		_, le := vimLineBounds(rs, caret)
		if caret >= le {
			return vimResult{handled: true}
		}
		v.pushUndo(text, caret)
		v.yank = string(rs[caret:le])
		next := string(rs[:caret]) + string(rs[le:])
		return vimResult{handled: true, text: next, textChanged: true, caret: clampNormalCaret([]rune(next), caret), moveCaret: true}
	case 'C':
		_, le := vimLineBounds(rs, caret)
		v.pushUndo(text, caret)
		v.yank = string(rs[caret:le])
		v.enterInsert()
		next := string(rs[:caret]) + string(rs[le:])
		return vimResult{handled: true, text: next, textChanged: true, caret: caret, moveCaret: true}
	case 's':
		_, le := vimLineBounds(rs, caret)
		v.pushUndo(text, caret)
		v.enterInsert()
		if caret < le {
			v.yank = string(rs[caret : caret+1])
			next := string(rs[:caret]) + string(rs[caret+1:])
			return vimResult{handled: true, text: next, textChanged: true, caret: caret, moveCaret: true}
		}
		return vimResult{handled: true, caret: caret, moveCaret: true}
	case 'S':
		ls, le := vimLineBounds(rs, caret)
		v.pushUndo(text, caret)
		v.yank = string(rs[ls:le])
		v.enterInsert()
		next := string(rs[:ls]) + string(rs[le:])
		return vimResult{handled: true, text: next, textChanged: true, caret: ls, moveCaret: true}
	case 'p':
		if v.yank == "" {
			return vimResult{handled: true}
		}
		v.pushUndo(text, caret)
		_, le := vimLineBounds(rs, caret)
		at := caret
		if at < le {
			at++
		}
		y := []rune(v.yank)
		next := string(rs[:at]) + v.yank + string(rs[at:])
		return vimResult{handled: true, text: next, textChanged: true, caret: max(at, at+len(y)-1), moveCaret: true}
	case 'P':
		if v.yank == "" {
			return vimResult{handled: true}
		}
		v.pushUndo(text, caret)
		y := []rune(v.yank)
		next := string(rs[:caret]) + v.yank + string(rs[caret:])
		return vimResult{handled: true, text: next, textChanged: true, caret: max(caret, caret+len(y)-1), moveCaret: true}
	case 'u':
		if len(v.undo) == 0 {
			return vimResult{handled: true}
		}
		v.redo = append(v.redo, vimSnap{text: text, caret: caret})
		s := v.undo[len(v.undo)-1]
		v.undo = v.undo[:len(v.undo)-1]
		return vimResult{handled: true, text: s.text, textChanged: true, caret: s.caret, moveCaret: true}
	}

	// Consume unrecognized printable keys in Normal mode so they don't leak into text.
	return vimResult{handled: true}
}

func vimOperatorRange(rs []rune, caret int, op, motion rune) (int, int, bool) {
	n := len(rs)
	ls, le := vimLineBounds(rs, caret)
	if motion == op {
		// Whole line (dd / cc / yy)
		if op == 'd' {
			start, end := ls, le
			if end < n && rs[end] == '\n' {
				end++
			} else if start > 0 && rs[start-1] == '\n' {
				start--
			}
			return start, end, start < end || n == 0
		}
		return ls, le, true
	}
	switch motion {
	case 'w':
		end := vimNextWordRange(rs, caret, le)
		return caret, end, caret < end
	case 'b':
		start := vimPrevWord(rs, caret)
		return start, caret, start < caret
	case 'e':
		end := min(n, vimEndWord(rs, caret)+1)
		return caret, end, caret < end
	case '$':
		return caret, le, caret < le
	case '0':
		return ls, caret, ls < caret
	}
	return 0, 0, false
}

func clampCaret(rs []rune, c int) int {
	return min(max(c, 0), len(rs))
}

func clampNormalCaret(rs []rune, c int) int {
	if len(rs) == 0 {
		return 0
	}
	c = min(max(c, 0), len(rs)-1)
	ls, le := vimLineBounds(rs, c)
	if c >= le && le > ls {
		return le - 1
	}
	return c
}

func vimLineBounds(rs []rune, caret int) (int, int) {
	caret = clampCaret(rs, caret)
	start := caret
	for start > 0 && rs[start-1] != '\n' {
		start--
	}
	end := caret
	for end < len(rs) && rs[end] != '\n' {
		end++
	}
	return start, end
}

func vimMoveVertical(rs []rune, caret, delta int) int {
	ls, le := vimLineBounds(rs, caret)
	col := caret - ls
	if delta < 0 {
		if ls == 0 {
			return caret
		}
		pls, ple := vimLineBounds(rs, ls-1)
		if ple == pls {
			return pls
		}
		return min(pls+col, ple-1)
	}
	if le >= len(rs) {
		return caret
	}
	nls, nle := vimLineBounds(rs, le+1)
	if nle == nls {
		return nls
	}
	return min(nls+col, nle-1)
}

func vimWordClass(r rune) int {
	switch {
	case unicode.IsSpace(r):
		return 0
	case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
		return 1
	default:
		return 2
	}
}

func vimNextWord(rs []rune, caret int) int {
	n := len(rs)
	if caret >= n {
		return n
	}
	i := caret
	c := vimWordClass(rs[i])
	if c != 0 {
		for i < n && vimWordClass(rs[i]) == c {
			i++
		}
	}
	for i < n && vimWordClass(rs[i]) == 0 {
		i++
	}
	if i >= n && n > 0 {
		return n - 1
	}
	return i
}

// vimNextWordRange returns the exclusive end offset for operator motions like dw/cw.
func vimNextWordRange(rs []rune, caret, lineEnd int) int {
	if caret >= lineEnd {
		return lineEnd
	}
	i := caret
	c := vimWordClass(rs[i])
	if c != 0 {
		for i < lineEnd && vimWordClass(rs[i]) == c {
			i++
		}
	}
	for i < lineEnd && vimWordClass(rs[i]) == 0 {
		i++
	}
	return i
}

func vimPrevWord(rs []rune, caret int) int {
	if caret <= 0 {
		return 0
	}
	i := caret - 1
	for i > 0 && vimWordClass(rs[i]) == 0 {
		i--
	}
	c := vimWordClass(rs[i])
	for i > 0 && vimWordClass(rs[i-1]) == c {
		i--
	}
	return i
}

func vimEndWord(rs []rune, caret int) int {
	n := len(rs)
	if n == 0 || caret >= n-1 {
		return max(0, n-1)
	}
	i := caret + 1
	for i < n-1 && vimWordClass(rs[i]) == 0 {
		i++
	}
	c := vimWordClass(rs[i])
	for i < n-1 && vimWordClass(rs[i+1]) == c {
		i++
	}
	return i
}

// isOnFirstLine reports whether rune offset caret is on the first line of s.
func isOnFirstLine(s string, caret int) bool {
	rs := []rune(s)
	caret = clampCaret(rs, caret)
	return !strings.ContainsRune(string(rs[:caret]), '\n')
}

// isOnLastLine reports whether rune offset caret is on the last line of s.
func isOnLastLine(s string, caret int) bool {
	rs := []rune(s)
	caret = clampCaret(rs, caret)
	return !strings.ContainsRune(string(rs[caret:]), '\n')
}
