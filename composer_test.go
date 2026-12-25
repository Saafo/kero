package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"

	"kero/internal/proto"
)

type captureConn struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	done chan struct{}
}

func newCaptureConn() *captureConn { return &captureConn{done: make(chan struct{})} }

func (c *captureConn) Read([]byte) (int, error) {
	<-c.done
	return 0, io.EOF
}

func (c *captureConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.buf.Write(p)
	c.mu.Unlock()
	return len(p), nil
}

func (c *captureConn) Close() error {
	select {
	case <-c.done:
	default:
		close(c.done)
	}
	return nil
}

func (c *captureConn) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func TestLoadZshHistoryAndPrefixMatch(t *testing.T) {
	f := filepath.Join(t.TempDir(), ".zsh_history")
	content := strings.Join([]string{
		": 1700000001:0;git status",
		": 1700000002:0;git status",
		": 1700000003:0;echo hello \\",
		"world",
		"go test ./internal/daemon/...",
		": 1700000004:0;git checkout saafo/modern-input",
	}, "\n") + "\n"
	if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got := loadZshHistory(f)
	want := []string{
		"git status",
		"echo hello \nworld",
		"go test ./internal/daemon/...",
		"git checkout saafo/modern-input",
	}
	if len(got) != len(want) {
		t.Fatalf("len=%d got=%q want=%q", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] got %q, want %q", i, got[i], want[i])
		}
	}

	h := &composerHistory{loaded: true, entries: got}
	if m := h.MatchPrefix("git ch"); m != "git checkout saafo/modern-input" {
		t.Fatalf("MatchPrefix = %q, want git checkout saafo/modern-input", m)
	}
	if m := h.MatchPrefix("git checkout saafo/modern-input"); m != "" {
		t.Fatalf("exact match should not return ghost text: %q", m)
	}
	// Trailing spaces are part of the command prefix and must match strictly.
	h2 := &composerHistory{loaded: true, entries: []string{"cd Downloads"}}
	if m := h2.MatchPrefix("cd "); m != "cd Downloads" {
		t.Fatalf("MatchPrefix('cd ') = %q, want 'cd Downloads'", m)
	}
	if m := h2.MatchPrefix("cd  "); m != "" {
		t.Fatalf("MatchPrefix('cd  ') should not ignore extra space, got %q", m)
	}
}

func TestComposerVimMotionsAndEdits(t *testing.T) {
	var v vimState
	text := "git checkout main"
	caret := v.enterNormal(text, len([]rune(text)))
	if !v.normal || caret != len([]rune(text))-1 {
		t.Fatalf("enterNormal: normal=%v caret=%d", v.normal, caret)
	}

	// b moves to start of "main" (index 13)
	res := v.handleNormalKey(text, caret, 'b', false)
	if res.caret != 13 {
		t.Fatalf("b caret=%d, want 13", res.caret)
	}
	caret = res.caret

	// dw deletes "main"
	v.handleNormalKey(text, caret, 'd', false)
	res = v.handleNormalKey(text, caret, 'w', false)
	if !res.textChanged || res.text != "git checkout " {
		t.Fatalf("dw got %q, want %q", res.text, "git checkout ")
	}
	text, caret = res.text, res.caret

	// u undoes dw
	res = v.handleNormalKey(text, caret, 'u', false)
	if !res.textChanged || res.text != "git checkout main" {
		t.Fatalf("undo got %q", res.text)
	}
	text, caret = res.text, res.caret

	// Ctrl+R redoes dw
	res = v.handleNormalKey(text, caret, 'r', true)
	if !res.textChanged || res.text != "git checkout " {
		t.Fatalf("redo got %q", res.text)
	}
	text, caret = res.text, res.caret

	// A enters insert mode at end of line
	res = v.handleNormalKey(text, caret, 'A', false)
	if v.normal || res.caret != len([]rune(text)) {
		t.Fatalf("A: normal=%v caret=%d", v.normal, res.caret)
	}
}

func TestLocalCompletePathsAndApply(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package main"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := localComplete(dir, "cat a", len("cat a"), nil)
	if res.ReplaceStart != 4 || res.ReplaceEnd != 5 {
		t.Fatalf("bounds = %d..%d, want 4..5", res.ReplaceStart, res.ReplaceEnd)
	}
	if len(res.Items) != 2 || res.Items[0].Value != "alpha/" || res.Items[1].Value != "app.go" {
		t.Fatalf("items = %+v", res.Items)
	}

	// Applying a dir does not append space; applying a file does.
	nextDir, _ := applyCompletion("cat a", res.ReplaceStart, res.ReplaceEnd, res.Items[0])
	if nextDir != "cat alpha/" {
		t.Fatalf("dir apply = %q", nextDir)
	}
	nextFile, _ := applyCompletion("cat a", res.ReplaceStart, res.ReplaceEnd, res.Items[1])
	if nextFile != "cat app.go " {
		t.Fatalf("file apply = %q", nextFile)
	}
}

