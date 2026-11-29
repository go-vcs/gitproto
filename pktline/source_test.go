package pktline

import (
	"strings"
	"testing"
)

func TestReaderSourceIsTheReaderItWasGiven(t *testing.T) {
	src := strings.NewReader("0000")
	if NewReader(src).Source() != src {
		t.Fatal("Source is not the reader given to NewReader")
	}
}
