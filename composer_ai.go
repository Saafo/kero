package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"

	"kero/internal/proto"
	"kero/internal/settings"
	"kero/locales"
)

const (
	aiEmptyDebounce   = 350 * time.Millisecond
	aiTypingDebounce  = 450 * time.Millisecond
	aiMinCooldown     = 1200 * time.Millisecond
	aiErrorBackoff    = 10 * time.Second
	aiRequestTimeout  = 2500 * time.Millisecond
	aiSearchTimeout   = 8 * time.Second
	aiMinConfidence   = 0.72
	aiMaxCacheEntries = 64
	aiMinTypingPrefix = 3
	aiEpochMaxCmds    = 16
	aiEpochKeepOnRoll = 4
)

// aiSuggestConfig is the resolved provider configuration for AI command
// suggestions.
type aiSuggestConfig struct {
	Endpoint   string
	APIKey     string
	Model      string
	Format     string // "openai" or "anthropic"
	Reasoning  string // "off", "minimal", "low", "medium"
	SendOutput bool
}

func aiConfigFromSettings(s settings.Settings) aiSuggestConfig {
	key := strings.TrimSpace(s.ModernInputAIKey)
	if strings.HasPrefix(key, "$") && len(key) > 1 {
		key = os.Getenv(key[1:])
	}
	return aiSuggestConfig{
		Endpoint:   strings.TrimRight(strings.TrimSpace(s.ModernInputAIEndpoint), "/"),
		APIKey:     key,
		Model:      strings.TrimSpace(s.ModernInputAIModel),
		Format:     s.ModernInputAIFormat,
		Reasoning:  s.ModernInputAIReasoning,
		SendOutput: s.ModernInputAISendOutput,
	}
}

func (c aiSuggestConfig) valid() bool {
	return c.Endpoint != "" && c.Model != ""
}

// aiSuggestContext is the compact terminal context sent to the suggestion model.
type aiSuggestContext struct {
	PaneID     string
	Dir        string
	Files      []string
	Git        *proto.GitInfo
	RecentCmds []string
	LastExit   *int
	OutputTail string
	Prefix     string // "" for empty-prompt Next Command, non-empty for mid-typing
	NLMode     bool   // true when completing a natural-language query in # mode
}

