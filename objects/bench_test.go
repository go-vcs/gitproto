package objects

import (
	"os"
	"testing"
)

// BenchmarkDecode decodes every commit, tree and tag of the repository named
// by GITPROTO_BENCH_REPO (the reference repository of BENCHMARK.md), the
// objects having been read once, untimed, by `git cat-file --batch`. It
// reports the cost per object and the bytes decoded per second; the
// comparison with git itself needs the object store (step 2 of
// go-vcs/gitproto#23), since git's side includes locating and inflating.
func BenchmarkDecode(b *testing.B) {
	dir := os.Getenv("GITPROTO_BENCH_REPO")
	if dir == "" {
		b.Skip("set GITPROTO_BENCH_REPO to a repository to benchmark against")
	}
	objs := readAll(b, dir)
	var total int64
	n := 0
	for _, o := range objs {
		if o.typ != "blob" {
			total += int64(len(o.data))
			n++
		}
	}
	b.SetBytes(total)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, o := range objs {
			var err error
			switch o.typ {
			case "commit":
				_, err = DecodeCommit(o.data)
			case "tree":
				_, err = DecodeTree(o.data)
			case "tag":
				_, err = DecodeTag(o.data)
			}
			if err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(n), "ns/object")
}
