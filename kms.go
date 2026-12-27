package hdfs

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"math"
	"math/rand"
	"net"
	"os"
	"strconv"

	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pkg/errors"

	hdfs "github.com/colinmarc/hdfs/v2/internal/protocol/hadoop_hdfs"
	"github.com/jcmturner/gokrb5/v8/spnego"
)

const (
	kmsSchemeHTTP  = "kms://http@"
	kmsSchemeHTTPS = "kms://https@"

	// DefaultKMSTimeout is the Java client's default for
	// hadoop.security.kms.client.timeout.
	DefaultKMSTimeout = 60 * time.Second

	// maxKMSResponseLength bounds a KMS response, which holds one key or one
	// error message.
	maxKMSResponseLength = 1 << 20
)

// kmsTimeout returns the KMS connect and read timeout for
// ClientOptions.KMSTimeout, where zero means none.
func kmsTimeout(configured time.Duration) time.Duration {
	if configured == 0 {
		return DefaultKMSTimeout
	}
	if configured < 0 {
		return 0
	}
	return configured
}

// kmsTimeoutFromConf reads hadoop.security.kms.client.timeout as the Java
// client's Configuration.getInt does: seconds, decimal or 0x hex, trimmed of
// spaces and control characters. The Java client fails every KMS call when
// the value is not an int, or when in milliseconds it is negative or overflows
// an int; so does this client. Zero waits indefinitely.
func kmsTimeoutFromConf(value string) (time.Duration, error) {
	digits := strings.TrimFunc(value, func(r rune) bool { return r <= ' ' })
	sign, base := "", 10
	if strings.HasPrefix(digits, "-") {
		sign, digits = "-", digits[1:]
	}
	if strings.HasPrefix(digits, "0x") || strings.HasPrefix(digits, "0X") {
		digits, base = digits[2:], 16
	}
	seconds, err := strconv.ParseInt(sign+digits, base, 32)
	if err != nil || seconds < 0 || seconds > math.MaxInt32/1000 {
		return 0, fmt.Errorf("invalid hadoop.security.kms.client.timeout: %q", value)
	}
	if seconds == 0 {
		return -1, nil
	}
	return time.Duration(seconds) * time.Second, nil
}

// newKMSHTTPClient returns the HTTP client for KMS calls, with the timeouts of
// the Java client's KMSClientProvider: connecting, and each read on a
// connection, fail once they wait longer than kmsTimeout(options.KMSTimeout),
// and a request as a whole has no limit.
//
// With options.TLS, HTTPS connections trust options.RootCABundle on top of
// the roots trusted already, present options.ClientCertificate to a KMS that
// asks for a certificate, and verify the server against the host name in the
// request. A bundle that cannot be used fails every HTTPS connection with the
// reason; a plain HTTP KMS is served regardless.
func newKMSHTTPClient(jar http.CookieJar, options ClientOptions) *http.Client {
	timeout := kmsTimeout(options.KMSTimeout)

	// http.DefaultTransport's settings, such as a proxy or TLS roots an
	// application set on it.
	var transport *http.Transport
	if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = defaultTransport.Clone()
	} else {
		transport = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}

	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err != nil || timeout == 0 {
			return conn, err
		}
		return &readTimeoutConn{Conn: conn, timeout: timeout}, nil
	}
	// HTTPS connections take the dialer above too, not TLS dial hooks set on
	// http.DefaultTransport, so that its timeouts apply, and the TLS
	// handshake's reads have the read timeout, as in Java.
	transport.DialTLSContext = nil
	transport.DialTLS = nil
	transport.TLSHandshakeTimeout = 0

	// Connections stay on HTTP/1.1, which the Java client's HttpURLConnection
	// speaks: no h2 in the TLS handshake and no HTTP/2 round tripper.
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if transport.TLSClientConfig != nil {
		transport.TLSClientConfig.NextProtos = nil
	}

	if options.TLS {
		if err := setKMSClientTLS(transport, options); err != nil {
			transport.DialTLSContext = func(context.Context, string, string) (net.Conn, error) {
				return nil, err
			}
		}
	}
	return &http.Client{Jar: jar, Transport: transport}
}