func (ctx aiSuggestContext) cacheKey() string {
	h := sha256.New()
	fmt.Fprintf(h, "%v\x00%s\x00%s\x00%s\x00", ctx.NLMode, ctx.Dir, ctx.Prefix, ctx.OutputTail)
	if ctx.Git != nil {
		fmt.Fprintf(h, "%s:%d:%d:%d:%s\x00", ctx.Git.Branch, ctx.Git.Files, ctx.Git.Ahead, ctx.Git.Behind, ctx.Git.State)
	}
	if ctx.LastExit != nil {
		fmt.Fprintf(h, "ec=%d\x00", *ctx.LastExit)
	}
	for _, c := range ctx.RecentCmds {
		h.Write([]byte(c))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// aiSuggestion is a validated model prediction.
type aiSuggestion struct {
	Cmd        string  `json:"cmd"`
	Confidence float64 `json:"confidence"`
}

// aiCommandOption is one candidate shell command returned by # Command Search.
type aiCommandOption struct {
	Cmd  string `json:"cmd"`
	Desc string `json:"desc"`
}

// aiCache is a small thread-safe bounded cache of recent context hashes -> suggestions.
type aiCache struct {
	mu    sync.Mutex
	order []string
	items map[string]string
}

func (c *aiCache) get(k string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.items[k]
	return v, ok
}

func (c *aiCache) put(k, v string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = map[string]string{}
	}
	if _, exists := c.items[k]; !exists {
		c.order = append(c.order, k)
		if len(c.order) > aiMaxCacheEntries {
			delete(c.items, c.order[0])
			c.order = c.order[1:]
		}
	}
	c.items[k] = v
}

// Single unified static system prompt shared across next_cmd, nl_complete,
// and cmd_search so every request in a pane maximizes KV prefix cache reuse.
const aiUnifiedSystemPrompt = `You are a fast terminal assistant embedded in a macOS/Linux zsh prompt.
Every request specifies a Mode at the end of the user message. Respond ONLY with compact JSON matching that mode:

1. Mode=next_cmd: Predict the single most likely next zsh command.
   Format: {"cmd":"<one-line zsh command>","confidence":<0.0 to 1.0>}
   - If Prefix is non-empty, "cmd" MUST start with that exact Prefix and complete it.
   - If Last exit code is non-zero, prefer the most direct diagnostic or fix command.
   - Never suggest destructive commands (rm -rf, git reset --hard, force push, mkfs, dd, drop table/database).
   - Be conservative: if unsure, return {"cmd":"","confidence":0}.

2. Mode=nl_complete: Complete the user's partial natural-language terminal request concisely.
   Format: {"cmd":"<completed natural language request>","confidence":<0.0 to 1.0>}
   - "cmd" MUST start with the exact Prefix and continue in the SAME language (Chinese stays Chinese, English stays English).
   - Output plain natural language, NOT a shell command.
   - If unsure, return {"cmd":"","confidence":0}.

3. Mode=cmd_search: Translate the user's natural-language Request into executable zsh command(s).
   Format: {"options":[{"cmd":"<one-line zsh command>","desc":"<brief description under 40 chars in user's language>"}]}
   - Return 1 option if the intent is unambiguous, or 2 to 4 concise ranked options if multiple commands fit.
   - Every "cmd" must be a single-line executable zsh command matching the environment and project toolchain.`

// buildAIPromptParts splits the user payload into a byte-stable cacheable
// prefix (OS, cwd, top files, append-only session commands) and a compact
// dynamic suffix (git delta, exit code, output tail, mode, prefix/request).
func buildAIPromptParts(ctx aiSuggestContext, mode, request string) (stable, dynamic string) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Environment: %s/%s zsh\n", runtime.GOOS, runtime.GOARCH)
	if ctx.Dir != "" {
		fmt.Fprintf(&sb, "Directory: %s\n", ctx.Dir)
	}
	if len(ctx.Files) > 0 {
		fmt.Fprintf(&sb, "Top files: %s\n", strings.Join(ctx.Files, ", "))
	}
	if len(ctx.RecentCmds) > 0 {
		sb.WriteString("Session commands:\n")
		for _, c := range ctx.RecentCmds {
			sb.WriteString("- ")
			sb.WriteString(c)
			sb.WriteByte('\n')
		}
	}

	var db strings.Builder
	if ctx.Git != nil {
		fmt.Fprintf(&db, "Git: branch=%s changed=%d ahead=%d behind=%d", ctx.Git.Branch, ctx.Git.Files, ctx.Git.Ahead, ctx.Git.Behind)
		if ctx.Git.State != "" {
			fmt.Fprintf(&db, " state=%s", ctx.Git.State)
		}
		db.WriteByte('\n')
	}
	if ctx.LastExit != nil {
		fmt.Fprintf(&db, "Last exit code: %d\n", *ctx.LastExit)
	}
	if ctx.OutputTail != "" {
		db.WriteString("Recent terminal output (tail):\n")
		db.WriteString(ctx.OutputTail)
		db.WriteByte('\n')
	}
	fmt.Fprintf(&db, "Mode: %s\n", mode)
	switch mode {
	case "cmd_search":
		fmt.Fprintf(&db, "Request: %s\n", strings.TrimSpace(request))
	default:
		if ctx.Prefix != "" {
			fmt.Fprintf(&db, "Prefix: %q\n", ctx.Prefix)
		} else {
			db.WriteString("Prefix: <empty>\n")
		}
	}
	return sb.String(), db.String()
}

var (
	ansiRe   = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	secretRe = regexp.MustCompile(`(?i)(api[_-]?key|token|secret|password|passwd|authorization|bearer\s+\S+|sk-[a-z0-9_-]{12,}|ghp_[a-z0-9]{12,}|xox[baprs]-[a-z0-9-]{10,})`)
)

// redactTerminalTail strips ANSI sequences, keeps the last maxLines non-empty
// lines, drops lines looking like secrets, and bounds output to maxChars.
func redactTerminalTail(raw string, maxLines, maxChars int) string {
	clean := ansiRe.ReplaceAllString(raw, "")
	clean = strings.ReplaceAll(clean, "\r\n", "\n")
	clean = strings.ReplaceAll(clean, "\r", "\n")
	lines := strings.Split(clean, "\n")
	var kept []string
	for i := len(lines) - 1; i >= 0 && len(kept) < maxLines; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		if secretRe.MatchString(l) {
			kept = append(kept, "[redacted]")
			continue
		}
		kept = append(kept, l)
	}
	// Reverse back to chronological order.
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	out := strings.Join(kept, "\n")
	if len(out) > maxChars {
		out = out[len(out)-maxChars:]
	}
	return out
}

