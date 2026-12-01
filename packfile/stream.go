package packfile

import (
	"hash"
	"hash/crc32"
	"io"
)

// stream reads the pack, copying every byte it hands out into the pack file
// and the running checksum, and into the CRC of the current entry. It
// implements io.ByteReader, so compress/flate does not read ahead of the
// entry: the compressed length of an entry is exactly what was consumed.
type stream struct {
	src   io.Reader
	buf   [64 << 10]byte
	pos   int // next byte to hand out
	end   int // bytes in buf
	mark  int // buf[mark:pos] was handed out and not yet copied to the sinks
	read  int64
	limit int64

	out   io.Writer
	sum   hash.Hash
	crc   hash.Hash32
	crcOn bool
	err   error  // sticky sink error
	pend  []byte // bytes handed out and not yet written to out
	// charge, when set, accounts n bytes about to be written to out; a refusal
	// is the sticky error.
	charge func(n int64) error
}

func newStream(src io.Reader, out io.Writer, sum hash.Hash, limit int64) *stream {
	return &stream{src: src, out: out, sum: sum, crc: crc32.NewIEEE(), limit: limit}
}

// flush copies what was handed out to the sinks.
func (s *stream) flush() {
	if s.mark < s.pos {
		b := s.buf[s.mark:s.pos]
		if s.err == nil {
			// One write per 256 KiB, not one per entry: a pack of small
			// objects otherwise costs a system call per object.
			s.pend = append(s.pend, b...)
			if len(s.pend) >= 256<<10 {
				s.drain()
			}
		}
		s.sum.Write(b)
		if s.crcOn {
			s.crc.Write(b)
		}
	}
	s.mark = s.pos
}

// drain writes the pending bytes to the pack file. It must have run before
// anything reads the file back; readPack ends with it.
func (s *stream) drain() {
	if len(s.pend) > 0 && s.err == nil {
		// The bytes are charged to the quarantine BEFORE they are written: a
		// refusal leaves them unwritten, and the sticky error stops the read.
		if s.charge != nil {
			s.err = s.charge(int64(len(s.pend)))
		}
		if s.err == nil {
			_, s.err = s.out.Write(s.pend)
		}
	}
	s.pend = s.pend[:0]
}

func (s *stream) fill() error {
	s.flush()
	if s.err != nil {
		// The quarantine is full (ErrLimit) or a write to it failed (a full
		// disk): read no further, the rest of the pack could not be kept.
		return s.err
	}
	s.pos, s.end, s.mark = 0, 0, 0
	for tries := 0; tries < 100; tries++ {
		n, err := s.src.Read(s.buf[:])
		if n > 0 {
			s.end = n
			return nil
		}
		if err != nil {
			if err == io.EOF {
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
	return io.ErrNoProgress
}

func (s *stream) ReadByte() (byte, error) {
	if s.pos == s.end {
		if err := s.fill(); err != nil {
			return 0, err
		}
	}
	if s.read >= s.limit {
		return 0, limitErr("pack exceeds %d bytes", s.limit)
	}
	c := s.buf[s.pos]
	s.pos++
	s.read++
	return c, nil
}

func (s *stream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.pos == s.end {
		if err := s.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(p, s.buf[s.pos:s.end])
	if left := s.limit - s.read; int64(n) > left {
		if left <= 0 {
			return 0, limitErr("pack exceeds %d bytes", s.limit)
		}
		n = int(left)
	}
	s.pos += n
	s.read += int64(n)
	return n, nil
}

// beginEntry starts the CRC of one pack entry.
func (s *stream) beginEntry() {
	s.flush()
	s.crc.Reset()
	s.crcOn = true
}

// endEntry returns the CRC of the entry that began at beginEntry.
func (s *stream) endEntry() uint32 {
	s.flush()
	s.crcOn = false
	return s.crc.Sum32()
}
