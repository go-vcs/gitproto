//go:build !unix

// Package nonblock holds the one O_NONBLOCK flag every read of a file that
// may have been swapped for a FIFO opens with (see unix.go).
package nonblock

// Flag is zero where there is no O_NONBLOCK (wasip1, windows, plan9): FIFOs are
// a unix matter.
const Flag = 0
