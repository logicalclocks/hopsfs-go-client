package transfer

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
	"strconv"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	hdfs "github.com/colinmarc/hdfs/v2/internal/protocol/hadoop_hdfs"
)

const testChunkSize = 512

// packetBody returns the checksums and data of a packet carrying data.
func packetBody(data []byte) []byte {
	var body []byte
	tab := crc32.MakeTable(crc32.Castagnoli)
	for off := 0; off < len(data); off += testChunkSize {
		end := off + testChunkSize
		if end > len(data) {
			end = len(data)
		}
		body = binary.BigEndian.AppendUint32(body, crc32.Checksum(data[off:end], tab))
	}
	return append(body, data...)
}

func packetHeaderBytes(dataLen int32, last bool) []byte {
	b, _ := proto.Marshal(&hdfs.PacketHeaderProto{
		OffsetInBlock:     proto.Int64(0),
		Seqno:             proto.Int64(0),
		LastPacketInBlock: proto.Bool(last),
		DataLen:           proto.Int32(dataLen),
	})
	return b
}

func rawPacket(payloadLength int32, header, body []byte) []byte {
	prefix := make([]byte, 6)
	binary.BigEndian.PutUint32(prefix, uint32(payloadLength))
	binary.BigEndian.PutUint16(prefix[4:], uint16(len(header)))
	return append(append(prefix, header...), body...)
}

func TestBlockReadStreamPacket(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789"), 100)
	body := packetBody(data)
	header := packetHeaderBytes(int32(len(data)), false)
	// Like the DataNode, end the block with an empty packet.
	packets := append(rawPacket(int32(4+len(body)), header, body), rawPacket(4, packetHeaderBytes(0, true), nil)...)

	// One-byte reads buffer each chunk, the last one while the empty packet
	// follows.
	readers := map[string]func(io.Reader) io.Reader{
		"whole reads":    func(r io.Reader) io.Reader { return r },
		"one-byte reads": iotest.OneByteReader,
	}
	for name, reader := range readers {
		t.Run(name, func(t *testing.T) {
			stream := newBlockReadStream(bytes.NewReader(packets), testChunkSize, crc32.MakeTable(crc32.Castagnoli), 4)

			got, err := io.ReadAll(reader(stream))
			require.NoError(t, err)
			assert.Equal(t, data, got)
		})
	}
}

// A read that fails returns no bytes, so none that were not verified against
// their checksum.
func TestBlockReadStreamFailedReadReturnsNothing(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789"), 100)
	body := packetBody(data)
	header := packetHeaderBytes(int32(len(data)), false)

	badSecondChunk := append([]byte{}, body...)
	badSecondChunk[len(body)-len(data)+testChunkSize] ^= 0xff
	packets := map[string][]byte{
		"second chunk fails its checksum": rawPacket(int32(4+len(body)), header, badSecondChunk),
		"stream ends inside a chunk":      rawPacket(int32(4+len(body)), header, body[:len(body)-100]),
	}
	for name, packet := range packets {
		t.Run(name, func(t *testing.T) {
			stream := newBlockReadStream(bytes.NewReader(packet), testChunkSize, crc32.MakeTable(crc32.Castagnoli), 4)

			n, err := stream.Read(make([]byte, 4096))
			assert.Error(t, err)
			assert.Equal(t, 0, n)
		})
	}
}

func TestBlockReadStreamEmptyLastPacket(t *testing.T) {
	for _, size := range []int{1, testChunkSize - 1, testChunkSize, 4096} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			packet := rawPacket(4, packetHeaderBytes(0, true), nil)
			stream := newBlockReadStream(bytes.NewReader(packet), testChunkSize, crc32.MakeTable(crc32.Castagnoli), 4)

			n, err := stream.Read(make([]byte, size))
			assert.Equal(t, 0, n)
			assert.Equal(t, io.EOF, err)
		})
	}
}

func TestBlockReadStreamInvalidPacket(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789"), 100)
	body := packetBody(data)
	header := packetHeaderBytes(int32(len(data)), false)
	valid := int32(4 + len(body))

	tests := []struct {
		name   string
		packet []byte
	}{
		{"payload length 0", rawPacket(0, header, body)},
		{"payload length 3", rawPacket(3, header, body)},
		{"negative payload length", rawPacket(-1, header, body)},
		{"payload and header over the limit", rawPacket(int32(maxPacketLength-len(header)+1), header, body)},
		{"payload and header over the int32 limit", rawPacket(2147483644, packetHeaderBytes(2130836480, false), body)},
		{"negative data length", rawPacket(valid, packetHeaderBytes(-1, false), body)},
		{"data length over the payload", rawPacket(valid, packetHeaderBytes(int32(len(data)+1), false), body)},
		{"checksums one byte short", rawPacket(valid-1, header, body)},
		{"checksums one byte long", rawPacket(valid+1, header, body)},
		{"empty packet before the last", rawPacket(4, packetHeaderBytes(0, false), nil)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream := newBlockReadStream(bytes.NewReader(tt.packet), testChunkSize, crc32.MakeTable(crc32.Castagnoli), 4)

			var n int
			var err error
			assert.NotPanics(t, func() { n, err = stream.Read(make([]byte, 4096)) })
			assert.ErrorIs(t, err, errInvalidResponse)
			assert.Equal(t, 0, n)
		})
	}

	t.Run("data length over the payload with one-byte chunks", func(t *testing.T) {
		packet := rawPacket(8, packetHeaderBytes(858993460, false), nil)
		stream := newBlockReadStream(bytes.NewReader(packet), 1, crc32.MakeTable(crc32.Castagnoli), 4)

		var n int
		var err error
		assert.NotPanics(t, func() { n, err = stream.Read(make([]byte, 4096)) })
		assert.ErrorIs(t, err, errInvalidResponse)
		assert.Equal(t, 0, n)
	})

	t.Run("malformed header", func(t *testing.T) {
		garbage := []byte{0xff, 0xff, 0xff}
		stream := newBlockReadStream(bytes.NewReader(rawPacket(valid, garbage, body)), testChunkSize, crc32.MakeTable(crc32.Castagnoli), 4)

		n, err := stream.Read(make([]byte, 4096))
		assert.Error(t, err)
		assert.Equal(t, 0, n)
	})
}
