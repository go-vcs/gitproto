package repo

import "testing"

// isImplicitBareRepo is git's is_implicit_bare_repo (setup.c) on slash paths.
func TestIsImplicitBareRepo(t *testing.T) {
	for _, c := range []struct {
		p    string
		want bool
	}{
		{".git", true},
		{"/a/.git", true},
		{"/a/b.git", false},
		{"/a/x.git", false},
		{"/a/.gitx", false},
		{"/a/.git/worktrees/wt", true},
		{"/a/.git/modules/x", true},
		{"/a/.git/modules/x/modules/y", true},
		{"/a/.git/refs", false},
		{"/a/.git/worktreesx/wt", false},
		{"/a/xgit/worktrees/wt", false},
		{"/a/b/worktrees/wt", false},
		{"/.git/modules/x", true},
		{"/", false},
		{"", false},
	} {
		if got := isImplicitBareRepo(c.p); got != c.want {
			t.Errorf("isImplicitBareRepo(%q) = %v, want %v", c.p, got, c.want)
		}
	}
}

// The Discover budget default never sits below what Open accepts for one
// candidate (config plus config.worktree, each up to MaxConfigBytes).
func TestDiscoverBudgetDefaultFollowsMaxConfigBytes(t *testing.T) {
	for _, c := range []struct{ cfg, want int64 }{
		{0, 8 << 20},
		{1 << 20, 8 << 20},
		{4 << 20, 8 << 20},
		{(4 << 20) + 1, (8 << 20) + 2},
		{16 << 20, 32 << 20},
		{1<<63 - 1, 1<<63 - 1},
	} {
		if got := (Limits{MaxConfigBytes: c.cfg}).withDefaults().MaxDiscoverConfigBytes; got != c.want {
			t.Errorf("MaxConfigBytes %d: budget %d, want %d", c.cfg, got, c.want)
		}
	}
	if got := (Limits{MaxConfigBytes: 16 << 20, MaxDiscoverConfigBytes: 5}).withDefaults().MaxDiscoverConfigBytes; got != 5 {
		t.Errorf("explicit budget overridden: %d", got)
	}
}
