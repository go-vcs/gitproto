package packfile

import "runtime"

// testingMem reads the bytes allocated so far by the process.
type testingMem struct{ bytes uint64 }

func (m *testingMem) read() {
	var s runtime.MemStats
	runtime.ReadMemStats(&s)
	m.bytes = s.TotalAlloc
}