func TestAISuggestionConfidenceRedactionAndProviders(t *testing.T) {
	// Redaction strips ANSI and secrets.
	tail := redactTerminalTail("\x1b[31mFAIL\x1b[0m\nOPENAI_API_KEY=sk-1234567890abcdef1234\nok next line\n", 10, 500)
	if strings.Contains(tail, "sk-12345") || !strings.Contains(tail, "[redacted]") || !strings.Contains(tail, "FAIL") {
		t.Fatalf("unexpected redacted tail: %q", tail)
	}

	// Confidence gate and destructive blocklist.
	if _, ok := parseAISuggestion(`{"cmd":"go test ./...","confidence":0.60}`, ""); ok {
		t.Fatal("low confidence suggestion should be suppressed")
	}
	if _, ok := parseAISuggestion(`{"cmd":"rm -rf /tmp/foo","confidence":0.99}`, ""); ok {
		t.Fatal("destructive command should be suppressed")
	}
	if _, ok := parseAISuggestion(`{"cmd":"git push","confidence":0.95}`, "git co"); ok {
		t.Fatal("mid-typing suggestion must strictly match prefix")
	}
	if cmd, ok := parseAISuggestion(`{"cmd":"git commit -m 'fix'","confidence":0.85}`, "git co"); !ok || cmd != "git commit -m 'fix'" {
		t.Fatalf("valid prefix suggestion failed: ok=%v cmd=%q", ok, cmd)
	}

	// OpenAI-compatible HTTP endpoint with reasoning_effort.
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing auth header")
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"cmd\":\"go test -v ./internal/daemon\",\"confidence\":0.91}"}}]}`))
	}))
	defer srv.Close()

	cfg := aiSuggestConfig{
		Endpoint:  srv.URL + "/v1",
		APIKey:    "test-key",
		Model:     "gpt-5-nano",
		Format:    "openai",
		Reasoning: "minimal",
	}
	cmd, err := fetchAISuggestion(context.Background(), cfg, aiSuggestContext{Dir: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if cmd != "go test -v ./internal/daemon" {
		t.Fatalf("got cmd %q", cmd)
	}
	if gotBody["reasoning_effort"] != "minimal" {
		t.Fatalf("reasoning_effort = %v, want minimal", gotBody["reasoning_effort"])
	}
	if _, hasKey := gotBody["prompt_cache_key"]; hasKey {
		t.Fatal("non-OpenAI local proxy should not receive prompt_cache_key")
	}

	// Anthropic-compatible endpoint receives ephemeral cache_control on static
	// system prompt and stable prefix block.
	var gotAnthropic map[string]any
	antSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected anthropic path %s", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "ant-key" {
			t.Errorf("missing x-api-key header")
		}
		_ = json.NewDecoder(r.Body).Decode(&gotAnthropic)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"{\"cmd\":\"git status\",\"confidence\":0.9}"}]}`))
	}))
	defer antSrv.Close()

	antCfg := aiSuggestConfig{
		Endpoint: antSrv.URL + "/v1",
		APIKey:   "ant-key",
		Model:    "claude-haiku-4-5",
		Format:   "anthropic",
	}
	antCmd, err := fetchAISuggestion(context.Background(), antCfg, aiSuggestContext{PaneID: "p1", Dir: "/repo"})
	if err != nil || antCmd != "git status" {
		t.Fatalf("anthropic fetch failed: err=%v cmd=%q", err, antCmd)
	}
	sysBlocks, ok := gotAnthropic["system"].([]any)
	if !ok || len(sysBlocks) != 1 {
		t.Fatalf("expected structured system blocks with cache_control, got %#v", gotAnthropic["system"])
	}
	if sysMap, _ := sysBlocks[0].(map[string]any); sysMap["cache_control"] == nil {
		t.Fatalf("expected cache_control on anthropic system block: %#v", sysMap)
	}

	// Empty-prompt high-signal gate skips successful ls/clear, allows failures.
	zero, one := 0, 1
	if shouldTriggerEmptyAI("ls -la", &zero, false) {
		t.Fatal("ls with exit 0 should not trigger empty-prompt AI")
	}
	if !shouldTriggerEmptyAI("ls -la", &one, false) {
		t.Fatal("failed command should trigger empty-prompt AI")
	}
	if !shouldTriggerEmptyAI("git commit -m 'x'", &zero, false) {
		t.Fatal("git commit should trigger empty-prompt AI")
	}
}

