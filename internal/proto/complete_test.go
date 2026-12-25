package proto

import "testing"

func TestTokenBounds(t *testing.T) {
	cases := []struct {
		line      string
		cursor    int
		wantStart int
		wantEnd   int
	}{
		{"cd Downloads", 12, 3, 12},
		{`cd my\ awesome\ dir`, 19, 3, 19},
		{`cd my\ awesome\ dir && ls`, 10, 3, 19},
		{"git status", 3, 0, 3},
		{"echo a|grep b", 11, 7, 11},
	}
	for _, tc := range cases {
		s, e := TokenBounds(tc.line, tc.cursor)
		if s != tc.wantStart || e != tc.wantEnd {
			t.Errorf("TokenBounds(%q, %d) = (%d, %d), want (%d, %d)", tc.line, tc.cursor, s, e, tc.wantStart, tc.wantEnd)
		}
	}
}

func TestCompletionMatchTier(t *testing.T) {
	cases := []struct {
		cand, q string
		want    int
	}{
		{"middle-start", "mid", 0},
		{"alpha-middle-omega", "mid", 1},
		{"my_middle_dir", "mid", 1},
		{"myMiddleCase", "mid", 1},
		{"xmiddlez", "mid", 2},
		{"fbar-bar", "bar", 1},
		{"unrelated", "mid", -1},
	}
	for _, tc := range cases {
		if got := CompletionMatchTier(tc.cand, tc.q); got != tc.want {
			t.Errorf("CompletionMatchTier(%q, %q) = %d, want %d", tc.cand, tc.q, got, tc.want)
		}
	}
}

func TestFilterCompletionItemsPathScoping(t *testing.T) {
	raw := []CompletionItem{
		{Value: "A/B/", Display: "A/B/", Kind: "dir"},
		{Value: "A/B/cargo/", Display: "A/B/cargo/", Kind: "dir"},
		{Value: "A/B/my-cargo/", Display: "A/B/my-cargo/", Kind: "dir"},
		{Value: "A/B/cargo/nested/", Display: "A/B/cargo/nested/", Kind: "dir"},
		{Value: "other/A/B/cargo/", Display: "other/A/B/cargo/", Kind: "dir"},
	}
	got := FilterCompletionItems(raw, "A/B/car", 40)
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
