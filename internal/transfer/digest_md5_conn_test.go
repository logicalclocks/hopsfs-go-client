package transfer

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	testKic = []byte("client signing k")
	testKis = []byte("server signing k")
	testKcc = []byte("client sealing k")
	testKcs = []byte("server sealing k")
)

// Each case pairs the client's wrapper with the DataNode's, which signs and
// encrypts with the keys the client verifies and decrypts with.
var digestMD5Conns = []struct {
	name   string
	client func(net.Conn) digestMD5Conn
	peer   func(net.Conn) digestMD5Conn
}{
	{
		name:   "integrity",
		client: func(c net.Conn) digestMD5Conn { return newDigestMD5IntegrityConn(c, testKic, testKis) },
		peer:   func(c net.Conn) digestMD5Conn { return newDigestMD5IntegrityConn(c, testKis, testKic) },
	},
	{
		name:   "privacy",
		client: func(c net.Conn) digestMD5Conn { return newDigestMD5PrivacyConn(c, testKic, testKis, testKcc, testKcs) },
		peer:   func(c net.Conn) digestMD5Conn { return newDigestMD5PrivacyConn(c, testKis, testKic, testKcs, testKcc) },
	},
}

// streamConn is a net.Conn that reads from r and writes to w.
type streamConn struct {
	net.Conn
	r io.Reader
	w io.Writer
}

func (c streamConn) Read(b []byte) (int, error)  { return c.r.Read(b) }
func (c streamConn) Write(b []byte) (int, error) { return c.w.Write(b) }

// records returns what peer puts on the wire for msgs, one record each.
func records(t *testing.T, peer func(net.Conn) digestMD5Conn, msgs ...string) []byte {
	var wire bytes.Buffer
	p := peer(streamConn{w: &wire})
	for _, m := range msgs {
		_, err := p.Write([]byte(m))
		require.NoError(t, err)
	}

	return wire.Bytes()
}

func TestDigestMD5ConnReadSplits(t *testing.T) {
	msgs := []string{"abcdef", "ghij", "klmnopq"}
	all := strings.Join(msgs, "")

	for _, tc := range digestMD5Conns {
		wire := records(t, tc.peer, msgs...)
		for size := 1; size <= len(all)+1; size++ {
			t.Run(fmt.Sprintf("%s/%d", tc.name, size), func(t *testing.T) {
				// A Read returns what is left of the current record and never
				// waits for the next one.
				var want []int
				for _, m := range msgs {
					for left := len(m); left > 0; {
						n := size
						if left < n {
							n = left
						}
						want = append(want, n)
						left -= n
					}
				}

				client := tc.client(streamConn{r: bytes.NewReader(wire)})
				var got []int
				var data []byte
				b := make([]byte, size)
				for {
					n, err := client.Read(b)
					if err == io.EOF {
						assert.Equal(t, 0, n)
						break
					}
					require.NoError(t, err)
					got = append(got, n)
					data = append(data, b[:n]...)
				}

				assert.Equal(t, want, got)
				assert.Equal(t, all, string(data))
			})
		}
	}
}

func TestDigestMD5ConnOneByteConn(t *testing.T) {
	for _, tc := range digestMD5Conns {
		t.Run(tc.name, func(t *testing.T) {
			wire := records(t, tc.peer, "abcdef", "ghij")
			client := tc.client(streamConn{r: iotest.OneByteReader(bytes.NewReader(wire))})

			data, err := io.ReadAll(client)
			require.NoError(t, err)
			assert.Equal(t, "abcdefghij", string(data))
		})
	}
}

func TestDigestMD5ConnEmpty(t *testing.T) {
	for _, tc := range digestMD5Conns {
		t.Run(tc.name, func(t *testing.T) {
			wire := records(t, tc.peer, "", "abc", "")
			client := tc.client(streamConn{r: bytes.NewReader(wire)})

			n, err := client.Read(nil)
			assert.NoError(t, err)
			assert.Equal(t, 0, n)

			data, err := io.ReadAll(client)
			require.NoError(t, err)
			assert.Equal(t, "abc", string(data))

			var out bytes.Buffer
			n, err = tc.client(streamConn{w: &out}).Write(nil)
			assert.NoError(t, err)
			assert.Equal(t, 0, n)
		})
	}
}

type failingWriter struct {
	accept int
}

func (w failingWriter) Write(b []byte) (int, error) {
	return w.accept, errors.New("write failed")
}

func TestDigestMD5ConnWrite(t *testing.T) {
	for _, tc := range digestMD5Conns {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			n, err := tc.client(streamConn{w: &wire}).Write([]byte("hello"))
			require.NoError(t, err)
			assert.Equal(t, 5, n)

			n, err = tc.client(streamConn{w: failingWriter{accept: 3}}).Write([]byte("hello"))
			assert.EqualError(t, err, "write failed")
			assert.Equal(t, 0, n)
		})
	}
}

func TestDigestMD5ConnBadRecord(t *testing.T) {
	for _, tc := range digestMD5Conns {
		t.Run(tc.name, func(t *testing.T) {
			wire := records(t, tc.peer, "abcdef", "ghij")
			wire[macDataLen+1] ^= 0x01
			client := tc.client(streamConn{r: bytes.NewReader(wire)})

			b := make([]byte, 16)
			n, err := client.Read(b)
			require.Error(t, err)
			assert.Equal(t, 0, n)

			n, err2 := client.Read(b)
			assert.Equal(t, err, err2)
			assert.Equal(t, 0, n)
		})
	}
}

