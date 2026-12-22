package gitproto_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/internal/packwrite"
	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

// TestBenchNativePackStats logs what the native plan reuses and what it inflates
// again for every ref of GITPROTO_BENCH_REPO (needs GITPROTO_BENCH=1).
func TestBenchNativePackStats(t *testing.T) {
	if os.Getenv("GITPROTO_BENCH") != "1" || os.Getenv("GITPROTO_BENCH_REPO") == "" {
		t.Skip("set GITPROTO_BENCH=1 and GITPROTO_BENCH_REPO")
	}
	dir := os.Getenv("GITPROTO_BENCH_REPO")
	gitDir := strings.TrimSpace(gitIn(t, dir, "rev-parse", "--absolute-git-dir"))
	var want []packfile.ID
	for _, tip := range benchTips(t, dir) {
		id, err := packfile.ParseID(tip)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, id)
	}
	s, err := odb.Open(filepath.Join(gitDir, "objects"), odb.Limits{ReadCache: true})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := packwrite.NewPlan(context.Background(), s, packwrite.Request{
		Want: want, OfsDelta: true, Limits: packwrite.Limits{MinReuseRatio: -1}})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("BENCH stats before write: %+v", plan.Stats())
	if _, err := plan.Write(context.Background(), io.Discard); err != nil {
		t.Fatal(err)
	}
}
