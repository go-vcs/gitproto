//go:build unix

// Package nonblock holds the one O_NONBLOCK flag every read of a file that
// may have been swapped for a FIFO opens with: opening a FIFO for reading then
// returns at once instead of waiting for a writer, and the fstat that follows
// refuses it (POSIX open(): O_NONBLOCK on a FIFO opened O_RDONLY returns without
// delay).
package nonblock

import "syscall"

// Flag is O_NONBLOCK where it exists.
const Flag = syscall.O_NONBLOCK
