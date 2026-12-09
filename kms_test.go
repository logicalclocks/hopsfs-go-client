package hdfs

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colinmarc/hdfs/v2/hadoopconf"
	hdfs "github.com/colinmarc/hdfs/v2/internal/protocol/hadoop_hdfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestKmsParseProviderUri(t *testing.T) {
	assert.Equal(t, nil, nil)

	urls, err := kmsParseProviderUri("")
	assert.Error(t, err)

	urls, err = kmsParseProviderUri("http")
	assert.Error(t, err)

	urls, err = kmsParseProviderUri("kms://https@localhost:9600/kms")
	assert.NoError(t, err)
	assert.Equal(t, 1, len(urls))
	assert.Equal(t, "https://localhost:9600/kms", urls[0])

	urls, err = kmsParseProviderUri("kms://http@kms01.example.com:9600;kms02.example.com")
	assert.Error(t, err)

	urls, err = kmsParseProviderUri("kms://http@kms01.example.com/kms;kms02.example.com")
	assert.Error(t, err)

	urls, err = kmsParseProviderUri("kms://http@kms01.example.com;kms02.example.com:9600/kms")
	assert.NoError(t, err)
	assert.Equal(t, 2, len(urls))
	assert.Equal(t, "http://kms01.example.com:9600/kms", urls[0])
	assert.Equal(t, "http://kms02.example.com:9600/kms", urls[1])

	urls, err = kmsParseProviderUri("kms://http@kms01.example.com;kms02.example.com/kms")
	assert.NoError(t, err)
	assert.Equal(t, 2, len(urls))
	assert.Equal(t, "http://kms01.example.com:9600/kms", urls[0])
	assert.Equal(t, "http://kms02.example.com:9600/kms", urls[1])

	urls, err = kmsParseProviderUri("kms://http@kms01.example.com;kms02.example.com:9600")
	assert.NoError(t, err)
	assert.Equal(t, 2, len(urls))
	assert.Equal(t, "http://kms01.example.com:9600", urls[0])
	assert.Equal(t, "http://kms02.example.com:9600", urls[1])

	urls, err = kmsParseProviderUri("kms://http@kms01.example.com;kms02.example.com;kms03.example.com")
	assert.NoError(t, err)
	assert.Equal(t, 3, len(urls))
	assert.Equal(t, "http://kms01.example.com:9600", urls[0])
	assert.Equal(t, "http://kms02.example.com:9600", urls[1])
	assert.Equal(t, "http://kms03.example.com:9600", urls[2])
}

// newFakeNamenodeClient returns a client from NewClient, connected to a
// namenode that answers none of NewClient's calls, and closes it when the
// test ends.
func newFakeNamenodeClient(t *testing.T, options ClientOptions) *Client {
	client := dialFakeNamenode(t, options)
	t.Cleanup(func() { client.Close() })
	return client
}

// dialFakeNamenode is newFakeNamenodeClient for a test that closes the
// client itself.
func dialFakeNamenode(t *testing.T, options ClientOptions) *Client {
	nn := &fakeNamenode{t: t, replies: map[string]fakeReply{
		"getActiveNamenodesForClient": {exception: javaIOException},
		"getNNEpochMS":                {exception: javaIOException},
	}}
	options.Addresses = []string{"namenode:8020"}
	options.User = "test"
	options.NamenodeDialFunc = nn.dial

	client, err := NewClient(options)
	require.NoError(t, err)
	return client
}

func TestKMSTimeoutOption(t *testing.T) {
	timeouts := map[time.Duration]time.Duration{
		0:               DefaultKMSTimeout,
		-1:              0,
		5 * time.Second: 5 * time.Second,
	}
	for option, want := range timeouts {
		assert.Equal(t, want, kmsTimeout(option), "KMSTimeout %v", option)
	}
}

