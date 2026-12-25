package main

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"kero/internal/proto"
)

const maxComposerHistory = 2000

// composerHistory holds shell command history loaded lazily from ~/.zsh_history
// plus commands submitted through Modern Input in this session.
type composerHistory struct {
	mu      sync.Mutex
	loaded  bool
	entries []string // oldest first
}

func (h *composerHistory) ensureLoaded() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.loaded {
		return
	}
	h.loaded = true
	h.entries = loadZshHistory(defaultZshHistoryPath())
}

func defaultZshHistoryPath() string {
	if p := os.Getenv("HISTFILE"); p != "" {
		return p
	}
	return filepath.Join(proto.Home(), ".zsh_history")
}

// loadZshHistory parses ~/.zsh_history (both plain lines and extended
// ": <timestamp>:<elapsed>;<cmd>" format, including backslash-escaped
// multiline commands), keeping the most recent maxComposerHistory entries.
func loadZshHistory(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var raw []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var cur strings.Builder
	continuing := false
	for sc.Scan() {
		line := sc.Text()
		if !continuing {
			// Strip zsh extended history prefix ": 1710000000:0;"
			if strings.HasPrefix(line, ": ") {
				if idx := strings.IndexByte(line, ';'); idx > 2 {
					line = line[idx+1:]
				}
			}
			cur.Reset()
		} else {
			cur.WriteByte('\n')
		}
		if strings.HasSuffix(line, `\`) && !strings.HasSuffix(line, `\\`) {
			cur.WriteString(strings.TrimSuffix(line, `\`))
			continuing = true
			continue
		}
		cur.WriteString(line)
		continuing = false
		cmd := strings.TrimSpace(cur.String())
		if cmd == "" {
			continue
		}
		if len(raw) > 0 && raw[len(raw)-1] == cmd {
			continue
		}
		raw = append(raw, cmd)
	}
	if len(raw) > maxComposerHistory {
		raw = raw[len(raw)-maxComposerHistory:]
	}
	return raw
}

// Add appends cmd to the in-memory history list.
func (h *composerHistory) Add(cmd string) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return
	}
	h.ensureLoaded()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.entries) > 0 && h.entries[len(h.entries)-1] == cmd {
		return
	}
	h.entries = append(h.entries, cmd)
	if len(h.entries) > maxComposerHistory {
		h.entries = h.entries[len(h.entries)-maxComposerHistory:]
	}
}

// Len returns the number of loaded history entries.
func (h *composerHistory) Len() int {
	h.ensureLoaded()
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.entries)
}

// At returns entry i (0 = oldest, Len()-1 = newest).
func (h *composerHistory) At(i int) string {
	h.ensureLoaded()
	h.mu.Lock()
	defer h.mu.Unlock()
	if i < 0 || i >= len(h.entries) {
		return ""
	}
	return h.entries[i]
}

// Recent returns up to n most recent commands (oldest to newest).
func (h *composerHistory) Recent(n int) []string {
	h.ensureLoaded()
	h.mu.Lock()
	defer h.mu.Unlock()
	if n <= 0 || len(h.entries) == 0 {
		return nil
	}
	start := max(0, len(h.entries)-n)
	out := make([]string, len(h.entries)-start)
	copy(out, h.entries[start:])
	return out
}

// MatchPrefix returns the most recent single-line history command that starts
// with prefix and is strictly longer than prefix, or "" if none matches.
func (h *composerHistory) MatchPrefix(prefix string) string {
	if prefix == "" || strings.ContainsRune(prefix, '\n') {
		return ""
	}
	h.ensureLoaded()
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.entries) - 1; i >= 0; i-- {
		e := h.entries[i]
		if !strings.ContainsRune(e, '\n') && len(e) > len(prefix) && strings.HasPrefix(e, prefix) {
			return e
		}
	}
	return ""
}