func TestDigestMD5ConnTruncated(t *testing.T) {
	for _, tc := range digestMD5Conns {
		wire := records(t, tc.peer, "abcdef")
		for _, cut := range []int{1, macDataLen, macDataLen + 3, len(wire) - 1} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, cut), func(t *testing.T) {
				client := tc.client(streamConn{r: bytes.NewReader(wire[:cut])})

				b := make([]byte, 16)
				for i := 0; i < 2; i++ {
					n, err := client.Read(b)
					assert.Equal(t, io.ErrUnexpectedEOF, err)
					assert.Equal(t, 0, n)
				}
			})
		}
	}
}

func TestDigestMD5ConnErrorAfterPartialRead(t *testing.T) {
	for _, tc := range digestMD5Conns {
		t.Run(tc.name, func(t *testing.T) {
			first := records(t, tc.peer, "abcdef")
			wire := records(t, tc.peer, "abcdef", "ghij")[:len(first)+2]
			client := tc.client(streamConn{r: bytes.NewReader(wire)})

			b := make([]byte, 10)
			n, err := client.Read(b[:3])
			require.NoError(t, err)
			assert.Equal(t, "abc", string(b[:n]))

			n, err = client.Read(b)
			require.NoError(t, err)
			assert.Equal(t, "def", string(b[:n]))

			n, err = client.Read(b)
			assert.Equal(t, io.ErrUnexpectedEOF, err)
			assert.Equal(t, 0, n)
		})
	}
}

func TestDigestMD5ConnConcurrent(t *testing.T) {
	const count = 200
	var msgs []string
	for i := 0; i < count; i++ {
		msgs = append(msgs, fmt.Sprintf("message %d;", i))
	}
	all := strings.Join(msgs, "")

	for _, tc := range digestMD5Conns {
		t.Run(tc.name, func(t *testing.T) {
			c, p := net.Pipe()
			defer c.Close()
			defer p.Close()
			client, peer := tc.client(c), tc.peer(p)

			// Both sides read and write at once, as the block writer's packet
			// writes and ack reads do, while deadlines are being set.
			var wg sync.WaitGroup
			write := func(conn net.Conn) {
				defer wg.Done()
				for _, m := range msgs {
					_, err := conn.Write([]byte(m))
					assert.NoError(t, err)
				}
			}
			read := func(conn net.Conn) {
				defer wg.Done()
				b := make([]byte, len(all))
				_, err := io.ReadFull(conn, b)
				assert.NoError(t, err)
				assert.Equal(t, all, string(b))
			}

			done := make(chan struct{})
			wg.Add(4)
			go write(client)
			go read(peer)
			go write(peer)
			go read(client)
			go func() {
				for {
					select {
					case <-done:
						return
					default:
						client.SetDeadline(time.Now().Add(time.Minute))
					}
				}
			}()

			wg.Wait()
			close(done)
		})
	}
}

func TestDigestMD5ConnDeadline(t *testing.T) {
	for _, tc := range digestMD5Conns {
		t.Run(tc.name, func(t *testing.T) {
			c, p := net.Pipe()
			defer c.Close()
			defer p.Close()
			client := tc.client(c)

			require.NoError(t, client.SetReadDeadline(time.Now().Add(-time.Second)))
			_, err := client.Read(make([]byte, 1))
			var netErr net.Error
			require.True(t, errors.As(err, &netErr), "%v", err)
			assert.True(t, netErr.Timeout())
		})
	}
}

func recordLength(length int32) []byte {
	b := make([]byte, macDataLen)
	binary.BigEndian.PutUint32(b, uint32(length))
	return b
}

func TestDigestMD5ConnRecordLength(t *testing.T) {
	body := make([]byte, 64)
	for _, tc := range digestMD5Conns {
		for _, length := range []int32{-1, 0, macTrailerLen - 1, maxProtectedRecordLength + 1, -1 << 31} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, length), func(t *testing.T) {
				r := bytes.NewReader(append(recordLength(length), body...))
				client := tc.client(streamConn{r: r})

				var err error
				assert.NotPanics(t, func() { _, err = client.Read(make([]byte, 16)) })
				assert.ErrorIs(t, err, errInvalidResponse)
				assert.Equal(t, len(body), r.Len(), "the record must not be read")
			})
		}

		// A length in range is read: the record is then incomplete or fails
		// its check. largestPacket is the Java PacketReceiver's limit on the
		// payload and header lengths plus the 2-byte header length field.
		const largestPacket = 16<<20 + 2
		for _, length := range []int32{macTrailerLen, largestPacket + macTrailerLen} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, length), func(t *testing.T) {
				r := bytes.NewReader(append(recordLength(length), make([]byte, macTrailerLen)...))
				client := tc.client(streamConn{r: r})

				_, err := client.Read(make([]byte, 16))
				require.Error(t, err)
				assert.NotErrorIs(t, err, errInvalidResponse)
				assert.Equal(t, 0, r.Len())
			})
		}
	}
}

func TestDigestMD5ConnDecodeShort(t *testing.T) {
	for _, tc := range digestMD5Conns {
		for size := 0; size < macTrailerLen; size++ {
			t.Run(fmt.Sprintf("%s/%d", tc.name, size), func(t *testing.T) {
				client := tc.client(streamConn{})

				var err error
				assert.NotPanics(t, func() { _, err = client.decode(make([]byte, size)) })
				assert.Error(t, err)
			})
		}
	}
}