func TestComposerVisibilitySubmitAndPureVimUI(t *testing.T) {
	a := testApp(t)
	a.set.ModernInput = true
	a.set.ModernInputVim = true
	// Pane "b" is zsh; make it focused and at OSC 133;B prompt input.
	a.st.Sessions[0].Focus = "b"
	a.st.Sessions[0].Panes[1].PromptPhase = proto.PromptInput
	a.st.Sessions[0].Panes[1].Dir = t.TempDir()

	conn := newCaptureConn()
	term, err := terminal.New(terminal.Options{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { term.Close() })
	a.terms["b"] = &termEntry{term: term}

	tt := ui.NewTester(a.view, 1100, 720)

	// Visible on zsh PromptInput, hidden on fish pane "a".
	if !a.composerVisible(&a.st.Sessions[0].Panes[1]) {
		t.Fatal("expected composer visible on zsh PromptInput")
	}
	if a.composerVisible(&a.st.Sessions[0].Panes[0]) {
		t.Fatal("expected composer hidden on fish pane")
	}

	// Build frame so composer mounts and takes focus.
	tt.Frame()
	if _, ok := tt.Find("❯"); !ok {
		t.Fatal("expected Insert-mode prompt glyph ❯")
	}
	tt.Type("echo hi")
	tt.Frame()
	st := a.composerPane("b")
	if st.draft != "echo hi" {
		t.Fatalf("draft = %q, want %q", st.draft, "echo hi")
	}

	// Esc enters Pure Vim Normal mode (left-pointing prompt arrow ❮, block caret).
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !st.vim.normal {
		t.Fatal("expected Vim Normal mode after Esc")
	}
	if _, ok := tt.Find("❮"); !ok {
		t.Fatal("expected Normal-mode prompt glyph ❮")
	}

	// Clicking inside the input area while in Vim Normal mode must preserve a
	// 1-char block caret selection instead of collapsing to zero width.
	edR, ok := tt.Find("Modern Input")
	if !ok {
		t.Fatal("Modern Input not found")
	}
	tt.ClickAt(edR.X+12, edR.Y+edR.H/2)
	tt.Frame()
	if !st.vim.normal {
		t.Fatal("clicking input in Normal mode should stay in Normal mode")
	}
	if st.selEnd != st.selStart+1 {
		t.Fatalf("expected 1-char block caret after clicking in Normal mode, got selection [%d..%d)", st.selStart, st.selEnd)
	}

	// Normal mode 'x' via InputKeyDown (as real macOS sends while ReadOnly=true)
	// deletes character under caret without leaking 'x' into text.
	st.wantCaret = len([]rune(st.draft)) - 1
	tt.Frame()
	tt.Key(0, ui.KeyX)
	tt.Frame()
	if st.draft != "echo h" {
		t.Fatalf("after Vim KeyX: draft = %q, want %q", st.draft, "echo h")
	}

	// 'i' via InputKeyDown returns from Normal mode back to Insert mode.
	tt.Key(0, ui.KeyI)
	tt.Frame()
	if st.vim.normal {
		t.Fatal("expected Vim KeyI to return to Insert mode")
	}
	if _, ok := tt.Find("❯"); !ok {
		t.Fatal("expected Insert-mode prompt glyph ❯ after KeyI")
	}

	// Esc back to Normal, then 'a' via InputKeyDown returns to Insert mode after caret.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !st.vim.normal {
		t.Fatal("expected Normal mode after second Esc")
	}
	tt.Key(0, ui.KeyA)
	tt.Frame()
	if st.vim.normal {
		t.Fatal("expected Vim KeyA to return to Insert mode")
	}
	tt.Type("i")
	tt.Frame()
	if st.draft != "echo hi" {
		t.Fatalf("after KeyA + 'i': draft = %q, want %q", st.draft, "echo hi")
	}

	// Esc back to Normal, delete 'i' with KeyX, then Enter submits ONCE from Normal mode.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	tt.Key(0, ui.KeyX)
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if st.draft != "" || st.vim.normal {
		t.Fatalf("after Enter: draft=%q vimNormal=%v", st.draft, st.vim.normal)
	}
	if got := strings.Count(conn.String(), "echo h"); got != 1 {
		t.Fatalf("terminal should receive submitted command exactly once, got %d in %q", got, conn.String())
	}

	// Running a foreground program or NoEcho hides the composer cleanly.
	a.st.Sessions[0].Panes[1].Process = "claude"
	tt.Frame()
	if a.composerVisible(&a.st.Sessions[0].Panes[1]) {
		t.Fatal("composer should hide while claude is running")
	}
	a.st.Sessions[0].Panes[1].Process = ""
	a.st.Sessions[0].Panes[1].NoEcho = true
	tt.Frame()
	if a.composerVisible(&a.st.Sessions[0].Panes[1]) {
		t.Fatal("composer should hide when NoEcho is true")
	}
	a.st.Sessions[0].Panes[1].NoEcho = false
	tt.Frame()
	if !a.composerVisible(&a.st.Sessions[0].Panes[1]) {
		t.Fatal("composer should return when prompt is idle again")
	}
}

func TestAICommandSearchOptionsAndNLGhost(t *testing.T) {
	opts := parseAICommandSearchOptions(`{"options":[
		{"cmd":"lsof -i :8080","desc":"查看 8080 端口占用"},
		{"cmd":"ss -ltnp","desc":"列出所有监听端口"}
	]}`)
	if len(opts) != 2 || opts[0].Cmd != "lsof -i :8080" || opts[1].Desc != "列出所有监听端口" {
		t.Fatalf("unexpected options: %+v", opts)
	}

	// NL ghost completion validates prefix and confidence.
	if got, ok := parseAISuggestionMode(`{"cmd":"找出当前目录大于 50MB 的文件","confidence":0.88}`, "找出当前", true); !ok || got != "找出当前目录大于 50MB 的文件" {
		t.Fatalf("NL ghost failed: ok=%v got=%q", ok, got)
	}
	if _, ok := parseAISuggestionMode(`{"cmd":"找出当前目录大于 50MB 的文件","confidence":0.50}`, "找出当前", true); ok {
		t.Fatal("low-confidence NL ghost should be suppressed")
	}
	if !meetsAIPrefixMin("找出", true) {
		t.Fatal("2 CJK runes should satisfy NL prefix minimum")
	}
	if got := acceptGhostWord("git ", "git commit -m fix"); got != "git commit " {
		t.Fatalf("acceptGhostWord = %q, want %q", got, "git commit ")
	}
}

