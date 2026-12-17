package hdfs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	hdfs "github.com/colinmarc/hdfs/v2/internal/protocol/hadoop_hdfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// testCert is a certificate with its key and the chain below the root that
// signed it, leaf first.
type testCert struct {
	cert  *x509.Certificate
	key   *ecdsa.PrivateKey
	chain [][]byte
}

var testCertSerial int64

// newTestCert issues a certificate from template, signed by parent, or by
// itself when parent is nil.
func newTestCert(t *testing.T, template x509.Certificate, parent *testCert) *testCert {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	testCertSerial++
	template.SerialNumber = big.NewInt(testCertSerial)
	template.NotBefore = time.Now().Add(-time.Hour)
	template.NotAfter = time.Now().Add(time.Hour)

	signer, signerKey := &template, key
	var chain [][]byte
	if parent != nil {
		signer, signerKey = parent.cert, parent.key
		// A root is not part of the chain a peer sends.
		if parent.cert.Subject.String() != parent.cert.Issuer.String() {
			chain = parent.chain
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, signer, &key.PublicKey, signerKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCert{cert: cert, key: key, chain: append([][]byte{der}, chain...)}
}

func newTestCA(t *testing.T, name string, parent *testCert) *testCert {
	return newTestCert(t, x509.Certificate{
		Subject:               pkix.Name{CommonName: name},
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}, parent)
}

func newTestServerCert(t *testing.T, ca *testCert, dnsNames []string, ips ...net.IP) *testCert {
	return newTestCert(t, x509.Certificate{
		Subject:     pkix.Name{CommonName: "kms"},
		DNSNames:    dnsNames,
		IPAddresses: ips,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca)
}

func newTestClientCert(t *testing.T, ca *testCert, user string) *testCert {
	return newTestCert(t, x509.Certificate{
		Subject:     pkix.Name{CommonName: user},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca)
}

func (c *testCert) tlsCertificate() tls.Certificate {
	return tls.Certificate{Certificate: c.chain, PrivateKey: c.key}
}

func (c *testCert) pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(c.cert)
	return pool
}

func (c *testCert) writeChain(t *testing.T, path string) {
	var out []byte
	for _, der := range c.chain {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	require.NoError(t, os.WriteFile(path, out, 0600))
}

func (c *testCert) writeKey(t *testing.T, path string) {
	der, err := x509.MarshalPKCS8PrivateKey(c.key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600))
}

// kmsTLSFixture is a Hopsworks-like PKI: a root, an intermediate that issues
// the client certificates, and the three files a client is configured with.
type kmsTLSFixture struct {
	root, intermediate *testCert
	options            ClientOptions
}

func newKMSTLSFixture(t *testing.T) *kmsTLSFixture {
	dir := t.TempDir()
	f := &kmsTLSFixture{root: newTestCA(t, "root", nil)}
	f.intermediate = newTestCA(t, "intermediate", f.root)
	f.options = ClientOptions{
		User:              "test",
		KMSTimeout:        testKMSTimeout,
		TLS:               true,
		RootCABundle:      filepath.Join(dir, "root_ca.pem"),
		ClientCertificate: filepath.Join(dir, "certificate_bundle.pem"),
		ClientKey:         filepath.Join(dir, "priv.pem"),
	}
	f.root.writeChain(t, f.options.RootCABundle)
	f.setClientCert(t, newTestClientCert(t, f.intermediate, "test"))
	return f
}

func (f *kmsTLSFixture) setClientCert(t *testing.T, cert *testCert) {
	cert.writeChain(t, f.options.ClientCertificate)
	cert.writeKey(t, f.options.ClientKey)
}

// kmsServer starts a KMS on 127.0.0.1 that presents cert and, like a KMS
// whose truststore holds the root alone, requires a client certificate that
// chains to it. It returns the server and the certificates of each request's
// client, which it also hands to handler.
func (f *kmsTLSFixture) kmsServer(t *testing.T, cert *testCert, handler http.HandlerFunc) (*httptest.Server, func() [][]*x509.Certificate) {
	var mu sync.Mutex
	var peers [][]*x509.Certificate
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		peers = append(peers, r.TLS.PeerCertificates)
		mu.Unlock()
		handler(w, r)
	}))
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{cert.tlsCertificate()},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    f.root.pool(),
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, func() [][]*x509.Certificate {
		mu.Lock()
		defer mu.Unlock()
		return peers
	}
}

func (f *kmsTLSFixture) localhostCert(t *testing.T) *testCert {
	return newTestServerCert(t, f.root, []string{"localhost"}, net.IPv4(127, 0, 0, 1))
}