type dirFilesCacheEntry struct {
	mtime int64
	files []string
}

var (
	dirFilesMu    sync.Mutex
	dirFilesCache = map[string]dirFilesCacheEntry{}
)

func topProjectFiles(dir string, limit int) []string {
	if dir == "" {
		return nil
	}
	st, err := os.Stat(dir)
	if err != nil {
		return nil
	}
	mtime := st.ModTime().UnixNano()
	dirFilesMu.Lock()
	if cached, ok := dirFilesCache[dir]; ok && cached.mtime == mtime {
		dirFilesMu.Unlock()
		return cached.files
	}
	dirFilesMu.Unlock()

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]string, 0, min(len(entries), limit))
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") && name != ".env.example" && name != ".gitignore" {
			continue
		}
		if e.IsDir() {
			name += "/"
		}
		out = append(out, name)
		if len(out) >= limit {
			break
		}
	}
	dirFilesMu.Lock()
	if len(dirFilesCache) > 64 {
		clear(dirFilesCache)
	}
	dirFilesCache[dir] = dirFilesCacheEntry{mtime: mtime, files: out}
	dirFilesMu.Unlock()
	return out
}

// shouldTriggerEmptyAI avoids firing low-value Next Command calls after noisy
// read-only shell commands (ls, pwd, clear, echo) that succeeded.
func shouldTriggerEmptyAI(lastCmd string, lastExit *int, dirChanged bool) bool {
	if lastExit != nil && *lastExit != 0 {
		return true
	}
	if dirChanged {
		return true
	}
	cmd := strings.TrimSpace(lastCmd)
	if cmd == "" {
		return true
	}
	first, _, _ := strings.Cut(cmd, " ")
	switch first {
	case "clear", "cls", "ls", "ll", "la", "l", "pwd", "echo", "printf", "history", "which", "whoami", "date", "true":
		return false
	}
	return true
}

// isLikelyTabCompletionPrefix returns true when the user just typed a path or
// flag delimiter and is far more likely to press Tab than want an AI call.
func isLikelyTabCompletionPrefix(draft string) bool {
	return strings.HasSuffix(draft, "/") || strings.HasSuffix(draft, "--") || strings.HasSuffix(draft, " -")
}

// isDestructiveCommand blocks risky predictions from ever appearing as ghost text.
func isDestructiveCommand(cmd string) bool {
	lc := strings.ToLower(strings.TrimSpace(cmd))
	bad := []string{
		"rm -rf", "rm -fr", "rm -r /",
		"git reset --hard", "git push --force", "git push -f", "git clean -fd",
		"mkfs", "dd if=", "> /dev/", "drop table", "drop database", "truncate table",
		"shutdown", "reboot", ":(){",
	}
	for _, b := range bad {
		if strings.Contains(lc, b) {
			return true
		}
	}
	return false
}

// parseAISuggestion extracts and validates a command or NL completion from the
// model's raw text.
func parseAISuggestion(raw, prefix string) (string, bool) {
	return parseAISuggestionMode(raw, prefix, false)
}

func parseAISuggestionMode(raw, prefix string, nlMode bool) (string, bool) {
	s := stripCodeFence(raw)
	var sug aiSuggestion
	if start, end := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}'); start >= 0 && end > start {
		if err := json.Unmarshal([]byte(s[start:end+1]), &sug); err == nil {
			if sug.Confidence < aiMinConfidence {
				return "", false
			}
			if nlMode {
				return validateNLSuggestion(sug.Cmd, prefix)
			}
			return validateSuggestionCmd(sug.Cmd, prefix)
		}
	}
	return "", false
}

func stripCodeFence(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
		s = strings.TrimSpace(s)
	}
	return s
}

func validateNLSuggestion(text, prefix string) (string, bool) {
	text = strings.TrimRight(text, "\r\n")
	if prefix == "" {
		text = strings.TrimSpace(text)
	}
	if strings.TrimSpace(text) == "" || strings.ContainsAny(text, "\r\n") {
		return "", false
	}
	if prefix != "" {
		if !strings.HasPrefix(text, prefix) || len(text) <= len(prefix) {
			return "", false
		}
	}
	return text, true
}

