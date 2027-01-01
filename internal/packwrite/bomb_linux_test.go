//go:build !race

package packwrite

import (
	"syscall"
	"testing"
)

// limitAddressSpace caps the child's virtual memory (ulimit -v) at 3 GiB: the
// Go runtime reserves address space, so the cap is generous, but a refusal that
// tried to allocate a declared gigabyte would hit it.
func limitAddressSpace(t *testing.T) {
	t.Helper()
	lim := syscall.Rlimit{Cur: 3 << 30, Max: 3 << 30}
	if err := syscall.Setrlimit(syscall.RLIMIT_AS, &lim); err != nil {
		t.Fatalf("setrlimit: %v", err)
	}
}