// tlsKMSClient returns a client for KMS calls only, with no namenode: with
// TLS set, NewClient dials the namenode over TLS.
func tlsKMSClient(t *testing.T, options ClientOptions, providerURI string) *Client {
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	httpClient, tlsErr := newKMSHTTPClient(jar, options)
	t.Cleanup(httpClient.CloseIdleConnections)
	return &Client{
		options:   options,
		http:      httpClient,
		kmsTLSErr: tlsErr,
		defaults:  &hdfs.FsServerDefaultsProto{KeyProviderUri: proto.String(providerURI)},
	}
}

func httpsKMSProvider(server *httptest.Server, host string) string {
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	return "kms://https@" + host + ":" + port + "/kms"
}

func serveKMSKey(w http.ResponseWriter, r *http.Request) {
	writeKMSKey(w)
}

func TestKMSPresentsClientCertificate(t *testing.T) {
	f := newKMSTLSFixture(t)
	server, peers := f.kmsServer(t, f.localhostCert(t), serveKMSKey)

	for _, host := range []string{"127.0.0.1", "localhost"} {
		client := tlsKMSClient(t, f.options, httpsKMSProvider(server, host))
		enc, err := client.kmsGetKey(testFileEncryptionInfo())
		require.NoError(t, err, host)
		assert.Equal(t, []byte("0123456789abcdef"), enc.key)
	}

	for _, chain := range peers() {
		require.Len(t, chain, 2, "the client sends its certificate and the intermediate")
		assert.Equal(t, "test", chain[0].Subject.CommonName)
		assert.Equal(t, "intermediate", chain[1].Subject.CommonName)
	}
}

func TestKMSUsesRenewedClientCertificate(t *testing.T) {
	f := newKMSTLSFixture(t)
	server, peers := f.kmsServer(t, f.localhostCert(t), serveKMSKey)
	client := tlsKMSClient(t, f.options, httpsKMSProvider(server, "127.0.0.1"))

	_, err := client.kmsGetKey(testFileEncryptionInfo())
	require.NoError(t, err)

	renewed := newTestClientCert(t, f.intermediate, "test")
	f.setClientCert(t, renewed)
	client.http.CloseIdleConnections()
	_, err = client.kmsGetKey(testFileEncryptionInfo())
	require.NoError(t, err)

	seen := peers()
	require.Len(t, seen, 2)
	assert.NotEqual(t, renewed.cert.SerialNumber, seen[0][0].SerialNumber)
	assert.Equal(t, renewed.cert.SerialNumber, seen[1][0].SerialNumber)
}

func TestKMSVerifiesServerName(t *testing.T) {
	f := newKMSTLSFixture(t)
	elsewhere := newTestServerCert(t, f.root, []string{"kms.example.com"}, net.IPv4(192, 0, 2, 1))
	server, _ := f.kmsServer(t, elsewhere, serveKMSKey)

	for _, host := range []string{"127.0.0.1", "localhost"} {
		client := tlsKMSClient(t, f.options, httpsKMSProvider(server, host))
		_, err := client.kmsGetKey(testFileEncryptionInfo())
		var nameErr x509.HostnameError
		assert.True(t, errors.As(err, &nameErr), "%s: %v", host, err)
	}
}

func TestKMSRejectsUnknownAuthority(t *testing.T) {
	f := newKMSTLSFixture(t)
	other := newTestCA(t, "another root", nil)
	server, _ := f.kmsServer(t, newTestServerCert(t, other, nil, net.IPv4(127, 0, 0, 1)), serveKMSKey)
	client := tlsKMSClient(t, f.options, httpsKMSProvider(server, "127.0.0.1"))

	_, err := client.kmsGetKey(testFileEncryptionInfo())
	var authorityErr x509.UnknownAuthorityError
	assert.True(t, errors.As(err, &authorityErr), "%v", err)
}

// A root CA bundle that cannot be used fails the calls to an HTTPS KMS, and
// only those.
func TestKMSUnusableRootCABundle(t *testing.T) {
	f := newKMSTLSFixture(t)
	httpsServer, _ := f.kmsServer(t, f.localhostCert(t), serveKMSKey)
	httpServer := httptest.NewServer(http.HandlerFunc(serveKMSKey))
	defer httpServer.Close()

	empty := filepath.Join(t.TempDir(), "empty.pem")
	require.NoError(t, os.WriteFile(empty, []byte("no certificate here"), 0600))
	missing := filepath.Join(t.TempDir(), "missing.pem")

	for _, bundle := range []string{empty, missing} {
		options := f.options
		options.RootCABundle = bundle

		client := tlsKMSClient(t, options, httpsKMSProvider(httpsServer, "127.0.0.1"))
		_, err := client.kmsGetKey(testFileEncryptionInfo())
		require.Error(t, err)
		assert.Contains(t, err.Error(), bundle)

		client = tlsKMSClient(t, options, kmsProvider(httpServer, "127.0.0.1"))
		_, err = client.kmsGetKey(testFileEncryptionInfo())
		assert.NoError(t, err)
	}
}

