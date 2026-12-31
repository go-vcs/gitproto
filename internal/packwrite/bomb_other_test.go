//go:build !linux || race

package packwrite

import "testing"

// limitAddressSpace does nothing here. Off Linux, RLIMIT_AS is not enforced
// (darwin ignores it). Under the race detector, ThreadSanitizer maps about
// 0.7 GiB more at start and more as the test runs, so a heavy bomb can reach
// the cap through the detector's own mappings.
// GOMEMLIMIT still applies, and the Linux lanes without -race enforce both.
func limitAddressSpace(t *testing.T) { t.Helper() }
