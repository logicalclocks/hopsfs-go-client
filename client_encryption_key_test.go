package hdfs

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	hadoop "github.com/colinmarc/hdfs/v2/internal/protocol/hadoop_common"
	hdfs "github.com/colinmarc/hdfs/v2/internal/protocol/hadoop_hdfs"
	"github.com/colinmarc/hdfs/v2/internal/transfer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func testEncryptionKey(expiry time.Time) *hdfs.DataEncryptionKeyProto {
	return &hdfs.DataEncryptionKeyProto{
		KeyId:         proto.Uint32(7),
		BlockPoolId:   proto.String("bp"),
		Nonce:         []byte("nonce123"),
		EncryptionKey: []byte("0123456789abcdef"),
		ExpiryDate:    proto.Uint64(uint64(expiry.UnixMilli())),
	}
}

// encryptingClient returns a client whose namenode hands out key and whose
// server defaults turn on data transfer encryption.
func encryptingClient(t *testing.T, key *hdfs.DataEncryptionKeyProto) (*Client, *fakeNamenode) {
	nn := &fakeNamenode{t: t, replies: map[string]fakeReply{
		"getDataEncryptionKey": {resp: &hdfs.GetDataEncryptionKeyResponseProto{DataEncryptionKey: key}},
	}}
	conn := nn.connect(t)
	t.Cleanup(func() { conn.Close() })

	client := &Client{
		namenode: conn,
		defaults: &hdfs.FsServerDefaultsProto{EncryptDataTransfer: proto.Bool(true)},
	}
	return client, nn
}

func saslMessage(status hdfs.DataTransferEncryptorMessageProto_DataTransferEncryptorStatus, payload, message string) *hdfs.DataTransferEncryptorMessageProto {
	return &hdfs.DataTransferEncryptorMessageProto{
		Status:  status.Enum(),
		Payload: []byte(payload),
		Message: proto.String(message),
	}
}

// saslDatanode answers the SASL handshake of the nth dial with a challenge,
// then with replies[n]; the last reply repeats.
type saslDatanode struct {
	t       *testing.T
	replies []*hdfs.DataTransferEncryptorMessageProto

	mu    sync.Mutex
	dials int
}

func (d *saslDatanode) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	i := d.dials
	if i >= len(d.replies) {
		i = len(d.replies) - 1
	}
	d.dials++
	d.mu.Unlock()

	client, server := net.Pipe()
	go d.serve(server, d.replies[i])
	return client, nil
}

func (d *saslDatanode) dialCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dials
}

func (d *saslDatanode) serve(conn net.Conn, reply *hdfs.DataTransferEncryptorMessageProto) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	// 0xDEADBEEF and an empty message, in one write.
	if _, err := conn.Read(make([]byte, 64)); err != nil {
		return
	}

	challenge := saslMessage(hdfs.DataTransferEncryptorMessageProto_SUCCESS,
		`realm="0", nonce="8iQSCAmYohP0K4dB", qop="auth-conf", cipher="rc4"`, "")
	if !d.write(conn, challenge) {
		return
	}

	r := bufio.NewReader(conn)
	length, err := binary.ReadUvarint(r)
	if err != nil {
		return
	}
	if _, err := io.CopyN(io.Discard, r, int64(length)); err != nil {
		return
	}

	if d.write(conn, reply) {
		io.Copy(io.Discard, r)
	}
}

func (d *saslDatanode) write(conn net.Conn, msg proto.Message) bool {
	b, err := proto.Marshal(msg)
	if err != nil {
		d.t.Errorf("sasl datanode: %v", err)
		return false
	}
	_, err = conn.Write(append(binary.AppendUvarint(nil, uint64(len(b))), b...))
	return err == nil
}

func (n *fakeNamenode) countCalls(method string) int {
	count := 0
	for _, m := range n.methods() {
		if m == method {
			count++
		}
	}
	return count
}

var (
	unknownKey  = saslMessage(hdfs.DataTransferEncryptorMessageProto_ERROR_UNKNOWN_KEY, "", "unknown key")
	otherFailed = saslMessage(hdfs.DataTransferEncryptorMessageProto_ERROR, "", "other failure")
)

