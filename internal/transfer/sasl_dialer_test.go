package transfer

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hdfs "github.com/colinmarc/hdfs/v2/internal/protocol/hadoop_hdfs"
	"github.com/colinmarc/hdfs/v2/internal/sasl"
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
	// closed is set if the client closed the connection after the last reply
	// without sending anything more.
	closed bool
}

// handshakeWithFakeDatanode runs dialer's handshake against a DataNode that
// sends replies in turn, the first after the client's opening message and
// each later one after the client's next message. A connection that is
// established is returned closed.
func handshakeWithFakeDatanode(t *testing.T, dialer *SaslDialer, replies ...*hdfs.DataTransferEncryptorMessageProto) (net.Conn, fakeDatanodeResult, error) {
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
		defer server.Close()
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

		// Take whatever the client sends after the last reply, then hang up.
		server.SetReadDeadline(time.Now().Add(time.Second))
		n, err := io.Copy(io.Discard, server)
		res.closed = err == nil && n == 0
	}()

	conn, err := dialer.DialContext(context.Background(), "tcp", "datanode:50010")
	if err == nil {
		conn.Close()
	}

	return conn, <-done, err
}

// testRspauth returns the rspauth a DataNode sends after challenge to a
// client that uses testCnonce and key, or testBlockToken if key is nil.
func testRspauth(t *testing.T, key *hdfs.DataEncryptionKeyProto, challenge string) string {
	token, err := sasl.ParseChallenge([]byte(challenge))
	require.NoError(t, err)

	dgst := digestMD5Handshake{
		hostname: authServer,
		service:  authProtocol,
		token:    token,
		cnonce:   testCnonce,
	}
	if key != nil {
		dgst.authID = []byte(fmt.Sprintf("%d %s %s", int32(key.GetKeyId()), key.GetBlockPoolId(), base64.StdEncoding.EncodeToString(key.Nonce)))
		dgst.passwd = base64.StdEncoding.EncodeToString(key.EncryptionKey)
	}
	return "rspauth=" + dgst.compute(false)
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
			_, res, err := handshakeWithFakeDatanode(t, dialer, tt.replies...)

			require.Error(t, err)
			assert.Equal(t, tt.unknown, errors.Is(err, ErrUnknownEncryptionKey), "%v", err)
			assert.Contains(t, err.Error(), tt.message)
			assert.Len(t, res.received, len(tt.replies)-1)
			assert.True(t, res.closed, "the connection must be closed")
		})
	}
}

func TestSaslDialerInvalidReply(t *testing.T) {
	useTestCnonce(t)
	key := testDataEncryptionKey()
	challenge := saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, testChallenge, "")
	rspauth := testRspauth(t, key, testChallenge)
	require.Equal(t, "rspauth=830abc648a95a91e9ff1d594cdbca222", rspauth, "the captured connection's rspauth")

	withCipherOption := func(opt *hdfs.CipherOptionProto) *hdfs.DataTransferEncryptorMessageProto {
		reply := saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, rspauth, "")
		reply.CipherOption = []*hdfs.CipherOptionProto{opt}
		return reply
	}
	otherSuite := testCipherOption()
	otherSuite.Suite = hdfs.CipherSuiteProto_UNKNOWN.Enum()
	shortIv := testCipherOption()
	shortIv.InIv = shortIv.InIv[:8]

	tests := []struct {
		name    string
		replies []*hdfs.DataTransferEncryptorMessageProto
	}{
		{"challenge without qop", []*hdfs.DataTransferEncryptorMessageProto{
			saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, `realm="0", nonce="8iQSCAmYohP0K4dB"`, ""),
		}},
		{"rspauth without a value", []*hdfs.DataTransferEncryptorMessageProto{
			challenge, saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, "rspauth", ""),
		}},
		{"no rspauth", []*hdfs.DataTransferEncryptorMessageProto{
			challenge, saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, "digest=830abc648a95a91e9ff1d594cdbca222", ""),
		}},
		{"cipher suite other than AES", []*hdfs.DataTransferEncryptorMessageProto{challenge, withCipherOption(otherSuite)}},
		{"short AES IV", []*hdfs.DataTransferEncryptorMessageProto{challenge, withCipherOption(shortIv)}},
		// With an encryption key the client accepts only privacy, and fails
		// before answering a challenge without it.
		{"encryption key, integrity offered", []*hdfs.DataTransferEncryptorMessageProto{
			saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, `realm="0", nonce="8iQSCAmYohP0K4dB", qop="auth-int"`, ""),
		}},
		{"encryption key, authentication offered", []*hdfs.DataTransferEncryptorMessageProto{
			saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, `realm="0", nonce="8iQSCAmYohP0K4dB", qop="auth"`, ""),
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dialer := &SaslDialer{Key: key, Token: testBlockToken()}

			var res fakeDatanodeResult
			var err error
			assert.NotPanics(t, func() { _, res, err = handshakeWithFakeDatanode(t, dialer, tt.replies...) })
			assert.Error(t, err)
			assert.True(t, res.closed, "the connection must be closed")
		})
	}
}

// Without an encryption key, the block token handshake takes the DataNode's
// qop, and a cipher option counts only under privacy.
func TestSaslDialerCipherOptionWithoutPrivacy(t *testing.T) {
	useTestCnonce(t)
	challenge := `realm="0", nonce="8iQSCAmYohP0K4dBX4Z2cxYC4CFJjfVp3aATEHNN", qop="auth-int"`
	reply := saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, testRspauth(t, nil, challenge), "")
	reply.CipherOption = []*hdfs.CipherOptionProto{testCipherOption()}

	dialer := &SaslDialer{Token: testBlockToken()}
	conn, _, err := handshakeWithFakeDatanode(t, dialer,
		saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, challenge, ""), reply)
	require.NoError(t, err)
	assert.IsType(t, &digestMD5IntegrityConn{}, conn)
}

// With an encryption key the client chooses privacy among the qops the
// DataNode offers, wherever it is in the list.
func TestSaslDialerEncryptionKeyChoosesPrivacy(t *testing.T) {
	useTestCnonce(t)
	key := testDataEncryptionKey()
	offered := `realm="0", nonce="8iQSCAmYohP0K4dBX4Z2cxYC4CFJjfVp3aATEHNN", qop="auth-int,auth-conf", cipher="rc4"`
	chosen := `realm="0", nonce="8iQSCAmYohP0K4dBX4Z2cxYC4CFJjfVp3aATEHNN", qop="auth-conf", cipher="rc4"`

	dialer := &SaslDialer{Key: key, Token: testBlockToken()}
	conn, res, err := handshakeWithFakeDatanode(t, dialer,
		saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, offered, ""),
		saslReply(hdfs.DataTransferEncryptorMessageProto_SUCCESS, testRspauth(t, key, chosen), ""))
	require.NoError(t, err)
	assert.IsType(t, &digestMD5PrivacyConn{}, conn)
	require.Len(t, res.received, 1)
	assert.Contains(t, string(res.received[0].Payload), "qop=auth-conf")
}
