package transfer

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	hdfs "github.com/colinmarc/hdfs/v2/internal/protocol/hadoop_hdfs"
)

// messageOfSize returns a message that marshals to exactly size bytes.
func messageOfSize(t *testing.T, size int) *hdfs.DataTransferEncryptorMessageProto {
	// Status takes 2 bytes, the payload's tag 1 and its length 3.
	msg := &hdfs.DataTransferEncryptorMessageProto{
		Status:  hdfs.DataTransferEncryptorMessageProto_SUCCESS.Enum(),
		Payload: make([]byte, size-6),
	}
	require.Equal(t, size, proto.Size(msg))
	return msg
}

func varint(v uint64) []byte {
	return binary.AppendUvarint(nil, v)
}

func TestReadPrefixedMessageLimit(t *testing.T) {
	data, err := makePrefixedMessage(messageOfSize(t, maxPrefixedMessageLength))
	require.NoError(t, err)

	msg := &hdfs.DataTransferEncryptorMessageProto{}
	require.NoError(t, readPrefixedMessage(bytes.NewReader(data), msg))
	assert.Len(t, msg.Payload, maxPrefixedMessageLength-6)

	data, err = makePrefixedMessage(messageOfSize(t, maxPrefixedMessageLength+1))
	require.NoError(t, err)

	r := bytes.NewReader(data)
	err = readPrefixedMessage(r, msg)
	assert.ErrorIs(t, err, errInvalidResponse)
	assert.Equal(t, len(data)-binary.MaxVarintLen32, r.Len(), "the message body must not be read")
}

func TestReadPrefixedMessageInvalid(t *testing.T) {
	body := make([]byte, 64)
	tests := []struct {
		name  string
		input []byte
		err   error
	}{
		{"2^31 bytes", append(varint(1<<31), body...), errInvalidResponse},
		{"2^35 bytes", append(varint(1<<35), body...), errInvalidResponse},
		{"unterminated varint", append(bytes.Repeat([]byte{0xff}, 5), body...), errInvalidResponse},
		{"truncated prefix", []byte{0x80, 0x80, 0x01}, io.ErrUnexpectedEOF},
		{"truncated message", append(varint(100), body[:20]...), io.ErrUnexpectedEOF},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := bytes.NewReader(tt.input)
			err := readPrefixedMessage(r, &hdfs.DataTransferEncryptorMessageProto{})
			assert.ErrorIs(t, err, tt.err)
			if tt.err == errInvalidResponse {
				assert.Equal(t, len(tt.input)-binary.MaxVarintLen32, r.Len(), "the message body must not be read")
			}
		})
	}
}

func TestReadPrefixedMessageFillsPrefixRead(t *testing.T) {
	// The 5-byte prefix read takes all of a 1-byte length and a 4-byte message.
	sent := &hdfs.DataTransferEncryptorMessageProto{
		Status:  hdfs.DataTransferEncryptorMessageProto_ERROR.Enum(),
		Payload: []byte{},
	}
	data, err := makePrefixedMessage(sent)
	require.NoError(t, err)
	require.Len(t, data, binary.MaxVarintLen32)

	msg := &hdfs.DataTransferEncryptorMessageProto{}
	require.NoError(t, readPrefixedMessage(bytes.NewReader(data), msg))
	assert.Equal(t, hdfs.DataTransferEncryptorMessageProto_ERROR, msg.GetStatus())
}
