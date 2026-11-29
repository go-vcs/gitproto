//go:build unix

package packfile

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"
)

// Round 4, item 3: a blocking *os.File has a SetReadDeadline that fails; the
// read is still ended at the deadline.
func TestBlockingFileHonoursTheTimeout(t *testing.T) {
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		t.Skip(err)
	}
	defer syscall.Close(fds[1])
	r := os.NewFile(uintptr(fds[0]), "blocking-pipe")
	if r.SetReadDeadline(time.Now().Add(time.Second)) == nil {
		t.Skip("this file takes a read deadline: not the blocking case")
	}
	pack := buildPack(pobj{typ: 3, data: []byte("r4 hello")})
	syscall.Write(fds[1], pack[:13])
	done := make(chan error, 1)
	go func() {
		_, err := Index(context.Background(), r, t.TempDir(), nil, Limits{Timeout: 300 * time.Millisecond})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a stalled blocking file is accepted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a blocking file is still read 5 s after a Timeout of 300 ms")
	}
}