func TestComposerEscClearsGhostAndHashMultiOptionsUI(t *testing.T) {
	a := testApp(t)
	a.set.ModernInput = true
	a.set.ModernInputVim = true
	a.set.ModernInputAI = true
	a.st.Sessions[0].Focus = "b"
	a.st.Sessions[0].Panes[1].PromptPhase = proto.PromptInput

	conn := newCaptureConn()
	term, err := terminal.New(terminal.Options{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { term.Close() })
	a.terms["b"] = &termEntry{term: term}

	// Seed local history for deterministic ghost text.
	a.comp.hist = composerHistory{loaded: true, entries: []string{"git checkout saafo/modern-input"}}

	tt := ui.NewTester(a.view, 1100, 720)
	tt.Frame()

	// 1. Shell ghost text: first Esc clears ghost text without entering Vim Normal.
	tt.Type("git ch")
	tt.Frame()
	st := a.composerPane("b")
	if g := a.activeGhost(st); g != "git checkout saafo/modern-input" {
		t.Fatalf("activeGhost = %q, want git checkout saafo/modern-input", g)
	}
	if !tt.HasText("→") {
		t.Fatal("expected → kbd hint while ghost text is active")
	}

	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if g := a.activeGhost(st); g != "" {
		t.Fatalf("first Esc should clear ghost text, got %q", g)
	}
	if st.vim.normal {
		t.Fatal("first Esc clearing ghost text should not enter Vim Normal mode")
	}

	// Second Esc (now with no ghost text) enters Vim Normal mode.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !st.vim.normal {
		t.Fatal("second Esc should enter Vim Normal mode")
	}

	// Reset to empty shell prompt, then enter # Command Search mode.
	st.vim.enterInsert()
	st.draft = ""
	st.prevDraft = ""
	st.ghost.resetDismiss()
	tt.Frame()

	tt.Type("#")
	tt.Frame()
	if !st.nl.mode || !tt.HasText("#") {
		t.Fatalf("expected # mode active, nl.mode=%v", st.nl.mode)
	}

	// NL ghost text inside # mode: first Esc clears NL ghost, stays in # mode.
	tt.Type("查看端口")
	tt.Frame()
	st.ghost.text = "查看端口 8080 被哪个进程占用"
	tt.Frame()
	if g := a.activeGhost(st); g != "查看端口 8080 被哪个进程占用" {
		t.Fatalf("NL activeGhost = %q", g)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if g := a.activeGhost(st); g != "" {
		t.Fatalf("Esc in # mode should clear NL ghost, got %q", g)
	}
	if !st.nl.mode {
		t.Fatal("first Esc clearing NL ghost should stay in # mode")
	}

	// Simulate multi-option Command Search results: Down + Enter selects 2nd option
	// and fills it into the shell draft without executing it.
	st.nl.opts = []aiCommandOption{
		{Cmd: "lsof -i :8080", Desc: "查看 8080 端口"},
		{Cmd: "netstat -anv | grep 8080", Desc: "netstat 过滤"},
	}
	st.nl.optsOpen = true
	st.nl.optsIdx = 0
	tt.Frame()

	tt.Key(0, ui.KeyDown)
	tt.Frame()
	if st.nl.optsIdx != 1 {
		t.Fatalf("nl.optsIdx = %d, want 1", st.nl.optsIdx)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if st.nl.mode || st.nl.optsOpen {
		t.Fatalf("picking option should exit # mode and close popup: nl=%v open=%v", st.nl.mode, st.nl.optsOpen)
	}
	if st.draft != "netstat -anv | grep 8080" {
		t.Fatalf("draft = %q, want picked command", st.draft)
	}
	if conn.String() != "" {
		t.Fatalf("picking # option must not auto-execute command, terminal got %q", conn.String())
	}
}

func inkYBounds(img *image.RGBA, r ui.Rect) (minY, maxY int, ok bool) {
	b := img.Bounds()
	x0 := max(int(math.Floor(float64(r.X))), b.Min.X)
	y0 := max(int(math.Floor(float64(r.Y))), b.Min.Y)
	x1 := min(int(math.Ceil(float64(r.X+r.W))), b.Max.X)
	y1 := min(int(math.Ceil(float64(r.Y+r.H))), b.Max.Y)
	if x0 >= x1 || y0 >= y1 {
		return 0, 0, false
	}
	// Sample background from top-left pixel of the rect (or just outside left).
	bg := img.RGBAAt(x0, y0)
	minY, maxY = y1, y0-1
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			c := img.RGBAAt(x, y)
			dr := int(c.R) - int(bg.R)
			dg := int(c.G) - int(bg.G)
			db := int(c.B) - int(bg.B)
			if dr < 0 {
				dr = -dr
			}
			if dg < 0 {
				dg = -dg
			}
			if db < 0 {
				db = -db
			}
			if dr+dg+db > 36 {
				if y < minY {
					minY = y
				}
				if y > maxY {
					maxY = y
				}
				ok = true
			}
		}
	}
	return minY, maxY, ok
}

