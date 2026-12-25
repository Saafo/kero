package proto

import (
	"path/filepath"
	"strings"
)

// TokenBounds returns the byte range [start, end) of the shell word around
// cursor, treating escaped spaces ("\ ") as part of the same token.
func TokenBounds(line string, cursor int) (int, int) {
	cursor = min(max(cursor, 0), len(line))
	start := cursor
	for start > 0 {
		ch := line[start-1]
		if ch == ' ' && start >= 2 && line[start-2] == '\\' {
			start -= 2
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == ';' || ch == '|' || ch == '&' {
			break
		}
		start--
	}
	end := cursor
	for end < len(line) {
		ch := line[end]
		if ch == '\\' && end+1 < len(line) && line[end+1] == ' ' {
			end += 2
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == ';' || ch == '|' || ch == '&' {
			break
		}
		end++
	}
	return start, end
}

// CompletionMatchTier scores how candidate matches query (case-insensitively):
//   - 0: exact prefix match
//   - 1: word-boundary match (after '-', '_', '.', '/', ' ', ':', '@', or a
//     camelCase uppercase boundary)
//   - 2: substring match anywhere inside candidate
//   - -1: no match
func CompletionMatchTier(candidate, query string) int {
	if query == "" {
		return 0
	}
	lc := strings.ToLower(candidate)
	lq := strings.ToLower(query)
	if strings.HasPrefix(lc, lq) {
		return 0
	}
	src := candidate
	if len(lc) != len(candidate) {
		src = lc
	}
	found := false
	for off := 0; off+len(lq) <= len(lc); {
		i := strings.Index(lc[off:], lq)
		if i < 0 {
			break
		}
		pos := off + i
		found = true
		if isCompletionWordBoundary(src, pos) {
			return 1
		}
		off = pos + 1
	}
	if found {
		return 2
	}
	return -1
}

func isCompletionWordBoundary(s string, pos int) bool {
	if pos <= 0 {
		return true
	}
	if pos >= len(s) {
		return false
	}
	prev := s[pos-1]
	switch prev {
	case '-', '_', '.', '/', ' ', ':', '@':
		return true
	}
	cur := s[pos]
	return cur >= 'A' && cur <= 'Z' && ((prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9'))
}

// FilterCompletionItems filters and ranks completion candidates against word
// using 3-tier non-prefix matching. When word contains '/', matching is scoped
// strictly to direct children under the directory prefix and Display is
// stripped of that prefix while Value keeps it.
func FilterCompletionItems(items []CompletionItem, word string, limit int) []CompletionItem {
	if len(items) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = 40
	}
	if word == "" {
		n := min(len(items), limit)
		out := make([]CompletionItem, n)
		copy(out, items[:n])
		return out
	}
	if slash := strings.LastIndexByte(word, '/'); slash >= 0 {
		return filterPathCompletionItems(items, word[:slash+1], strings.ReplaceAll(word[slash+1:], `\ `, " "), limit)
	}

	cleanWord := strings.ReplaceAll(word, `\ `, " ")
	var tiers [3][]CompletionItem
	for _, it := range items {
		best := -1
		val := strings.ReplaceAll(it.Value, `\ `, " ")
		disp := strings.ReplaceAll(it.Display, `\ `, " ")
		if t := CompletionMatchTier(val, cleanWord); t >= 0 {
			best = t
		}
		if t := CompletionMatchTier(disp, cleanWord); t >= 0 && (best < 0 || t < best) {
			best = t
		}
		if best >= 0 {
			tiers[best] = append(tiers[best], it)
		}
	}
	out := make([]CompletionItem, 0, min(len(items), limit))
	for t := 0; t < 3 && len(out) < limit; t++ {
		out = append(out, tiers[t]...)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func filterPathCompletionItems(items []CompletionItem, dirPart, base string, limit int) []CompletionItem {
	cleanDir := strings.ReplaceAll(dirPart, `\ `, " ")
	expandedDir := ""
	if strings.HasPrefix(cleanDir, "~/") {
		expandedDir = filepath.Join(Home(), cleanDir[2:])
		if !strings.HasSuffix(expandedDir, "/") {
			expandedDir += "/"
		}
	}

	stripPrefix := func(s string) (string, bool) {
		if strings.HasPrefix(s, dirPart) {
			return s[len(dirPart):], true
		}
		cs := strings.ReplaceAll(s, `\ `, " ")
		if strings.HasPrefix(cs, cleanDir) {
			return cs[len(cleanDir):], true
		}
		if expandedDir != "" && strings.HasPrefix(cs, expandedDir) {
			return cs[len(expandedDir):], true
		}
		return "", false
	}

	var tiers [3][]CompletionItem
	seen := make(map[string]struct{}, len(items))
	for _, it := range items {
		var child, fullVal string
		if c, ok := stripPrefix(it.Value); ok {
			child = c
			fullVal = dirPart + strings.ReplaceAll(strings.ReplaceAll(c, `\ `, " "), " ", `\ `)
		} else if !strings.ContainsRune(strings.TrimSuffix(it.Value, "/"), '/') {
			child = it.Value
			fullVal = dirPart + it.Value
		} else {
			continue
		}
		cleanChild := strings.ReplaceAll(child, `\ `, " ")
		trimmedChild := strings.TrimSuffix(cleanChild, "/")
		if trimmedChild == "" {
			continue
		}
		if it.Kind != "branch" && strings.ContainsRune(trimmedChild, '/') {
			continue
		}
		tier := CompletionMatchTier(trimmedChild, base)
		if tier < 0 {
			continue
		}
		if _, dup := seen[fullVal]; dup {
			continue
		}
		seen[fullVal] = struct{}{}
		it.Value = fullVal
		if it.Kind != "branch" {
			it.Display = cleanChild
		}
		tiers[tier] = append(tiers[tier], it)
	}
	out := make([]CompletionItem, 0, min(len(items), limit))
	for t := 0; t < 3 && len(out) < limit; t++ {
		out = append(out, tiers[t]...)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