func setKMSClientTLS(transport *http.Transport, options ClientOptions) error {
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	config := transport.TLSClientConfig

	// The client identifies itself to this server, so the server is always
	// verified, against the host of each request, whatever
	// http.DefaultTransport sets.
	config.InsecureSkipVerify = false
	config.ServerName = ""

	// Read on each handshake, so that a renewed certificate is used without
	// a new client.
	config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		cert, err := tls.LoadX509KeyPair(options.ClientCertificate, options.ClientKey)
		if err != nil {
			return nil, fmt.Errorf("loading client certificate %s and key %s: %w",
				options.ClientCertificate, options.ClientKey, err)
		}
		return &cert, nil
	}
	// A resumed session skips the certificate request, and would keep the
	// certificate of the session it resumes.
	config.ClientSessionCache = nil

	bundle, err := os.ReadFile(options.RootCABundle)
	if err != nil {
		return fmt.Errorf("reading root CA bundle: %w", err)
	}
	roots := config.RootCAs
	if roots != nil {
		roots = roots.Clone()
	} else if roots, err = x509.SystemCertPool(); err != nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM(bundle) {
		return fmt.Errorf("no certificate in root CA bundle %s", options.RootCABundle)
	}
	config.RootCAs = roots
	return nil
}

// readTimeoutConn fails a read that waits longer than timeout for data, as a
// socket read timeout does.
type readTimeoutConn struct {
	net.Conn
	timeout time.Duration
}

func (c *readTimeoutConn) Read(b []byte) (int, error) {
	if err := c.Conn.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
		return 0, err
	}
	return c.Conn.Read(b)
}

// Write restarts the read timeout as well: the transport keeps a read pending
// on an idle connection, and the reply to a request reusing it gets the whole
// timeout.
func (c *readTimeoutConn) Write(b []byte) (int, error) {
	if err := c.Conn.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
		return 0, err
	}
	return c.Conn.Write(b)
}

func (c *Client) kmsAuth(url string) error {
	if c.options.KerberosClient == nil {
		url += ("&user.name=" + c.options.User)
	}

	req, err := http.NewRequest("OPTIONS", url, nil)
	if err != nil {
		return err
	}

	var resp *http.Response
	if c.options.KerberosClient != nil {
		kHttp := spnego.NewClient(c.options.KerberosClient, c.http, "")
		resp, err = kHttp.Do(req)
	} else {
		resp, err = c.http.Do(req)
	}
	if err != nil {
		return err
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.Printf("warning: failed to close response body: %v", err)
		}
	}()

	if resp.StatusCode != 200 {
		return fmt.Errorf("bad kms auth status: %v", resp.StatusCode)
	}
	return nil
}

// parse uri like kms://https@kms01.example.com;kms02.example.com:9600/kms
func kmsParseProviderUri(uri string) ([]string, error) {
	original_uri := uri

	if uri == "" {
		return nil, errors.New("KeyProviderUri empty. not configured on server ?")
	}

	var urls []string
	var proto string
	if strings.HasPrefix(uri, kmsSchemeHTTPS) {
		proto = "https://"
		uri = uri[len(kmsSchemeHTTPS):]
	}
	if proto == "" && strings.HasPrefix(uri, kmsSchemeHTTP) {
		proto = "http://"
		uri = uri[len(kmsSchemeHTTP):]
	}
	if proto == "" {
		return nil, fmt.Errorf("not supported uri %v", original_uri)
	}

	port := ":9600" // default kms port
	path := ""      // default path

	parts := strings.Split(uri, ";")
	for i, s := range parts {
		path_index := strings.Index(s, "/")
		if path_index > -1 {
			path = s[path_index:]
			s = s[:path_index]
		}
		port_index := strings.Index(s, ":")
		if port_index > -1 {
			port = s[port_index:]
			s = s[:port_index]
		}
		if (path_index > -1 || port_index > -1) && i+1 != len(parts) {
			return nil, fmt.Errorf("bad uri: %v", original_uri)
		}
		urls = append(urls, proto+s)
	}

	for i := range urls {
		urls[i] += port
		urls[i] += path
	}

	return urls, nil
}

