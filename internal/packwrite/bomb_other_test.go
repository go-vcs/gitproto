//go:build !linux || race

package packwrite

import "testing"

// limitAddressSpace does nothing here. Off Linux, RLIMIT_AS is not enforced
// (darwin ignores it). Under the race detector, ThreadSanitizer maps far more
// address space than the cap before the test starts, so the cap would refuse
// the detector's own next mapping, whatever the code under test allocates.
// GOMEMLIMIT still applies, and the Linux lanes without -race enforce both.
func limitAddressSpace(t *testing.T) { t.Helper() }