func TestKMSMismatchedClientKey(t *testing.T) {
	f := newKMSTLSFixture(t)
	server, _ := f.kmsServer(t, f.localhostCert(t), serveKMSKey)
	newTestClientCert(t, f.intermediate, "test").writeKey(t, f.options.ClientKey)
	client := tlsKMSClient(t, f.options, httpsKMSProvider(server, "127.0.0.1"))

	_, err := client.kmsGetKey(testFileEncryptionInfo())
	require.Error(t, err)
	assert.Contains(t, err.Error(), f.options.ClientCertificate)
	assert.Contains(t, err.Error(), f.options.ClientKey)
}

// A KMS whose certificate is from a root the application set on
// http.DefaultTransport stays trusted when the client has a CA bundle.
func TestKMSKeepsDefaultTransportRoots(t *testing.T) {
	f := newKMSTLSFixture(t)
	public := newTestCA(t, "public root", nil)
	server, _ := f.kmsServer(t, newTestServerCert(t, public, nil, net.IPv4(127, 0, 0, 1)), serveKMSKey)

	defaultTransport := http.DefaultTransport.(*http.Transport)
	orig := defaultTransport.TLSClientConfig
	t.Cleanup(func() { defaultTransport.TLSClientConfig = orig })
	defaultTransport.TLSClientConfig = &tls.Config{RootCAs: public.pool()}

	client := tlsKMSClient(t, f.options, httpsKMSProvider(server, "127.0.0.1"))
	_, err := client.kmsGetKey(testFileEncryptionInfo())
	assert.NoError(t, err)
}

// A KMS that also wants its authentication cookie gets the OPTIONS call and
// the retry over the same certificate-authenticated transport.
func TestKMSAuthRetryOverTLS(t *testing.T) {
	f := newKMSTLSFixture(t)
	var mu sync.Mutex
	var methods []string
	server, peers := f.kmsServer(t, f.localhostCert(t), func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		if r.Method == http.MethodOptions {
			assert.Equal(t, "test", r.URL.Query().Get("user.name"))
			http.SetCookie(w, &http.Cookie{Name: "hadoop.auth", Value: "token", Path: "/"})
			return
		}
		if _, err := r.Cookie("hadoop.auth"); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		writeKMSKey(w)
	})
	client := tlsKMSClient(t, f.options, httpsKMSProvider(server, "127.0.0.1"))

	enc, err := client.kmsGetKey(testFileEncryptionInfo())
	require.NoError(t, err)
	assert.Equal(t, []byte("0123456789abcdef"), enc.key)
	assert.Equal(t, []string{"POST", "OPTIONS", "POST"}, methods)
	for _, chain := range peers() {
		require.NotEmpty(t, chain)
		assert.Equal(t, "test", chain[0].Subject.CommonName)
	}
}

// NewClient gives the KMS client the certificates it gives the namenode
// connection.
func TestNewClientPassesTLSOptionsToKMS(t *testing.T) {
	f := newKMSTLSFixture(t)
	server, peers := f.kmsServer(t, f.localhostCert(t), serveKMSKey)

	nn := &fakeNamenode{t: t, replies: map[string]fakeReply{
		"getActiveNamenodesForClient": {exception: javaIOException},
		"getNNEpochMS":                {exception: javaIOException},
	}}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{f.localhostCert(t).tlsCertificate()},
	})
	require.NoError(t, err)
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go nn.serve(conn)
		}
	}()

	options := f.options
	options.Addresses = []string{listener.Addr().String()}
	client, err := NewClient(options)
	require.NoError(t, err)
	defer client.Close()
	client.defaults = &hdfs.FsServerDefaultsProto{KeyProviderUri: proto.String(httpsKMSProvider(server, "127.0.0.1"))}

	_, err = client.kmsGetKey(testFileEncryptionInfo())
	require.NoError(t, err)
	require.Len(t, peers(), 1)
	assert.Equal(t, "test", peers()[0][0].Subject.CommonName)
}
