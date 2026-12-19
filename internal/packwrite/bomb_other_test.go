//go:build !linux

package packwrite

import "testing"

// limitAddressSpace: RLIMIT_AS is not enforced on this platform (darwin
// ignores it); GOMEMLIMIT still applies, and Linux CI enforces both.
func limitAddressSpace(t *testing.T) { t.Helper() }