func TestKMSTimeoutFromConf(t *testing.T) {
	options := ClientOptionsFromConf(hadoopconf.HadoopConf{})
	assert.Equal(t, time.Duration(0), options.KMSTimeout)
	assert.NoError(t, options.kmsTimeoutErr)

	timeouts := map[string]time.Duration{
		"120":     120 * time.Second,
		" 30 ":    30 * time.Second,
		"\t30\n":  30 * time.Second,
		"+5":      5 * time.Second,
		"007":     7 * time.Second,
		"0x78":    120 * time.Second,
		"0X78":    120 * time.Second,
		"0":       -1,
		"2147483": 2147483 * time.Second,
	}
	for value, want := range timeouts {
		options := ClientOptionsFromConf(hadoopconf.HadoopConf{"hadoop.security.kms.client.timeout": value})
		assert.Equal(t, want, options.KMSTimeout, "hadoop.security.kms.client.timeout %q", value)
		assert.NoError(t, options.kmsTimeoutErr, "hadoop.security.kms.client.timeout %q", value)
	}

	// Values the Java client fails every KMS call with: not an int, or
	// negative or over an int in milliseconds.
	for _, value := range []string{"", "1m", " 120 ", "-5", "-0x78", "2147484", "2147483648", "99999999999"} {
		options := ClientOptionsFromConf(hadoopconf.HadoopConf{"hadoop.security.kms.client.timeout": value})
		assert.Error(t, options.kmsTimeoutErr, "hadoop.security.kms.client.timeout %q", value)
	}
}

func TestKMSInvalidTimeoutFailsKMSCalls(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		writeKMSKey(w)
	}))
	defer server.Close()
	options := ClientOptionsFromConf(hadoopconf.HadoopConf{"hadoop.security.kms.client.timeout": "1m"})
	client := newFakeNamenodeClient(t, options)
	client.defaults = &hdfs.FsServerDefaultsProto{KeyProviderUri: proto.String(kmsProvider(server, "127.0.0.1"))}

	_, err := client.kmsGetKey(testFileEncryptionInfo())
	assert.ErrorContains(t, err, "hadoop.security.kms.client.timeout")
	assert.Equal(t, int32(0), requests.Load())
}

const testKMSTimeout = 300 * time.Millisecond

// kmsClient returns a client with testKMSTimeout whose KMS is at the hosts in
// providerURI.
func kmsClient(t *testing.T, providerURI string) *Client {
	client := newFakeNamenodeClient(t, ClientOptions{KMSTimeout: testKMSTimeout})
	client.defaults = &hdfs.FsServerDefaultsProto{KeyProviderUri: proto.String(providerURI)}
	return client
}

// kmsProvider returns the provider URI of a KMS served by server under host.
func kmsProvider(server *httptest.Server, hosts ...string) string {
	port := server.URL[strings.LastIndex(server.URL, ":"):]
	return "kms://http@" + strings.Join(hosts, ";") + port + "/kms"
}

func testFileEncryptionInfo() *hdfs.FileEncryptionInfoProto {
	return &hdfs.FileEncryptionInfoProto{
		Suite:                 hdfs.CipherSuiteProto_AES_CTR_NOPADDING.Enum(),
		CryptoProtocolVersion: hdfs.CryptoProtocolVersionProto_ENCRYPTION_ZONES.Enum(),
		Key:                   []byte("encrypted key"),
		Iv:                    make([]byte, 16),
		KeyName:               proto.String("key"),
		EzKeyVersionName:      proto.String("key@0"),
	}
}

func writeKMSKey(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"material": base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef")),
	})
}

// stall holds a KMS response until the client gives up, or for 5 seconds.
func stall(r *http.Request) {
	// The server notices the client hang up only once the body is read.
	io.Copy(io.Discard, r.Body)
	select {
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
	}
}