func datanodeDial(t *testing.T, client *Client, dn *saslDatanode) error {
	dial, err := client.wrapDatanodeDial(dn.dial, &hadoop.TokenProto{})
	require.NoError(t, err)

	conn, err := dial(context.Background(), "tcp", "datanode:50010")
	if err == nil {
		conn.Close()
	}
	return err
}

func TestDataEncryptionKeyCached(t *testing.T) {
	client, nn := encryptingClient(t, testEncryptionKey(time.Now().Add(time.Hour)))
	dn := &saslDatanode{t: t, replies: []*hdfs.DataTransferEncryptorMessageProto{otherFailed}}

	for i := 0; i < 3; i++ {
		err := datanodeDial(t, client, dn)
		assert.ErrorContains(t, err, "other failure")
	}

	assert.Equal(t, 3, dn.dialCount())
	assert.Equal(t, 1, nn.countCalls("getDataEncryptionKey"))
}

func TestDataEncryptionKeyExpired(t *testing.T) {
	client, nn := encryptingClient(t, testEncryptionKey(time.Now().Add(-time.Second)))
	dn := &saslDatanode{t: t, replies: []*hdfs.DataTransferEncryptorMessageProto{otherFailed}}

	for i := 0; i < 2; i++ {
		err := datanodeDial(t, client, dn)
		assert.ErrorContains(t, err, "other failure")
	}

	assert.Equal(t, 2, nn.countCalls("getDataEncryptionKey"))
}

func TestDataEncryptionKeyConcurrentFetch(t *testing.T) {
	client, nn := encryptingClient(t, testEncryptionKey(time.Now().Add(time.Hour)))
	dn := &saslDatanode{t: t, replies: []*hdfs.DataTransferEncryptorMessageProto{otherFailed}}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := datanodeDial(t, client, dn)
			assert.ErrorContains(t, err, "other failure")
		}()
	}
	wg.Wait()

	assert.Equal(t, 20, dn.dialCount())
	assert.Equal(t, 1, nn.countCalls("getDataEncryptionKey"))
}

func TestDataEncryptionKeyRefreshedOnceWhenUnknown(t *testing.T) {
	client, nn := encryptingClient(t, testEncryptionKey(time.Now().Add(time.Hour)))
	dn := &saslDatanode{t: t, replies: []*hdfs.DataTransferEncryptorMessageProto{unknownKey, otherFailed}}

	// The second dial's outcome is returned.
	err := datanodeDial(t, client, dn)
	assert.ErrorContains(t, err, "other failure")
	assert.False(t, errors.Is(err, transfer.ErrUnknownEncryptionKey))
	assert.Equal(t, 2, dn.dialCount())
	assert.Equal(t, 2, nn.countCalls("getDataEncryptionKey"))
}

func TestDataEncryptionKeyUnknownTwice(t *testing.T) {
	client, nn := encryptingClient(t, testEncryptionKey(time.Now().Add(time.Hour)))
	dn := &saslDatanode{t: t, replies: []*hdfs.DataTransferEncryptorMessageProto{unknownKey}}

	err := datanodeDial(t, client, dn)
	assert.ErrorIs(t, err, transfer.ErrUnknownEncryptionKey)
	assert.Equal(t, 2, dn.dialCount())
	assert.Equal(t, 2, nn.countCalls("getDataEncryptionKey"))
}

func TestDataEncryptionKeyReplacedOnlyWhileUnknown(t *testing.T) {
	client, nn := encryptingClient(t, testEncryptionKey(time.Now().Add(time.Hour)))

	first, err := client.fetchDataEncryptionKey(nil)
	require.NoError(t, err)
	second, err := client.fetchDataEncryptionKey(first)
	require.NoError(t, err)
	require.Equal(t, 2, nn.countCalls("getDataEncryptionKey"))

	// Another dial already replaced the key the datanode did not know.
	third, err := client.fetchDataEncryptionKey(first)
	require.NoError(t, err)
	assert.Same(t, second, third)
	assert.Equal(t, 2, nn.countCalls("getDataEncryptionKey"))
}