func TestComposerVerticalAlignment(t *testing.T) {
	cases := []struct {
		name   string
		nlMode bool
		vimNor bool
		draft  string
		ghost  string
		glyph  string
	}{
		{"shell-ascii", false, false, "git status", "git status --short", "❯"},
		{"vim-normal", false, true, "git status", "", "❮"},
		{"hash-cjk", true, false, "查看端口 8080", "查看端口 8080 占用", "#"},
		{"hash-ascii", true, false, "find large files", "", "#"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := testApp(t)
			a.set.ModernInput = true
			a.set.ModernInputVim = true
			a.set.ModernInputAI = true
			a.st.Sessions[0].Focus = "b"
			a.st.Sessions[0].Panes[1].PromptPhase = proto.PromptInput

			conn := newCaptureConn()
			term, err := terminal.New(terminal.Options{Conn: conn})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { term.Close() })
			a.terms["b"] = &termEntry{term: term}

			tt := ui.NewTester(a.view, 900, 320)
			tt.Frame()
			st := a.composerPane("b")
			st.nl.mode = tc.nlMode
			st.vim.normal = tc.vimNor
			st.draft = tc.draft
			st.prevDraft = tc.draft
			st.wantCaret = utf8.RuneCountInString(tc.draft)
			st.ghost.text = tc.ghost
			st.wantFocus = false
			tt.Frame()
			tt.Frame()

			glyphR, okG := tt.Find(tc.glyph)
			edR, okE := tt.Find("Modern Input")
			if !okG || !okE {
				t.Fatalf("missing bounds: glyph(%q)=%v ed=%v", tc.glyph, okG, okE)
			}
			img := tt.Image()
			gMin, gMax, gOk := inkYBounds(img, glyphR)
			// Only inspect the first 120px of edR (text region, avoiding caret/far right).
			textProbe := ui.Rect{X: edR.X + 2, Y: edR.Y, W: min(edR.W-4, 120), H: edR.H}
			eMin, eMax, eOk := inkYBounds(img, textProbe)
			gMid := float64(gMin+gMax) / 2
			eMid := float64(eMin+eMax) / 2
			t.Logf("box glyph=%v ed=%v | ink glyph=[%d..%d] mid=%.1f (ok=%v) | ink text=[%d..%d] mid=%.1f (ok=%v) | diff=%.1f",
				glyphR, edR, gMin, gMax, gMid, gOk, eMin, eMax, eMid, eOk, gMid-eMid)

			if dir := os.Getenv("DUMP_ALIGN_PNG"); dir != "" {
				crop := image.Rect(int(glyphR.X)-20, int(edR.Y)-16, int(glyphR.X)+420, int(edR.Y+edR.H)+16).Intersect(img.Bounds())
				sub := img.SubImage(crop)
				f, err := os.Create(filepath.Join(dir, "align-"+tc.name+".png"))
				if err == nil {
					_ = png.Encode(f, sub)
					_ = f.Close()
				}
			}

			if !gOk || !eOk {
				t.Fatalf("failed to detect ink: glyph=%v text=%v", gOk, eOk)
			}
			if math.Abs(gMid-eMid) > 2.0 {
				t.Errorf("vertical ink mismatch: glyph mid=%.1f [%d..%d] vs text mid=%.1f [%d..%d] (diff=%.1fpx)",
					gMid, gMin, gMax, eMid, eMin, eMax, gMid-eMid)
			}
		})
	}
}

func TestAISuggestionOpenAIResponsesFormat(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	var callCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		if callCount == 1 {
			// Standard top-level output_text field.
			_, _ = io.WriteString(w, `{"output_text":"{\"cmd\":\"git status -sb\",\"confidence\":0.91}"}`)
			return
		}
		// Nested output[].content[].text shape.
		_, _ = io.WriteString(w, `{"output":[{"type":"message","content":[{"type":"output_text","text":"{\"cmd\":\"go test ./...\",\"confidence\":0.89}"}]}]}`)
	}))
	defer srv.Close()

	cfg := aiSuggestConfig{
		Endpoint:  srv.URL,
		APIKey:    "sk-test",
		Model:     "gpt-5.4-nano",
		Format:    "openai-responses",
		Reasoning: "low",
	}
	sctx := aiSuggestContext{PaneID: "p1", Dir: "/tmp", Prefix: "git "}
	cmd, err := fetchAISuggestion(context.Background(), cfg, sctx)
	if err != nil {
		t.Fatalf("fetchAISuggestion(responses #1): %v", err)
	}
	if gotPath != "/v1/responses" {
		t.Fatalf("path = %q, want /v1/responses", gotPath)
	}
	if cmd != "git status -sb" {
		t.Fatalf("cmd = %q, want git status -sb", cmd)
	}
	if _, ok := gotBody["instructions"]; !ok {
		t.Fatalf("expected instructions field in responses payload: %+v", gotBody)
	}
	if _, ok := gotBody["input"]; !ok {
		t.Fatalf("expected input field in responses payload: %+v", gotBody)
	}
	if store, ok := gotBody["store"].(bool); !ok || store {
		t.Fatalf("expected store=false, got %v", gotBody["store"])
	}
	if _, hasKey := gotBody["prompt_cache_key"]; hasKey {
		t.Fatalf("prompt_cache_key must not be sent to non-OpenAI local proxy: %+v", gotBody)
	}
	reasoning, _ := gotBody["reasoning"].(map[string]any)
	if reasoning["effort"] != "low" {
		t.Fatalf("reasoning = %+v, want effort=low", gotBody["reasoning"])
	}

	sctx2 := aiSuggestContext{PaneID: "p1", Dir: "/tmp", Prefix: "go "}
	cmd2, err := fetchAISuggestion(context.Background(), cfg, sctx2)
	if err != nil {
		t.Fatalf("fetchAISuggestion(responses #2): %v", err)
	}
	if cmd2 != "go test ./..." {
		t.Fatalf("cmd2 = %q, want go test ./...", cmd2)
	}
}