func TestKMSRequestTimeout(t *testing.T) {
	handlers := map[string]http.HandlerFunc{
		"stalled headers": func(w http.ResponseWriter, r *http.Request) {
			stall(r)
			writeKMSKey(w)
		},
		"stalled body": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"material":`))
			w.(http.Flusher).Flush()
			stall(r)
			w.Write([]byte(`"MDEyMzQ1Njc4OWFiY2RlZg"}`))
		},
	}

	for name, handler := range handlers {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(handler)
			defer server.Close()
			client := kmsClient(t, kmsProvider(server, "127.0.0.1"))

			start := time.Now()
			_, err := client.kmsGetKey(testFileEncryptionInfo())
			assert.Error(t, err)
			assert.Less(t, time.Since(start), testKMSTimeout+2*time.Second)
		})
	}
}

// Each read waits less than the timeout, so the reply arrives however long it
// takes in all.
func TestKMSTimeoutIsPerRead(t *testing.T) {
	const timeout = time.Second
	pieces := []string{`{"material":`, `"MDEyMzQ1Njc4`, `OWFiY2RlZg"`, `}`}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		for _, piece := range pieces {
			w.(http.Flusher).Flush()
			time.Sleep(timeout * 2 / 5)
			w.Write([]byte(piece))
		}
	}))
	defer server.Close()
	client := newFakeNamenodeClient(t, ClientOptions{KMSTimeout: timeout})
	client.defaults = &hdfs.FsServerDefaultsProto{KeyProviderUri: proto.String(kmsProvider(server, "127.0.0.1"))}

	start := time.Now()
	enc, err := client.kmsGetKey(testFileEncryptionInfo())
	require.NoError(t, err)
	assert.Equal(t, []byte("0123456789abcdef"), enc.key)
	assert.Greater(t, time.Since(start), timeout)
}

// KMS connections take the TLS roots set on http.DefaultTransport but not its
// TLS dial hook, which would skip the KMS timeouts, and speak HTTP/1.1, as the
// Java client's HttpURLConnection does, also to an HTTPS KMS that offers
// HTTP/2.
func TestKMSOverHTTPS(t *testing.T) {
	var proto string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto = r.Proto
		writeKMSKey(w)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	defaultTransport := http.DefaultTransport.(*http.Transport)
	orig, origDialTLS := defaultTransport.TLSClientConfig, defaultTransport.DialTLSContext
	t.Cleanup(func() {
		defaultTransport.TLSClientConfig = orig
		defaultTransport.DialTLSContext = origDialTLS
	})
	var hookUsed atomic.Bool
	defaultTransport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		hookUsed.Store(true)
		return nil, errors.New("the KMS client must dial with its own timeouts")
	}
	config := &tls.Config{}
	if orig != nil {
		config = orig.Clone()
	}
	config.RootCAs = x509.NewCertPool()
	config.RootCAs.AddCert(server.Certificate())
	defaultTransport.TLSClientConfig = config

	client := kmsClient(t, "kms://https@"+server.Listener.Addr().String()+"/kms")
	enc, err := client.kmsGetKey(testFileEncryptionInfo())
	require.NoError(t, err)
	assert.Equal(t, []byte("0123456789abcdef"), enc.key)
	assert.Equal(t, "HTTP/1.1", proto)
	assert.False(t, hookUsed.Load(), "the TLS dial hook of http.DefaultTransport must not be used")
}

func TestCloseClosesKMSConnections(t *testing.T) {
	closed := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeKMSKey(w)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.Start()
	defer server.Close()
	// A read timeout longer than the wait below, so that only Close can close
	// the idle connection in time.
	client := dialFakeNamenode(t, ClientOptions{KMSTimeout: time.Minute})
	client.defaults = &hdfs.FsServerDefaultsProto{KeyProviderUri: proto.String(kmsProvider(server, "127.0.0.1"))}
	_, err := client.kmsGetKey(testFileEncryptionInfo())
	require.NoError(t, err)

	client.Close()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the KMS connection was not closed")
	}
}

// A KMS that accepts the connection and never answers the TLS handshake.
func TestKMSTimeoutCoversTLSHandshake(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	go func() {
		var conns []net.Conn
		defer func() {
			for _, conn := range conns {
				conn.Close()
			}
		}()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conns = append(conns, conn)
		}
	}()
	client := kmsClient(t, "kms://https@"+listener.Addr().String()+"/kms")

	done := make(chan error, 1)
	go func() {
		_, err := client.kmsGetKey(testFileEncryptionInfo())
		done <- err
	}()
	select {
	case err := <-done:
		assert.Error(t, err)
	case <-time.After(testKMSTimeout + 2*time.Second):
		t.Fatal("the KMS call did not time out")
	}
}

func TestKMSFailsOverFromStalledHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "127.0.0.1:") {
			stall(r)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeKMSKey(w)
	}))
	defer server.Close()
	client := kmsClient(t, kmsProvider(server, "127.0.0.1", "localhost"))

	// The hosts are tried in random order; eight tries try the stalled one
	// first with probability 255/256.
	for i := 0; i < 8; i++ {
		start := time.Now()
		enc, err := client.kmsGetKey(testFileEncryptionInfo())
		require.NoError(t, err)
		assert.Equal(t, []byte("0123456789abcdef"), enc.key)
		assert.Less(t, time.Since(start), testKMSTimeout+2*time.Second)
	}
}

func TestKMSResponseLimit(t *testing.T) {
	for _, size := range []int{maxKMSResponseLength, maxKMSResponseLength + 1} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(strings.Repeat(" ", size)))
		}))
		client := kmsClient(t, kmsProvider(server, "127.0.0.1"))

		body, status, err := client.kmsRequest(server.URL, nil)
		if size <= maxKMSResponseLength {
			assert.NoError(t, err)
			assert.Equal(t, http.StatusOK, status)
			assert.Len(t, body, size)
		} else {
			assert.Error(t, err)
		}
		server.Close()
	}
}