// parseAICommandSearchOptions parses the JSON response from # Command Search.
func parseAICommandSearchOptions(raw string) []aiCommandOption {
	s := stripCodeFence(raw)
	start, end := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return nil
	}
	var payload struct {
		Options []aiCommandOption `json:"options"`
		Cmd     string            `json:"cmd"`
		Desc    string            `json:"desc"`
	}
	if err := json.Unmarshal([]byte(s[start:end+1]), &payload); err != nil {
		return nil
	}
	rawOpts := payload.Options
	if len(rawOpts) == 0 && strings.TrimSpace(payload.Cmd) != "" {
		rawOpts = []aiCommandOption{{Cmd: payload.Cmd, Desc: payload.Desc}}
	}
	seen := map[string]struct{}{}
	out := make([]aiCommandOption, 0, min(len(rawOpts), 5))
	for _, opt := range rawOpts {
		cmd := strings.TrimSpace(opt.Cmd)
		if cmd == "" || strings.ContainsAny(cmd, "\r\n") {
			continue
		}
		if _, dup := seen[cmd]; dup {
			continue
		}
		seen[cmd] = struct{}{}
		out = append(out, aiCommandOption{
			Cmd:  cmd,
			Desc: strings.TrimSpace(opt.Desc),
		})
		if len(out) >= 5 {
			break
		}
	}
	return out
}

// meetsAIPrefixMin reports whether draft is long enough to trigger mid-typing
// AI ghost completion (2 runes for CJK in NL mode, 3 chars otherwise).
func meetsAIPrefixMin(draft string, nlMode bool) bool {
	if draft == "" || strings.ContainsRune(draft, '\n') {
		return false
	}
	if nlMode {
		runes := []rune(draft)
		hasCJK := false
		for _, r := range runes {
			if r >= 0x2e80 {
				hasCJK = true
				break
			}
		}
		if hasCJK {
			return len(runes) >= 2
		}
	}
	return len(draft) >= aiMinTypingPrefix
}

// acceptGhostWord extends draft by one word/segment from ghost (for Option+Right).
func acceptGhostWord(draft, ghost string) string {
	if ghost == "" || !strings.HasPrefix(ghost, draft) || len(ghost) <= len(draft) {
		return draft
	}
	rem := []rune(ghost[len(draft):])
	if len(rem) == 0 {
		return draft
	}
	i := 0
	// Consume any leading separators first (space, slash, dash).
	for i < len(rem) && (rem[i] == ' ' || rem[i] == '/' || rem[i] == '-') {
		i++
	}
	if i < len(rem) && rem[i] >= 0x2e80 {
		// CJK segment: advance up to 2 runes or until whitespace/punctuation.
		take := 0
		for i < len(rem) && rem[i] >= 0x2e80 && take < 2 {
			i++
			take++
		}
	} else {
		for i < len(rem) && rem[i] != ' ' && rem[i] != '/' && rem[i] != '\t' {
			i++
		}
		if i < len(rem) && (rem[i] == ' ' || rem[i] == '/') {
			i++
		}
	}
	if i == 0 {
		i = 1
	}
	return draft + string(rem[:i])
}

func validateSuggestionCmd(cmd, prefix string) (string, bool) {
	cmd = strings.TrimRight(cmd, "\r\n")
	if prefix == "" {
		cmd = strings.TrimSpace(cmd)
	}
	if strings.TrimSpace(cmd) == "" || strings.ContainsAny(cmd, "\r\n") {
		return "", false
	}
	if isDestructiveCommand(cmd) {
		return "", false
	}
	if prefix != "" {
		if !strings.HasPrefix(cmd, prefix) || len(cmd) <= len(prefix) {
			return "", false
		}
	}
	return cmd, true
}

// Single shared HTTP client with keep-alive pooling across ghost suggestions
// and # Command Search; per-call timeouts are enforced via request contexts.
var aiSharedHTTPClient = &http.Client{
	Transport: &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
	},
}

