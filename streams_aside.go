package hdfs

import (
	"sync"
	"time"

	"github.com/colinmarc/hdfs/v2/internal/transfer"
)

const (
	// maxLeft is how many places are remembered whose streams were closed.
	maxLeft = 64
	// asideFor is how long a stream stays aside. A datanode holds a thread for
	// each of them, and a proxy on the way a connection.
	asideFor = 5 * time.Second
)

// StreamsAside holds block streams that readers left for another place of their
// file. A read that comes back to such a place goes on in the stream, where it
// would dial the datanode again otherwise. polars, for one, reads a Parquet file
// at up to twelve places in turn.
//
// The first time a reader leaves a place, only the place is noted and the stream
// is closed. A reader that comes back there does read at several places, and its
// new stream is kept when it leaves again. A reader at random places seldom comes
// back, so it keeps few: each fills a buffer that nobody reads.
//
// The clients that are given the same StreamsAside in their ClientOptions share
// it, and its bound. Closing one of them closes its own streams.
type StreamsAside struct {
	max   int
	keep  time.Duration // how long a stream stays aside
	mu    sync.Mutex
	list  []streamAside // the one put aside first comes first
	timer *time.Timer
	left  []placeLeft // the one left first comes first
}

type placeLeft struct {
	of     *FileReader
	offset int64
}

type streamAside struct {
	of     *FileReader
	stream *transfer.BlockReader
	offset int64 // the place in the file that the stream gives next
	since  time.Time
}

// NewStreamsAside returns a StreamsAside that holds at most max streams. When one
// more comes, the one put aside first is closed.
func NewStreamsAside(max int) *StreamsAside {
	return &StreamsAside{max: max, keep: asideFor}
}

// put keeps the stream of a place the reader came back to. It closes any other,
// and notes its place. A nil StreamsAside closes every stream.
func (s *StreamsAside) put(of *FileReader, stream *transfer.BlockReader, offset int64, cameBack bool) {
	if s == nil || s.max <= 0 {
		stream.Close()
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if of.client.closed || !stream.Unfinished() {
		stream.Close()
		return
	}
	if !cameBack {
		stream.Close()
		if len(s.left) == maxLeft {
			s.forget(0)
		}
		s.left = append(s.left, placeLeft{of, offset})
		return
	}
	if len(s.list) == s.max {
		s.remove(0).stream.Close()
	}
	s.list = append(s.list, streamAside{of, stream, offset, time.Now()})
	if s.timer == nil {
		s.timer = time.AfterFunc(s.keep, s.expire)
	}
}

// take gives back the stream of this reader that is nearest before offset, and
// its place, or nil when none can go on to offset.
func (s *StreamsAside) take(of *FileReader, offset int64) (*transfer.BlockReader, int64) {
	if s == nil {
		return nil, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	best := -1
	for i, a := range s.list {
		if a.of == of && a.stream.CanSkip(a.offset, offset) && (best < 0 || a.offset > s.list[best].offset) {
			best = i
		}
	}
	if best < 0 {
		return nil, 0
	}
	a := s.remove(best)
	return a.stream, a.offset
}

// cameBack reports whether the reader left a place a little before offset, and
// forgets that place.
func (s *StreamsAside) cameBack(of *FileReader, offset int64) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for i, l := range s.left {
		if l.of == of && transfer.InReach(l.offset, offset) {
			s.forget(i)
			return true
		}
	}
	return false
}

// drop closes the streams of one reader and forgets its places.
func (s *StreamsAside) drop(of *FileReader) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.end(func(f *FileReader) bool { return f == of })
}

// closeClient closes the streams of one client's readers. It takes no more of them.
func (s *StreamsAside) closeClient(c *Client) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c.closed = true
	s.end(func(f *FileReader) bool { return f.client == c })
}

// end closes the streams of the readers that ends names, and forgets their
// places. s.mu is held.
func (s *StreamsAside) end(ends func(*FileReader) bool) {
	for i := len(s.left) - 1; i >= 0; i-- {
		if ends(s.left[i].of) {
			s.forget(i)
		}
	}
	for i := len(s.list) - 1; i >= 0; i-- {
		if ends(s.list[i].of) {
			s.remove(i).stream.Close()
		}
	}
	s.setTimer()
}

func (s *StreamsAside) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.list) > 0 && time.Since(s.list[0].since) >= s.keep {
		s.remove(0).stream.Close()
	}
	s.setTimer()
}

// setTimer lets expire run when the oldest stream's time is up. s.mu is held.
func (s *StreamsAside) setTimer() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if len(s.list) > 0 {
		s.timer = time.AfterFunc(s.keep-time.Since(s.list[0].since), s.expire)
	}
}

// remove takes one stream out of the list. The slot that becomes free is
// cleared, so that the list keeps no reader in memory. s.mu is held.
func (s *StreamsAside) remove(i int) streamAside {
	a, last := s.list[i], len(s.list)-1
	copy(s.list[i:], s.list[i+1:])
	s.list[last] = streamAside{}
	s.list = s.list[:last]
	return a
}

// forget takes out one place, as remove does.
func (s *StreamsAside) forget(i int) {
	last := len(s.left) - 1
	copy(s.left[i:], s.left[i+1:])
	s.left[last] = placeLeft{}
	s.left = s.left[:last]
}
