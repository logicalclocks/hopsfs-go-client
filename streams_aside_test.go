package hdfs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"path"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// datanodeConns sees every connection a client opens to a datanode.
type datanodeConns struct {
	mu   sync.Mutex
	all  []*seenConn
	open atomic.Int32
}

type seenConn struct {
	net.Conn
	once sync.Once
	of   *datanodeConns
	ends bool
	left int // how many bytes are still to be read, once ends is set
}

// end lets the connection end as when the datanode closes it: what its socket
// holds can still be read.
func (c *seenConn) end(held int) { c.ends, c.left = true, held }

func (c *seenConn) Read(b []byte) (int, error) {
	if !c.ends {
		return c.Conn.Read(b)
	}
	if c.left == 0 {
		return 0, io.EOF
	}
	if len(b) > c.left {
		b = b[:c.left]
	}
	n, err := c.Conn.Read(b)
	c.left -= n
	return n, err
}

func (c *seenConn) Close() error {
	c.once.Do(func() { c.of.open.Add(-1) })
	return c.Conn.Close()
}

func (d *datanodeConns) dialed() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.all)
}

func seeDatanodeConns(t *testing.T, c *Client) *datanodeConns {
	d, before := &datanodeConns{}, c.options.DatanodeDialFunc
	dial := before
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	c.options.DatanodeDialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		seen := &seenConn{Conn: conn, of: d}
		d.all = append(d.all, seen)
		d.open.Add(1)
		return seen, nil
	}
	t.Cleanup(func() { c.options.DatanodeDialFunc = before })
	return d
}

const piece = 64 * 1024

// sharedDir returns the client of all tests, and a folder that the test's end removes.
func sharedDir(t *testing.T) (*Client, string) {
	c, dir := getClient(t), fmt.Sprintf("/_test/streams-aside-%d", time.Now().UnixNano())
	require.NoError(t, c.MkdirAll(dir, 0755))
	t.Cleanup(func() { assert.NoError(t, c.RemoveAll(dir)) })
	return c, dir
}

func putFile(t *testing.T, c *Client, name string, content []byte) {
	w, err := c.Create(name)
	require.NoError(t, err)
	_, err = w.Write(content)
	require.NoError(t, err)
	require.NoError(t, w.Close())
}

// keepsAside returns a StreamsAside that closes no stream for its age, however
// slow the test runs.
func keepsAside(max int) *StreamsAside {
	s := NewStreamsAside(max)
	s.keep = time.Hour
	return s
}

// openWide opens a file of n places, 1 MiB from one another, with a client of
// its own that keeps streams in aside.
func openWide(t *testing.T, places int, aside *StreamsAside) (*Client, *FileReader, []byte, *datanodeConns) {
	shared, dir := sharedDir(t)
	content := make([]byte, places<<20)
	rand.New(rand.NewSource(time.Now().UnixNano())).Read(content) // no two files are the same
	putFile(t, shared, path.Join(dir, "wide"), content)
	options := shared.options
	options.StreamsAside = aside
	c, err := NewClient(options)
	require.NoError(t, err)
	t.Cleanup(func() {
		if !c.closed {
			c.Close()
		}
	})
	conns := seeDatanodeConns(t, c)
	f, err := c.Open(path.Join(dir, "wide"))
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	return c, f, content, conns
}

func readPiece(t *testing.T, f *FileReader, content []byte, at int) {
	b := make([]byte, piece)
	_, err := f.Seek(int64(at), io.SeekStart)
	require.NoError(t, err)
	_, err = io.ReadFull(f, b)
	require.NoError(t, err)
	require.Equal(t, content[at:at+piece], b, "the bytes at %d", at)
}

// readAround reads eight pieces at each of eight places, in turn. Between two
// pieces of a place it leaves out up to 28 KB, which a stream skips.
func readAround(t *testing.T, f *FileReader, content []byte) {
	for round := 0; round < 8; round++ {
		for place := 0; place < 8; place++ {
			readPiece(t, f, content, place<<20+round*(piece+place<<12))
		}
	}
}

func TestReadsAtSeveralPlacesKeepAStreamEach(t *testing.T) {
	_, f, content, conns := openWide(t, 9, keepsAside(8))
	readAround(t, f, content)
	assert.Equal(t, 16, conns.dialed(), "each place is dialed at the first visit and at the second")
}

func TestReadsAtSeveralPlacesDialWithoutStreamsAside(t *testing.T) {
	_, f, content, conns := openWide(t, 9, nil)
	readAround(t, f, content)
	assert.Equal(t, 64, conns.dialed(), "each read dials")
	assert.EqualValues(t, 1, conns.open.Load(), "only the one in use")
}

func TestReadsAtPlacesFarApartKeepNoStream(t *testing.T) {
	_, f, content, conns := openWide(t, 8, keepsAside(8))
	for _, at := range rand.New(rand.NewSource(2)).Perm(8 * 4) {
		readPiece(t, f, content, at*4*piece)
		assert.EqualValues(t, 1, conns.open.Load(), "only the one in use")
	}
}

