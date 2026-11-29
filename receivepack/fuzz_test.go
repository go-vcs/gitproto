package receivepack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/go-vcs/gitproto/pktline"
)

// writeCorpus commits a seed as a corpus file when GITPROTO_WRITE_CORPUS is
// set (regenerate with it, review the diff, commit). Names are content hashes,
// like the files `go test -fuzz` writes.
func writeCorpus(tb testing.TB, name string, data []byte) {
	if os.Getenv("GITPROTO_WRITE_CORPUS") == "" {
		return
	}
	sum := sha256.Sum256(data)
	dir := filepath.Join("testdata", "fuzz", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		tb.Fatal(err)
	}
	body := "go test fuzz v1\n[]byte(" + strconv.Quote(string(data)) + ")\n"
	if err := os.WriteFile(filepath.Join(dir, hex.EncodeToString(sum[:8])), []byte(body), 0o644); err != nil {
		tb.Fatal(err)
	}
}

// FuzzParse checks that Parse never panics, only ever returns io.EOF, a
// *ProtocolError or a transport error, and that what it accepts obeys the
// invariants a policy engine relies on. Seeds are committed under
// testdata/fuzz/FuzzParse.
func FuzzParse(f *testing.F) {
	seed := func(lines ...string) {
		var b bytes.Buffer
		w := pktline.NewWriter(&b)
		for _, l := range lines {
			if l == "<flush>" {
				w.Flush()
			} else {
				w.Data([]byte(l))
			}
		}
		f.Add(b.Bytes())
		writeCorpus(f, "FuzzParse", b.Bytes())
	}
	seed(ZeroID+" "+idA+" refs/heads/main\x00report-status-v2 side-band-64k atomic ofs-delta push-options agent=x\n", idA+" "+idB+" refs/tags/t", "<flush>", "o=1", "<flush>")
	seed(idA+" "+ZeroID+" refs/heads/gone\x00report-status\n", "<flush>")
	seed("shallow "+idA+"\n", "<flush>")
	seed("<flush>")
	f.Add([]byte{})
	f.Add([]byte("00zz"))
	f.Fuzz(func(t *testing.T, in []byte) {
		req, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxCommands: 64, MaxPushOptions: 16, MaxRequestBytes: 1 << 20})
		if err != nil {
			var pe *ProtocolError
			if err != io.EOF && !errors.As(err, &pe) {
				t.Fatalf("unexpected error type %T: %v", err, err)
			}
			return
		}
		seen := map[string]bool{}
		for _, c := range req.Commands {
			if !validID(c.Old) || !validID(c.New) || checkRefName(c.Ref, c.Delete()) != nil || seen[c.Ref] || (c.Create() && c.Delete()) {
				t.Fatalf("accepted bad command %+v", c)
			}
			seen[c.Ref] = true
		}
		if req.WantsPack {
			ok := false
			for _, c := range req.Commands {
				ok = ok || !c.Delete()
			}
			if !ok {
				t.Fatal("WantsPack with only deletes")
			}
		}
	})
}