// kmsUrl parse KeyProviderUri to list of URL's
func (c *Client) kmsUrl(einfo *hdfs.FileEncryptionInfoProto) ([]string, error) {
	defaults, err := c.fetchDefaults()
	if err != nil {
		return nil, err
	}

	urls, err := kmsParseProviderUri(defaults.GetKeyProviderUri())
	if err != nil {
		return nil, err
	}

	// Reorder urls. Simple method to round robin calls across em.
	rand.Shuffle(len(urls), func(i, j int) { urls[i], urls[j] = urls[j], urls[i] })

	for i := range urls {
		urls[i] = urls[i] + "/v1/keyversion/" + url.QueryEscape(*einfo.EzKeyVersionName) + "/_eek?eek_op=decrypt"
	}

	return urls, nil
}

func (c *Client) kmsRequest(url string, requestBody []byte) ([]byte, int, error) {
	resp, err := c.http.Post(url, "application/json", bytes.NewBuffer(requestBody))
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.Printf("warning: failed to close response body: %v", err)
		}
	}()

	var responseBody []byte
	responseBody, err = io.ReadAll(io.LimitReader(resp.Body, maxKMSResponseLength+1))
	if err != nil {
		return nil, 0, err
	}
	if len(responseBody) > maxKMSResponseLength {
		return nil, 0, fmt.Errorf("KMS response exceeds %d bytes", maxKMSResponseLength)
	}

	return responseBody, resp.StatusCode, nil
}

func (c *Client) kmsDecrypt(url string, requestBody []byte) ([]byte, error) {
	responseBody, statusCode, err := c.kmsRequest(url, requestBody)
	if err != nil {
		return nil, err
	}

	if statusCode == 401 {
		err = c.kmsAuth(url)
		if err != nil {
			return nil, err
		}
		// retry with cookie
		responseBody, statusCode, err = c.kmsRequest(url, requestBody)
		if err != nil {
			return nil, err
		}
	}

	if statusCode != 200 {
		// On error, kms respond with error message in JSON object.
		type Exception struct {
			RemoteException struct {
				Message string `json:"message"`
			}
		}
		var kmsException Exception
		if err = json.Unmarshal(responseBody, &kmsException); err == nil && kmsException.RemoteException.Message != "" {
			errorMessage := kmsException.RemoteException.Message
			err = errors.New(errorMessage)
		} else {
			err = fmt.Errorf("unexpected response code from KMS: %v", statusCode)
		}
		return nil, err
	}

	type KmsRespose struct {
		Key string `json:"material"`
	}
	var kmsResponseJson KmsRespose
	if err = json.Unmarshal(responseBody, &kmsResponseJson); err != nil {
		return nil, err
	}

	var key []byte
	key, err = base64.RawURLEncoding.DecodeString(kmsResponseJson.Key)
	if err != nil {
		return nil, err
	}
	if len(key) != aes.BlockSize {
		return nil, fmt.Errorf("unexpected key size from KMS: %v", len(key))
	}

	return key, nil
}

func (c *Client) kmsGetKey(einfo *hdfs.FileEncryptionInfoProto) (*transparentEncryptionInfo, error) {
	if c.options.kmsTimeoutErr != nil {
		return nil, c.options.kmsTimeoutErr
	}
	if einfo.GetCryptoProtocolVersion() != hdfs.CryptoProtocolVersionProto_ENCRYPTION_ZONES {
		return nil, fmt.Errorf("not supported CryptoProtocolVersion %v", einfo.CryptoProtocolVersion)
	}
	if einfo.GetSuite() != hdfs.CipherSuiteProto_AES_CTR_NOPADDING {
		return nil, fmt.Errorf("not supported CipherSuiteProto %v", einfo.Suite)
	}

	urls, err := c.kmsUrl(einfo)
	if err != nil {
		return nil, errors.Wrap(err, "fail to get KMS address")
	}

	requestBody, err := json.Marshal(map[string]string{
		"material": base64.URLEncoding.EncodeToString(einfo.Key),
		"iv":       base64.URLEncoding.EncodeToString(einfo.Iv),
		"name":     *einfo.KeyName})
	if err != nil {
		return nil, err
	}

	var key []byte
	for _, kmsUrl := range urls {
		key, err = c.kmsDecrypt(kmsUrl, requestBody)
		if err == nil {
			break
		}
	}

	if err != nil {
		return nil, errors.Wrap(err, "kms")
	}

	return &transparentEncryptionInfo{
		key: key,
		iv:  einfo.Iv,
	}, nil
}
