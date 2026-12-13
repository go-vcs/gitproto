//go:build !unix

package gitproto

import "os"

// openNonblock is os.Open where there is no O_NONBLOCK; FIFOs are a unix matter.
func openNonblock(p string) (*os.File, error) { return os.Open(p) }
