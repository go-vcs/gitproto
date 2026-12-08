//go:build !unix

package repo

import "errors"

func mkfifo(string) error { return errors.New("no FIFO on this system") }