func TestTerminalFocusedFirstKeyForwardsToComposer(t *testing.T) {
	a := testApp(t)
	a.set.ModernInput = true
	a.st.Sessions[0].Focus = "b"
	a.st.Sessions[0].Panes[1].PromptPhase = proto.PromptInput

	conn := newCaptureConn()
	term, err := terminal.New(terminal.Options{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { term.Close() })
	a.terms["b"] = &termEntry{term: term}

	tt := ui.NewTester(a.view, 1100, 720)
	tt.Frame()

	// Pressing mouse-down on the terminal above must NEVER transfer focus to
	// Terminal (not even for a single frame while the button is held down).
	edR, ok := tt.Find("Modern Input")
	if !ok {
		t.Fatal("Modern Input not found")
	}
	tt.Press(edR.X+40, edR.Y-120)
	if !tt.Focused("Modern Input") {
		t.Fatal("pointer-down on terminal must not steal focus from Modern Input")
	}
	tt.ClickAt(edR.X+40, edR.Y-120)
	tt.Frame()
	if !tt.Focused("Modern Input") {
		t.Fatal("clicking terminal while Modern Input is open must keep focus in Modern Input")
	}

	// Typing immediately after clicking the terminal lands cleanly in Modern Input
	// without leaking a single byte into the raw terminal.
	tt.Key(0, ui.KeyL)
	tt.Type("l")
	tt.Frame()
	tt.Type("s")
	tt.Frame()

	st := a.composerPane("b")
	if st.draft != "ls" {
		t.Fatalf("draft = %q, want %q (first character from focused terminal must not be lost)", st.draft, "ls")
	}
	if conn.String() != "" {
		t.Fatalf("raw terminal must stay locked while composer is open, got %q", conn.String())
	}
}

func TestLocalCompleteNonPrefixMatching(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{
		"alpha-middle-omega",
		"middle-start",
		"my_middle_dir",
		"myMiddleCase",
		"xmiddlez",
		"my awesome dir",
	} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	res := localComplete(dir, "cd middle", len("cd middle"), nil)
	if len(res.Items) != 5 {
		t.Fatalf("expected 5 matching dirs, got %d: %+v", len(res.Items), res.Items)
	}
	// Tier 0 (exact prefix) must rank first.
	if res.Items[0].Display != "middle-start/" {
		t.Fatalf("first item = %q, want middle-start/", res.Items[0].Display)
	}
	// Tier 2 (mid-word substring) must rank after all Tier 1 (word-boundary) matches.
	if res.Items[4].Display != "xmiddlez/" {
		t.Fatalf("last item = %q, want xmiddlez/ (got %+v)", res.Items[4].Display, res.Items)
	}
	seenBoundary := map[string]bool{}
	for _, it := range res.Items[1:4] {
		seenBoundary[it.Display] = true
	}
	for _, want := range []string{"alpha-middle-omega/", "my_middle_dir/", "myMiddleCase/"} {
		if !seenBoundary[want] {
			t.Errorf("expected %q in word-boundary tier, got %+v", want, res.Items)
		}
	}

	// Space-separated 3-word directory: matches middle word and escapes spaces on insert.
	resSpace := localComplete(dir, "cd awesome", len("cd awesome"), nil)
	if len(resSpace.Items) != 1 || resSpace.Items[0].Display != "my awesome dir/" || resSpace.Items[0].Value != `my\ awesome\ dir/` {
		t.Fatalf("unexpected space-dir completion: %+v", resSpace.Items)
	}

	// Command / history non-prefix matching.
	hist := &composerHistory{loaded: true, entries: []string{"docker-compose up", "my-custom-tool --help"}}
	resCmd := localComplete(dir, "compose", len("compose"), hist)
	found := false
	for _, it := range resCmd.Items {
		if it.Value == "docker-compose" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected docker-compose when querying 'compose', got %+v", resCmd.Items)
	}

	// Zsh AUTO_CD: typing a directory name directly at command position (without "cd ").
	if err := os.Mkdir(filepath.Join(dir, "Downloads"), 0o755); err != nil {
		t.Fatal(err)
	}
	resAutoCD := localComplete(dir, "download", len("download"), nil)
	if len(resAutoCD.Items) == 0 || resAutoCD.Items[0].Display != "Downloads/" || resAutoCD.Items[0].Kind != "dir" {
		t.Fatalf("expected Downloads/ first for auto_cd command-position query 'download', got %+v", resAutoCD.Items)
	}
}

func TestComposerInsertHashBeforeExistingText(t *testing.T) {
	a := testApp(t)
	a.set.ModernInput = true
	a.set.ModernInputAI = true
	a.st.Sessions[0].Focus = "b"
	a.st.Sessions[0].Panes[1].PromptPhase = proto.PromptInput

	conn := newCaptureConn()
	term, err := terminal.New(terminal.Options{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { term.Close() })
	a.terms["b"] = &termEntry{term: term}

	tt := ui.NewTester(a.view, 1100, 720)
	tt.Frame()

	// Type natural language first, then move caret to start and insert '#'.
	tt.Type("查看端口 8080")
	tt.Frame()
	st := a.composerPane("b")
	if st.nl.mode {
		t.Fatal("should not be in # mode before inserting #")
	}

	st.wantCaret = 0
	tt.Frame()
	tt.Type("#")
	tt.Frame()

	if !st.nl.mode {
		t.Fatal("inserting # at start of existing text should enter # mode")
	}
	if st.draft != "查看端口 8080" {
		t.Fatalf("draft = %q, want existing content preserved", st.draft)
	}

	// Pressing Backspace at index 0 exits # mode while keeping the text.
	tt.Key(0, ui.KeyBackspace)
	tt.Frame()
	if st.nl.mode {
		t.Fatal("Backspace at index 0 in # mode should exit # mode")
	}
	if st.draft != "查看端口 8080" {
		t.Fatalf("draft after Backspace at 0 = %q, want text preserved", st.draft)
	}

	// Inserting "#!" (shebang) must NOT enter # mode.
	st.draft = ""
	st.prevDraft = ""
	tt.Frame()
	tt.Type("#!/bin/zsh")
	tt.Frame()
	if st.nl.mode {
		t.Fatal("shebang #!/bin/zsh must not enter # mode")
	}
}

func TestComposerCompletionSurvivesTypoAndNoFlicker(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"Downloads", "alpha-middle-omega"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	a := testApp(t)
	a.set.ModernInput = true
	a.st.Sessions[0].Focus = "b"
	a.st.Sessions[0].Panes[1].PromptPhase = proto.PromptInput
	a.st.Sessions[0].Panes[1].Dir = dir

	conn := newCaptureConn()
	term, err := terminal.New(terminal.Options{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { term.Close() })
	a.terms["b"] = &termEntry{term: term}

	tt := ui.NewTester(a.view, 1100, 720)
	tt.Frame()

	// Type "cd " and press Tab -> completion popover opens.
	tt.Type("cd ")
	tt.Frame()
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	st := a.composerPane("b")
	if !st.comp.open || !st.comp.active || len(st.comp.items) != 2 {
		t.Fatalf("expected open completion with 2 dirs, open=%v active=%v items=%+v", st.comp.open, st.comp.active, st.comp.items)
	}

	// Simulate zsh pool populated for "cd ", then type a typo "dowz" -> hides popover
	// while keeping active=true so Backspace immediately brings Downloads/ back.
	st.comp.pool = append([]proto.CompletionItem(nil), st.comp.items...)
	st.comp.poolFromZsh = true

	tt.Type("dow")
	tt.Frame()
	if !st.comp.open || len(st.comp.items) != 1 || st.comp.items[0].Display != "Downloads/" {
		t.Fatalf("expected Downloads/ without flicker, open=%v items=%+v", st.comp.open, st.comp.items)
	}

	tt.Type("z")
	tt.Frame()
	if st.comp.open {
		t.Fatalf("expected popover to hide on 0-match typo, items=%+v", st.comp.items)
	}
	if !st.comp.active {
		t.Fatal("completion session must stay active after temporary typo")
	}

	// Backspace removes 'z' -> Downloads/ must immediately reappear.
	tt.Key(0, ui.KeyBackspace)
	tt.Frame()
	if !st.comp.open || len(st.comp.items) != 1 || st.comp.items[0].Display != "Downloads/" {
		t.Fatalf("expected popover to reappear after Backspace, open=%v items=%+v", st.comp.open, st.comp.items)
	}

	// Explicit Esc terminates the session; typing afterward must not reopen.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if st.comp.active || st.comp.open {
		t.Fatalf("Esc must close completion session: active=%v open=%v", st.comp.active, st.comp.open)
	}
	tt.Key(0, ui.KeyBackspace)
	tt.Frame()
	if st.comp.open {
		t.Fatal("completion must stay closed after explicit Esc")
	}
}

func TestTerminalProtocolReplyAndPasteDedup(t *testing.T) {
	// User input, #, CJK, and bracketed pastes must all be blocked by the lock.
	for _, blocked := range [][]byte{
		[]byte("#"),
		[]byte("ls -la"),
		[]byte("查看端口"),
		[]byte("\x1b[200~pasted text\x1b[201~"),
		[]byte("\x1b[A"),
	} {
		if isTerminalProtocolReply(blocked) {
			t.Errorf("isTerminalProtocolReply(%q) = true, want false", blocked)
		}
	}
	// Terminal query replies must still pass through.
	for _, allowed := range [][]byte{
		[]byte("\x1b[I"),
		[]byte("\x1b[O"),
		[]byte("\x1b[?62;4c"),
		[]byte("\x1b[12;1R"),
		[]byte("\x1b]10;rgb:ffff/ffff/ffff\x1b\\"),
	} {
		if !isTerminalProtocolReply(allowed) {
			t.Errorf("isTerminalProtocolReply(%q) = false, want true", allowed)
		}
	}

	// Right-click Paste on the locked terminal routes cleanly into Modern Input.
	a := testApp(t)
	a.set.ModernInput = true
	a.st.Sessions[0].Focus = "b"
	a.st.Sessions[0].Panes[1].PromptPhase = proto.PromptInput
	d := transfer.TextData("hello world")
	a.pasteToComposer("b", d)
	if got := a.composerPane("b").draft; got != "hello world" {
		t.Fatalf("pasteToComposer draft = %q, want %q", got, "hello world")
	}
}

func TestComposerCompletionPopoverFollowsCaret(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "Downloads"), 0o755); err != nil {
		t.Fatal(err)
	}

	a := testApp(t)
	a.set.ModernInput = true
	a.st.Sessions[0].Focus = "b"
	a.st.Sessions[0].Panes[1].PromptPhase = proto.PromptInput
	a.st.Sessions[0].Panes[1].Dir = dir

	conn := newCaptureConn()
	term, err := terminal.New(terminal.Options{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { term.Close() })
	a.terms["b"] = &termEntry{term: term}

	tt := ui.NewTester(a.view, 1400, 720)
	tt.Frame()

	// Popover near left when command prefix is short ("cd ").
	tt.Type("cd ")
	tt.Frame()
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	rShort, ok := tt.Find("Completion Popover")
	if !ok {
		t.Fatal("expected Completion Popover after Tab on 'cd '")
	}

	// Popover shifts right when cursor is further along the line.
	st := a.composerPane("b")
	st.comp.close()
	st.draft = "echo long-prefix-words && cd "
	st.prevDraft = st.draft
	st.wantCaret = len([]rune(st.draft))
	tt.Frame()
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	rLong, ok := tt.Find("Completion Popover")
	if !ok {
		t.Fatal("expected Completion Popover after Tab on longer line")
	}
	if rLong.X <= rShort.X+40 {
		t.Fatalf("expected popover to follow caret right: short.X=%.1f long.X=%.1f", rShort.X, rLong.X)
	}

	// Cmd+K (Clear Screen) must work while focus is in Modern Input (Insert & Vim Normal).
	term.Feed([]byte("line-one\r\nline-two\r\n"))
	tt.Frame()
	if !strings.Contains(term.Text(), "line-one") {
		t.Fatalf("expected terminal output before Cmd+K, got %q", term.Text())
	}
	tt.Key(ui.Cmd, ui.KeyK)
	tt.Frame()
	if strings.Contains(term.Text(), "line-one") {
		t.Fatalf("Cmd+K in Modern Input should clear terminal screen, still got %q", term.Text())
	}
}

func TestComposerAutoOpenCompletionAndGhostCoexist(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"Downloads", "Documents"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	a := testApp(t)
	a.set.ModernInput = true
	a.set.ModernInputVim = true
	a.st.Sessions[0].Focus = "b"
	a.st.Sessions[0].Panes[1].PromptPhase = proto.PromptInput
	a.st.Sessions[0].Panes[1].Dir = dir
	a.comp.hist = composerHistory{loaded: true, entries: []string{"cd Downloads && ls"}}

	conn := newCaptureConn()
	term, err := terminal.New(terminal.Options{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { term.Close() })
	a.terms["b"] = &termEntry{term: term}

	tt := ui.NewTester(a.view, 1100, 720)
	tt.Frame()

	// 1. Typing "cd Do" auto-opens completion popover WITHOUT pressing Tab AND
	//    keeps primary inline ghost text visible simultaneously.
	tt.Type("cd Do")
	tt.Frame()
	st := a.composerPane("b")
	if !st.comp.open || st.comp.manual {
		t.Fatalf("expected passive auto-opened completion popover, open=%v manual=%v items=%+v", st.comp.open, st.comp.manual, st.comp.items)
	}
	if g := a.activeGhost(st); g != "cd Downloads && ls" {
		t.Fatalf("inline ghost text should coexist with auto-opened popover, got %q", g)
	}

	// 2. Pressing Enter on a passively auto-opened popover executes the command
	//    directly instead of hijacking Enter into completion acceptance.
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if !strings.Contains(conn.String(), "cd Do") {
		t.Fatalf("Enter on passive auto-opened popover should submit command, terminal got %q", conn.String())
	}

	// 3. Typing "download" (AUTO_CD) auto-opens Downloads/ passively (index == -1);
	//    1st Tab highlights row 0 (Downloads/), and Enter accepts it.
	tt.Type("download")
	tt.Frame()
	if !st.comp.open || st.comp.index != -1 || len(st.comp.items) == 0 || st.comp.items[0].Display != "Downloads/" {
		t.Fatalf("expected passive auto-opened Downloads/ (index=-1), open=%v idx=%d items=%+v", st.comp.open, st.comp.index, st.comp.items)
	}
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if st.comp.index != 0 {
		t.Fatalf("1st Tab on passive popover should highlight row 0, got %d", st.comp.index)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if st.draft != "Downloads/" {
		t.Fatalf("Tab+Enter on auto-opened popover should accept Downloads/, got draft=%q", st.draft)
	}

	// 4. Typing "cd Do" then Tab (row 0) -> Tab (row 1) -> Enter accepts 2nd item.
	st.draft = ""
	st.prevDraft = ""
	tt.Frame()
	tt.Type("cd Do")
	tt.Frame()
	if len(st.comp.items) < 2 {
		t.Fatalf("expected 2 items for 'cd Do', got %+v", st.comp.items)
	}
	secondVal := st.comp.items[1].Value
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if st.comp.index != 1 {
		t.Fatalf("2nd Tab should cycle to next item (index 1), got %d", st.comp.index)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if st.draft != "cd "+secondVal {
		t.Fatalf("Tab+Tab+Enter should accept 2nd completion item: got %q, want %q", st.draft, "cd "+secondVal)
	}
}
