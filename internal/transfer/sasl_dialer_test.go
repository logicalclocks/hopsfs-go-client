package transfer

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hdfs "github.com/colinmarc/hdfs/v2/internal/protocol/hadoop_hdfs"
)

const testChallenge = `realm="0", nonce="8iQSCAmYohP0K4dBX4Z2cxYC4CFJjfVp3aATEHNN", qop="auth-conf", cipher="rc4"`

func saslReply(status hdfs.DataTransferEncryptorMessageProto_DataTransferEncryptorStatus, payload, message string) *hdfs.DataTransferEncryptorMessageProto {
	reply := &hdfs.DataTransferEncryptorMessageProto{Status: status.Enum()}
	if payload != "" {
		reply.Payload = []byte(payload)
	}
	if message != "" {
		reply.Message = &message
	}
	return reply
}

type fakeDatanodeResult struct {
	// received holds the client's messages after its opening one.
	received []*hdfs.DataTransferEncryptorMessageProto
	// closed is set if the client closed the connection after the last reply.
	closed bool
}

// handshakeWithFakeDatanode runs dialer's handshake against a DataNode that
// sends replies in turn, the first after the client's opening message and
// each later one after the client's next message. A connection that is
// established is closed before returning.
func handshakeWithFakeDatanode(t *testing.T, dialer *SaslDialer, replies ...*hdfs.DataTransferEncryptorMessageProto) (fakeDatanodeResult, error) {
	server, client := net.Pipe()
	t.Cleanup(func() {
		server.Close()
		client.Close()
	})
	dialer.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return client, nil
	}

	done := make(chan fakeDatanodeResult, 1)
	go func() {
		var res fakeDatanodeResult
		defer func() { done <- res }()
		server.SetDeadline(time.Now().Add(5 * time.Second))

		// The opening message, 0xDEADBEEF and an empty message, comes in one
		// write, shorter than readPrefixedMessage's first read.
		b := make([]byte, 64)
		if _, err := server.Read(b); err != nil {
			return
		}

		for i, reply := range replies {
			if i > 0 {
				msg := &hdfs.DataTransferEncryptorMessageProto{}
				if err := readPrefixedMessage(server, msg); err != nil {
					return
				}
				res.received = append(res.received, msg)
			}

			data, err := makePrefixedMessage(reply)
			if err != nil {
				return
			}
			if _, err := server.Write(data); err != nil {
				return
			}
		}

		server.SetReadDeadline(time.Now().Add(time.Second))
		_, err := server.Read(b)
		res.closed = err == io.EOF
	}()

	conn, err := dialer.DialContext(context.Background(), "tcp", "datanode:50010")
	if err == nil {
		conn.Close()
	}

	return <-done, err
}

func TestSaslDialerErrorStatus(t *testing.T) {
	challenge := saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, testChallenge, "")
	unknownKey := saslReply(hdfs.DataTransferEncryptorMessageProto_ERROR_UNKNOWN_KEY, "", "key 7 expired")
	failed := saslReply(hdfs.DataTransferEncryptorMessageProto_ERROR, "", "bad token")

	tests := []struct {
		name    string
		replies []*hdfs.DataTransferEncryptorMessageProto
		unknown bool
		message string
	}{
		{"unknown key in the second reply", []*hdfs.DataTransferEncryptorMessageProto{challenge, unknownKey}, true, "key 7 expired"},
		{"error in the second reply", []*hdfs.DataTransferEncryptorMessageProto{challenge, failed}, false, "bad token"},
		{"unknown key in the first reply", []*hdfs.DataTransferEncryptorMessageProto{unknownKey}, true, "key 7 expired"},
		{"error in the first reply", []*hdfs.DataTransferEncryptorMessageProto{failed}, false, "bad token"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dialer := &SaslDialer{Key: testDataEncryptionKey(), Token: testBlockToken()}
			res, err := handshakeWithFakeDatanode(t, dialer, tt.replies...)

			require.Error(t, err)
			assert.Equal(t, tt.unknown, errors.Is(err, ErrUnknownEncryptionKey), "%v", err)
			assert.Contains(t, err.Error(), tt.message)
			assert.Len(t, res.received, len(tt.replies)-1)
			assert.True(t, res.closed, "the connection must be closed")
		})
	}
}
