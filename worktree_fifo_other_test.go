//go:build !unix || aix || solaris

package gitproto_test

import "errors"

func mkfifo(string) error { return errors.New("no fifo on this platform") }