// fetchAISuggestion calls the configured OpenAI- or Anthropic-compatible HTTP
// endpoint and returns a validated suggestion, or ("", nil) when suppressed by
// the confidence gate.
func fetchAISuggestion(ctx context.Context, cfg aiSuggestConfig, sctx aiSuggestContext) (string, error) {
	if !cfg.valid() {
		return "", nil
	}
	mode := "next_cmd"
	if sctx.NLMode {
		mode = "nl_complete"
	}
	stable, dynamic := buildAIPromptParts(sctx, mode, "")
	content, err := callAIProvider(ctx, cfg, sctx.PaneID, stable, dynamic, 96)
	if err != nil {
		return "", err
	}
	cmd, ok := parseAISuggestionMode(content, sctx.Prefix, sctx.NLMode)
	if !ok {
		return "", nil
	}
	return cmd, nil
}

// fetchAICommandSearch translates a natural-language query from # mode into
// 1..N candidate zsh commands, sharing the exact same cacheable prefix.
func fetchAICommandSearch(ctx context.Context, cfg aiSuggestConfig, sctx aiSuggestContext, query string) ([]aiCommandOption, error) {
	if !cfg.valid() {
		return nil, errors.New("AI provider not configured")
	}
	stable, dynamic := buildAIPromptParts(sctx, "cmd_search", query)
	content, err := callAIProvider(ctx, cfg, sctx.PaneID, stable, dynamic, 320)
	if err != nil {
		return nil, err
	}
	return parseAICommandSearchOptions(content), nil
}

func isOfficialOpenAI(endpoint string) bool {
	return strings.Contains(strings.ToLower(endpoint), "api.openai.com")
}

func apiURL(endpoint, path string) string {
	ep := strings.TrimRight(endpoint, "/")
	if strings.HasSuffix(ep, "/v1") {
		return ep + path
	}
	return ep + "/v1" + path
}