// comeBack reads at each place twice, so that its stream is kept from then on.
func comeBack(t *testing.T, f *FileReader, content []byte, places int) {
	for round := 0; round < 2; round++ {
		for place := 0; place < places; place++ {
			readPiece(t, f, content, place<<20+round*piece)
		}
	}
}

func TestAStreamThatEndsAsideIsDialedAnew(t *testing.T) {
	for name, held := range map[string]int{"with nothing left to read": 0, "with bytes left in its socket": 3 * piece / 2} {
		t.Run(name, func(t *testing.T) {
			_, f, content, conns := openWide(t, 2, keepsAside(8))
			comeBack(t, f, content, 2)
			require.Equal(t, 4, conns.dialed())
			conns.all[2].end(held) // the stream that lies aside
			for at := 2 * piece; at < 6*piece; at += piece {
				readPiece(t, f, content, at)
			}
			assert.Equal(t, 5, conns.dialed())
			readPiece(t, f, content, 1<<20+2*piece)
			assert.Equal(t, 5, conns.dialed(), "the other stream went on")
		})
	}
}

func TestStreamsAsideAreFewAndEnd(t *testing.T) {
	aside := keepsAside(4)
	_, f, content, conns := openWide(t, 6, aside)
	comeBack(t, f, content, 6)
	assert.EqualValues(t, 5, conns.open.Load(), "those aside, and the one in use")

	require.NoError(t, f.Close())
	assert.Zero(t, conns.open.Load(), "the reader's end is theirs")
	assert.Nil(t, aside.timer)
	assert.Empty(t, aside.left)
}

func TestAStreamStaysAsideForAWhile(t *testing.T) {
	assert.Equal(t, 5*time.Second, NewStreamsAside(1).keep)
	aside := keepsAside(4)
	aside.keep = 2 * time.Second
	_, f, content, conns := openWide(t, 3, aside)
	comeBack(t, f, content, 3)
	assert.Eventually(t, func() bool { return conns.open.Load() == 1 }, time.Minute, 50*time.Millisecond, "only the one in use is left")
	aside.mu.Lock()
	defer aside.mu.Unlock()
	assert.Nil(t, aside.timer)
}

func TestClientsShareTheBoundOfTheirStreamsAside(t *testing.T) {
	aside := keepsAside(4)
	_, f, content, conns := openWide(t, 4, aside)
	_, otherF, otherContent, otherConns := openWide(t, 4, aside)
	comeBack(t, f, content, 4)
	comeBack(t, otherF, otherContent, 4)
	assert.EqualValues(t, 4+2, conns.open.Load()+otherConns.open.Load(), "those aside, and one in use for each reader")
}

func TestAClosedClientsStreamsEndAndNoOthers(t *testing.T) {
	aside := keepsAside(8)
	c, f, content, conns := openWide(t, 3, aside)
	_, otherF, otherContent, otherConns := openWide(t, 2, aside)
	comeBack(t, f, content, 3)
	comeBack(t, otherF, otherContent, 2)
	require.EqualValues(t, 3, conns.open.Load())
	require.EqualValues(t, 2, otherConns.open.Load())
	require.NoError(t, c.Close())
	assert.EqualValues(t, 1, conns.open.Load(), "the one in use")
	assert.EqualValues(t, 2, otherConns.open.Load(), "the other client's stay")
	comeBack(t, f, content, 3)
	assert.EqualValues(t, 1, conns.open.Load(), "a closed client keeps none aside")
}

func TestReadersAtOnceGetTheirOwnBytes(t *testing.T) {
	aside := keepsAside(6)
	var readers sync.WaitGroup
	for i := 0; i < 2; i++ {
		c, first, content, _ := openWide(t, 4, aside)
		// A client's first read fetches the server's defaults, with no lock (HOPSFS-426).
		readPiece(t, first, content, 0)
		for j := 0; j < 4; j++ {
			f, err := c.Open(first.name)
			require.NoError(t, err)
			readers.Add(1)
			go func(pick *rand.Rand) {
				defer readers.Done()
				defer f.Close()
				var at [4]int
				b := make([]byte, piece)
				for n := 0; n < 150; n++ {
					place := pick.Intn(len(at))
					from := place<<20 + at[place] + pick.Intn(2)*pick.Intn(piece)
					if _, err := f.Seek(int64(from), io.SeekStart); !assert.NoError(t, err) {
						return
					}
					got := b[:1+pick.Intn(piece)]
					if _, err := io.ReadFull(f, got); !assert.NoError(t, err) || !assert.True(t, bytes.Equal(content[from:from+len(got)], got), "the bytes at %d", from) {
						return
					}
					aside.mu.Lock()
					kept := len(aside.list)
					aside.mu.Unlock()
					if !assert.LessOrEqual(t, kept, 6) {
						return
					}
					if at[place] = from - place<<20 + len(got); at[place] > 1<<20-3*piece {
						at[place] = 0
					}
				}
			}(rand.New(rand.NewSource(int64(4*i + j))))
		}
	}
	readers.Wait()
	assert.Empty(t, aside.list, "every reader is closed")
}
