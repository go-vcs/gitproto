package packfile

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestCalibrateBudgetRatios measures what real packs cost, to justify the
// budget constants of types.go (autoTotalK, autoLiveK, autoDiskK and the
// floors). It runs only when GITPROTO_CALIBRATE names pack files, separated by
// the OS list separator; the measurements are in the pull request.
func TestCalibrateBudgetRatios(t *testing.T) {
	env := os.Getenv("GITPROTO_CALIBRATE")
	if env == "" {
		t.Skip("GITPROTO_CALIBRATE not set")
	}
	for _, path := range filepath.SplitList(env) {
		pack, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var bud *budget
		// Explicit, generous limits: the measurement must not be refused.
		lim := Limits{MaxTotalBytes: 1 << 40, MaxLiveBytes: 1 << 40, MaxQuarantineBytes: 1 << 40}
		res, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, lim, &testHooks{budget: func(b *budget) { bud = b }})
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		idx := bud.inflated
		werr := res.Walk(context.Background(), func(ID, Type, []byte) error { return nil })
		n := float64(len(pack))
		t.Logf("CALIBRATE %s: pack %d bytes, %d objects: Index inflated x%.2f, Walk +x%.2f (%v), peak live x%.3f of the pack",
			filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(path)))), len(pack), res.Objects,
			float64(idx)/n, float64(bud.inflated-idx)/n, werr, float64(bud.peakLive)/n)
	}
}