func callAIProvider(ctx context.Context, cfg aiSuggestConfig, paneID, stablePrefix, dynamicSuffix string, maxTokens int) (string, error) {
	var req *http.Request
	var err error

	switch cfg.Format {
	case "anthropic":
		// Standard Anthropic ephemeral prompt caching on both static system
		// prompt and the byte-stable session prefix block.
		body := map[string]any{
			"model":       cfg.Model,
			"max_tokens":  maxTokens,
			"temperature": 0.2,
			"system": []map[string]any{
				{
					"type":          "text",
					"text":          aiUnifiedSystemPrompt,
					"cache_control": map[string]string{"type": "ephemeral"},
				},
			},
			"messages": []map[string]any{
				{
					"role": "user",
					"content": []map[string]any{
						{
							"type":          "text",
							"text":          stablePrefix,
							"cache_control": map[string]string{"type": "ephemeral"},
						},
						{
							"type": "text",
							"text": dynamicSuffix,
						},
					},
				},
			},
		}
		if cfg.Reasoning != "" && cfg.Reasoning != "off" {
			budget := map[string]int{"minimal": 1024, "low": 1024, "medium": 2048}[cfg.Reasoning]
			if budget > 0 {
				body["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
				body["max_tokens"] = budget + maxTokens
				delete(body, "temperature")
			}
		}
		b, _ := json.Marshal(body)
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, apiURL(cfg.Endpoint, "/messages"), bytes.NewReader(b))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("anthropic-version", "2023-06-01")
		if cfg.APIKey != "" {
			req.Header.Set("x-api-key", cfg.APIKey)
		}

	case "openai-responses":
		body := map[string]any{
			"model":             cfg.Model,
			"instructions":      aiUnifiedSystemPrompt,
			"input":             stablePrefix + "\n" + dynamicSuffix,
			"max_output_tokens": maxTokens,
			"store":             false,
		}
		if cfg.Reasoning != "" && cfg.Reasoning != "off" {
			body["reasoning"] = map[string]string{"effort": cfg.Reasoning}
		}
		if paneID != "" && isOfficialOpenAI(cfg.Endpoint) {
			body["prompt_cache_key"] = "kero-mi-" + paneID
		}
		b, _ := json.Marshal(body)
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, apiURL(cfg.Endpoint, "/responses"), bytes.NewReader(b))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		if cfg.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		}

	default: // "openai" (OpenAI Chat Completions)
		body := map[string]any{
			"model":       cfg.Model,
			"max_tokens":  maxTokens,
			"temperature": 0.2,
			"messages": []map[string]string{
				{"role": "system", "content": aiUnifiedSystemPrompt},
				{"role": "user", "content": stablePrefix + "\n" + dynamicSuffix},
			},
		}
		if cfg.Reasoning != "" && cfg.Reasoning != "off" {
			body["reasoning_effort"] = cfg.Reasoning
		}
		if paneID != "" && isOfficialOpenAI(cfg.Endpoint) {
			body["prompt_cache_key"] = "kero-mi-" + paneID
		}
		b, _ := json.Marshal(body)
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, apiURL(cfg.Endpoint, "/chat/completions"), bytes.NewReader(b))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		if cfg.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		}
	}

	resp, err := aiSharedHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return "", fmt.Errorf("ai provider status %d", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return "", errors.New("ai provider rejected request")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}

	var content string
	switch cfg.Format {
	case "anthropic":
		var parsed struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(data, &parsed); err != nil {
			return "", err
		}
		for _, blk := range parsed.Content {
			if blk.Type == "text" {
				content += blk.Text
			}
		}
	case "openai-responses":
		var parsed struct {
			OutputText string `json:"output_text"`
			Output     []struct {
				Type    string `json:"type"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
		}
		if err := json.Unmarshal(data, &parsed); err != nil {
			return "", err
		}
		if parsed.OutputText != "" {
			content = parsed.OutputText
		} else {
			for _, item := range parsed.Output {
				for _, blk := range item.Content {
					if blk.Type == "output_text" || blk.Type == "text" {
						content += blk.Text
					}
				}
			}
		}
	default:
		var parsed struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(data, &parsed); err != nil {
			return "", err
		}
		if len(parsed.Choices) > 0 {
			content = parsed.Choices[0].Message.Content
		}
	}
	return content, nil
}

// nlSearchState holds per-pane state for # AI Command Search mode.
type nlSearchState struct {
	mode       bool
	loading    bool
	cancelFn   context.CancelFunc
	gen        int
	opts       []aiCommandOption
	optsOpen   bool
	optsIdx    int
	optsReveal bool
	optsScroll ui.ScrollState
}

func (n *nlSearchState) cancel() {
	n.gen++
	if n.cancelFn != nil {
		n.cancelFn()
		n.cancelFn = nil
	}
	n.loading = false
}

func (n *nlSearchState) closeOptions() {
	n.optsOpen = false
	n.opts = nil
	n.optsIdx = 0
}

func (n *nlSearchState) exit() {
	n.cancel()
	n.closeOptions()
	n.mode = false
}

// ghostState holds per-pane inline ghost text, KV-cache command epoch history,
// Esc dismissal suppression, and AI request cooldown/debounce timers.
type ghostState struct {
	text           string   // full predicted command or NL sentence
	epochCmds      []string // append-only pane history for KV prefix caching
	lastCmd        string
	lastDir        string
	dismissed      bool
	dismissedDraft string
	acceptMenuOpen bool
	lastReqAt      time.Time
	backoffUntil   time.Time
	timer          *time.Timer
	cancelFn       context.CancelFunc
	gen            int
}

func (g *ghostState) cancel() {
	g.gen++
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	if g.cancelFn != nil {
		g.cancelFn()
		g.cancelFn = nil
	}
}

func (g *ghostState) clear() {
	g.cancel()
	g.text = ""
	g.acceptMenuOpen = false
}

func (g *ghostState) dismiss(draft string) {
	g.clear()
	g.dismissed = true
	g.dismissedDraft = draft
}

func (g *ghostState) resetDismiss() {
	g.dismissed = false
	g.dismissedDraft = ""
}

func (g *ghostState) recordCommand(trimmed string) {
	g.lastCmd = trimmed
	if trimmed == "" {
		return
	}
	g.epochCmds = append(g.epochCmds, trimmed)
	if len(g.epochCmds) > aiEpochMaxCmds {
		g.epochCmds = append([]string(nil), g.epochCmds[len(g.epochCmds)-aiEpochKeepOnRoll:]...)
	}
}

// epochCommands returns an append-only command list for KV prefix caching.
func (g *ghostState) epochCommands(hist *composerHistory) []string {
	if len(g.epochCmds) == 0 && hist != nil {
		g.epochCmds = append([]string(nil), hist.Recent(aiEpochKeepOnRoll)...)
	}
	return append([]string(nil), g.epochCmds...)
}

func (a *App) pickAICommandOption(paneID string, idx int) {
	st := a.composerPane(paneID)
	if !st.nl.optsOpen || idx < 0 || idx >= len(st.nl.opts) {
		return
	}
	cmd := st.nl.opts[idx].Cmd
	st.exitNLMode()
	st.draft = cmd
	st.wantCaret = utf8.RuneCountInString(cmd)
	st.wantFocus = true
}

func (a *App) runAICommandSearch(p *proto.Pane, st *composerPaneState, query string) {
	cfg := aiConfigFromSettings(a.set)
	if !cfg.valid() {
		a.toast("AI endpoint or model not configured")
		return
	}
	st.ghost.clear()
	st.nl.closeOptions()
	st.nl.cancel()

	reqCtx, cancel := context.WithTimeout(context.Background(), aiSearchTimeout)
	st.nl.cancelFn = cancel
	st.nl.loading = true
	gen := st.nl.gen
	paneID := p.ID
	sctx := a.snapshotAIContext(p, st, "", cfg.SendOutput, false)

	go func() {
		opts, err := fetchAICommandSearch(reqCtx, cfg, sctx, query)
		cancel()
		a.update(func() {
			cur := a.composerPane(paneID)
			if cur.nl.gen != gen {
				return
			}
			cur.nl.loading = false
			cur.nl.cancelFn = nil
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					a.toast(err.Error())
				}
				return
			}
			if len(opts) == 0 {
				a.toast("No command suggestion")
				return
			}
			if len(opts) == 1 {
				cur.exitNLMode()
				cur.draft = opts[0].Cmd
				cur.wantCaret = utf8.RuneCountInString(cur.draft)
				cur.wantFocus = true
				return
			}
			cur.nl.opts = opts
			cur.nl.optsIdx = 0
			cur.nl.optsOpen = true
			cur.nl.optsReveal = true
		})
	}()
}

// snapshotAIContext captures main-thread pane metadata and optional terminal
// tail for off-thread AI requests.
func (a *App) snapshotAIContext(p *proto.Pane, st *composerPaneState, prefix string, sendOutput, nlMode bool) aiSuggestContext {
	var gitCopy *proto.GitInfo
	if p.Git != nil {
		g := *p.Git
		gitCopy = &g
	}
	var exitCopy *int
	if p.LastExit != nil {
		e := *p.LastExit
		exitCopy = &e
	}
	var rawScreen string
	if sendOutput {
		if t := a.termFor(p.ID); t != nil {
			rawScreen = t.Text()
		}
	}
	sctx := aiSuggestContext{
		PaneID:     p.ID,
		Dir:        p.WorkDir(),
		Files:      topProjectFiles(p.WorkDir(), 15),
		Git:        gitCopy,
		RecentCmds: st.ghost.epochCommands(&a.comp.hist),
		LastExit:   exitCopy,
		Prefix:     prefix,
		NLMode:     nlMode,
	}
	if rawScreen != "" {
		sctx.OutputTail = redactTerminalTail(rawScreen, 15, 1200)
	}
	return sctx
}

func (a *App) scheduleAISuggestion(p *proto.Pane, st *composerPaneState, delay time.Duration) {
	cfg := aiConfigFromSettings(a.set)
	if !cfg.valid() {
		return
	}
	now := time.Now()
	if now.Before(st.ghost.backoffUntil) {
		return
	}
	if since := now.Sub(st.ghost.lastReqAt); since < aiMinCooldown {
		delay = max(delay, aiMinCooldown-since)
	}

	st.ghost.cancel()
	gen := st.ghost.gen
	paneID := p.ID
	prefix := st.draft
	nlMode := st.nl.mode
	sctx := a.snapshotAIContext(p, st, prefix, cfg.SendOutput, nlMode)

	st.ghost.timer = time.AfterFunc(delay, func() {
		key := sctx.cacheKey()
		if cached, ok := a.comp.aiCache.get(key); ok {
			a.update(func() {
				cur := a.composerPane(paneID)
				if cur.ghost.gen == gen && cur.draft == prefix && cur.nl.mode == nlMode {
					cur.ghost.text = cached
				}
			})
			return
		}

		reqCtx, cancel := context.WithTimeout(context.Background(), aiRequestTimeout)
		a.update(func() {
			cur := a.composerPane(paneID)
			if cur.ghost.gen != gen {
				cancel()
				return
			}
			cur.ghost.cancelFn = cancel
			cur.ghost.lastReqAt = time.Now()
		})

		cmd, err := fetchAISuggestion(reqCtx, cfg, sctx)
		cancel()
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				a.update(func() {
					cur := a.composerPane(paneID)
					cur.ghost.backoffUntil = time.Now().Add(aiErrorBackoff)
				})
			}
			return
		}
		a.comp.aiCache.put(key, cmd)
		a.update(func() {
			cur := a.composerPane(paneID)
			if cur.ghost.gen == gen && cur.draft == prefix && cur.nl.mode == nlMode {
				cur.ghost.text = cmd
			}
		})
	})
}

// composerAIOptionsPopover renders the multi-option candidate list returned by
// # Command Search when a natural-language request maps to several commands.
func (a *App) composerAIOptionsPopover(c *ui.Context, pal *palette, paneID string, st *composerPaneState) {
	if !st.nl.optsOpen || len(st.nl.opts) == 0 {
		return
	}
	st.nl.optsIdx = min(max(st.nl.optsIdx, 0), len(st.nl.opts)-1)

	bottom := a.composerPopoverBottom(c, st)
	box := ui.Column(c.Key("ai-opts-pop-"+paneID)).Absolute().Left(24).Right(24).Bottom(bottom).MaxWidth(560).MaxHeight(240).
		Radius(12).Background(pal.popover).Padding(6).Clip()
	floating(box, pal).Children(func() {
		ui.Text(c, locales.ComposerAISelectGroup()).FontSize(11).FontWeight(600).TextColor(pal.textFaint).Padding(2, 8, 4, 8)
		list := ui.Scroll(c.Key("ai-opts-list")).Grow(1).MinHeight(0).TrackScroll(&st.nl.optsScroll)
		reveal := st.nl.optsReveal
		st.nl.optsReveal = false
		list.Children(func() {
			for i, opt := range st.nl.opts {
				sel := i == st.nl.optsIdx
				row := ui.Row(c.Key(i)).Height(32).Padding(0, 8).Gap(10).AlignItems(ui.Center).Radius(7)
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
					a.defer_(func() { a.pickAICommandOption(paneID, idx) })
				}
				row.Children(func() {
					icoColor := pal.textFaint
					if sel {
						icoColor = pal.accent
					}
					ui.Icon(c, terminalIcon).Size(13, 13).TextColor(icoColor).Shrink(0)
					ui.Text(c, opt.Cmd).Font(a.termFamily()).FontSize(12.5).TextColor(pal.text).SingleLine().Ellipsis("…").Shrink(1).MinWidth(80)
					if opt.Desc != "" {
						ui.Text(c, opt.Desc).FontSize(11.5).TextColor(pal.textFaint).SingleLine().Ellipsis("…").Grow(1).MinWidth(0).TextAlign(ui.End)
					}
				})
			}
		})
	})
}

// composerAcceptKeyPopover renders the compact 2-item right-click menu on the
// ghost-text kbd pill to switch the accept key between Right Arrow and Tab.
func (a *App) composerAcceptKeyPopover(c *ui.Context, pal *palette, paneID string, st *composerPaneState) {
	if !st.ghost.acceptMenuOpen {
		return
	}
	cur := a.set.ModernInputAcceptKey
	if cur != "tab" {
		cur = "right"
	}
	box := ui.Column(c.Key("accept-pop-"+paneID)).Absolute().Right(14).Bottom(46).Width(196).
		Radius(11).Background(pal.popover).Padding(5).Clip()
	floating(box, pal).Children(func() {
		items := []struct {
			id, label, key string
		}{
			{"right", locales.ComposerAcceptRight(), "→"},
			{"tab", locales.ComposerAcceptTab(), "⇥"},
		}
		for _, it := range items {
			sel := it.id == cur
			row := ui.Row(c.Key(it.id)).Height(28).Padding(0, 8).Gap(8).AlignItems(ui.Center).Radius(7)
			if sel {
				row.Background(pal.accent.Alpha(0.12))
			} else if row.Hovered() {
				row.Background(pal.rowHover)
			}
			if row.Clicked() {
				choice := it.id
				a.defer_(func() {
					s := a.set
					s.ModernInputAcceptKey = choice
					a.applySettings(s)
					st.ghost.acceptMenuOpen = false
					st.wantFocus = true
				})
			}
			row.Children(func() {
				ui.Text(c, it.label).FontSize(12).TextColor(pal.text).Grow(1).SingleLine()
				ui.Text(c, it.key).FontSize(11).TextColor(pal.textFaint).SingleLine().Shrink(0)
			})
		}
	})
}
