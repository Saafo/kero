//go:build darwin || linux

package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kero/internal/proto"
)

func TestZshCompleterGitAndFiles(t *testing.T) {
	if _, err := exec.LookPath("zsh"); err != nil {
		t.Skip("zsh not installed")
	}
	z := newZshCompleter(t.TempDir())
	t.Cleanup(z.Close)

	// Before warm-up, Complete should return immediately without blocking.
	early := z.Complete(context.Background(), proto.CompleteParams{
		Dir:    ".",
		Line:   "git ",
		Cursor: 4,
	})
	if early.Ready {
		t.Log("worker was already ready on first call")
	}

	// Wait for background warm-up to finish.
	deadline := time.Now().Add(8 * time.Second)
	for !z.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("zshCompleter did not become ready in time")
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Query zsh completion for git subcommands.
	start := time.Now()
	res := z.Complete(context.Background(), proto.CompleteParams{
		Dir:    ".",
		Line:   "git che",
		Cursor: len("git che"),
	})
	elapsed := time.Since(start)
	if !res.Ready {
		t.Fatal("expected Ready=true after warm-up")
	}
	if res.ReplaceStart != 4 || res.ReplaceEnd != 7 {
		t.Fatalf("ReplaceStart=%d ReplaceEnd=%d, want 4..7", res.ReplaceStart, res.ReplaceEnd)
	}
	foundCheckout := false
	for _, it := range res.Items {
		if it.Value == "checkout" || strings.HasPrefix(it.Display, "checkout") {
			foundCheckout = true
			break
		}
	}
	if !foundCheckout {
		t.Fatalf("expected 'checkout' in git completions (elapsed %v), got %+v", elapsed, res.Items)
	}
	t.Logf("git completion returned %d items in %v", len(res.Items), elapsed)

	// Non-prefix middle-word directory completion via zsh worker.
	tmp := t.TempDir()
	for _, d := range []string{"middle-first", "alpha-middle-omega", "foo_middle_bar"} {
		if err := os.Mkdir(filepath.Join(tmp, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dirRes := z.Complete(context.Background(), proto.CompleteParams{
		Dir:    tmp,
		Line:   "cd middle",
		Cursor: len("cd middle"),
	})
	if !dirRes.Ready {
		t.Fatal("expected Ready=true for directory completion")
	}
	if len(dirRes.Items) < 3 {
		t.Fatalf("expected >= 3 non-prefix dir matches, got %+v", dirRes.Items)
	}
	if !strings.HasPrefix(dirRes.Items[0].Value, "middle-first") {
		t.Fatalf("exact prefix should rank first, got %+v", dirRes.Items)
	}
	foundMiddle := false
	for _, it := range dirRes.Items {
		if strings.Contains(it.Value, "alpha-middle-omega") {
			foundMiddle = true
			break
		}
	}
	if !foundMiddle {
		t.Fatalf("expected alpha-middle-omega in zsh non-prefix completions, got %+v", dirRes.Items)
	}

	// Nested path completion ("A/B/cat"): must show only direct children under
	// A/B/ with Display stripped of "A/B/" while keeping "A/B/" in Value.
	for _, sub := range []string{
		"A/B/cat-dir",
		"A/B/my-cat-dir",
		"A/B/dog-dir",
		"A/B/cat-dir/deep-cat",
	} {
		if err := os.MkdirAll(filepath.Join(tmp, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	subRes := z.Complete(context.Background(), proto.CompleteParams{
		Dir:    tmp,
		Line:   "cd A/B/cat",
		Cursor: len("cd A/B/cat"),
	})
	if !subRes.Ready {
		t.Fatal("expected Ready=true for nested path completion")
	}
	if len(subRes.Items) != 2 {
		t.Fatalf("expected 2 direct children under A/B/ matching 'cat', got %d: %+v", len(subRes.Items), subRes.Items)
	}
	if subRes.Items[0].Display != "cat-dir/" || subRes.Items[0].Value != "A/B/cat-dir/" {
		t.Fatalf("item[0] = %+v, want Display=cat-dir/ Value=A/B/cat-dir/", subRes.Items[0])
	}
	if subRes.Items[1].Display != "my-cat-dir/" || subRes.Items[1].Value != "A/B/my-cat-dir/" {
		t.Fatalf("item[1] = %+v, want Display=my-cat-dir/ Value=A/B/my-cat-dir/", subRes.Items[1])
	}

	// AUTO_CD: typing a directory name directly in command position (without "cd ").
	if err := os.Mkdir(filepath.Join(tmp, "Downloads"), 0o755); err != nil {
		t.Fatal(err)
	}
	autoRes := z.Complete(context.Background(), proto.CompleteParams{
		Dir:    tmp,
		Line:   "download",
		Cursor: len("download"),
	})
	if !autoRes.Ready {
		t.Fatal("expected Ready=true for auto_cd completion")
	}
	foundDownloads := false
	for _, it := range autoRes.Items {
		if it.Value == "Downloads/" && it.Kind == "dir" {
			foundDownloads = true
			break
		}
	}
	if !foundDownloads {
		t.Fatalf("expected Downloads/ (kind=dir) in auto_cd zsh completions, got %+v", autoRes.Items)
	}
}

func TestFilterZshPathCandidatesScopesToChildDir(t *testing.T) {
	raw := []proto.CompletionItem{
		{Value: "A/B/", Display: "A/B/", Kind: "dir"},
		{Value: "A/B/alpha/", Display: "A/B/alpha/", Kind: "dir"},
		{Value: "A/B/cargo/", Display: "A/B/cargo/", Kind: "dir"},
		{Value: "A/B/my-cargo/", Display: "A/B/my-cargo/", Kind: "dir"},
		{Value: "A/B/cargo/nested/", Display: "A/B/cargo/nested/", Kind: "dir"},
		{Value: "other/A/B/cargo/", Display: "other/A/B/cargo/", Kind: "dir"},
	}
	got := proto.FilterCompletionItems(raw, "A/B/car", 40)
	if len(got) != 2 {
		t.Fatalf("got %d items: %+v, want 2", len(got), got)
	}
	if got[0].Display != "cargo/" || got[0].Value != "A/B/cargo/" {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].Display != "my-cargo/" || got[1].Value != "A/B/my-cargo/" {
		t.Fatalf("got[1] = %+v", got[1])
	}
}
