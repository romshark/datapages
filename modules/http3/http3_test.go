package http3_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	quichttp3 "github.com/quic-go/quic-go/http3"
	"github.com/stretchr/testify/require"

	"github.com/romshark/datapages"
	"github.com/romshark/datapages/modules/http3"
	"github.com/romshark/datapages/runtime/httpserve"
)

// TestNew tests which ports New accepts.
func TestNew(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		port    int
		wantErr string
	}{
		"zero":     {port: 0},
		"443":      {port: 443},
		"highest":  {port: 65535},
		"negative": {port: -1, wantErr: "port (-1) must be from 0 to 65535"},
		"too high": {port: 65536, wantErr: "port (65536) must be from 0 to 65535"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, err := http3.New(http3.Config{Port: tc.port})
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.Nil(t, s)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, s)
		})
	}
}

// TestAltSvc tests that Config.Port replaces the announced port.
func TestAltSvc(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		conf http3.Config
		want string
	}{
		"bound port":      {conf: http3.Config{}, want: `h3=":8443"; ma=86400`},
		"configured port": {conf: http3.Config{Port: 443}, want: `h3=":443"; ma=86400`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, err := http3.New(tc.conf)
			require.NoError(t, err)
			require.Equal(t, tc.want, s.AltSvc(8443))
		})
	}
}

// TestCoreServesHTTP3 tests Alt-Svc over TCP, a request and a flushed SSE
// event over HTTP/3, and shutdown of a core with [datapages.WithHTTP3].
func TestCoreServesHTTP3(t *testing.T) {
	t.Parallel()

	cert := newCert(t)
	certFile, keyFile := cert.writeFiles(t)
	h3, err := http3.New(http3.Config{})
	require.NoError(t, err)
	c, err := httpserve.NewCore(datapages.ServerConfig{
		Logger: slog.New(slog.DiscardHandler),
		HTTP3:  h3,
	}, "")
	require.NoError(t, err)
	c.Mux().HandleFunc("/proto/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	})
	c.Mux().HandleFunc("/stream/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 1\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-c.ShutdownCh():
		case <-r.Context().Done():
		}
	})
	c.Build()

	done := make(chan error, 1)
	go func() {
		done <- c.ListenAndServeTLS(t.Context(), "127.0.0.1:0", certFile, keyFile)
	}()
	addr := awaitAddr(t, c, done)
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)

	tcp := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: cert.clientConfig()},
	}
	resp := awaitGET(t, tcp, "https://"+addr+"/proto/")
	require.Equal(t, "HTTP/1.1", readAll(t, resp))
	require.Equal(t, []string{`h3=":` + port + `"; ma=86400`},
		resp.Header.Values("Alt-Svc"))

	quic := newQUICClient(t, cert)
	resp = awaitGET(t, quic, "https://"+addr+"/proto/")
	require.Equal(t, "HTTP/3.0", readAll(t, resp))
	require.Empty(t, resp.Header.Values("Alt-Svc"))

	resp, err = quic.Get("https://" + addr + "/stream/")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	stream := bufio.NewReader(resp.Body)
	event, err := stream.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "data: 1\n", event)

	// Shutdown waits for the client to close the connection,
	// which it does after GOAWAY once the stream is read.
	streamEnd := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, stream)
		streamEnd <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, c.Shutdown(ctx))
	require.NoError(t, <-streamEnd, "the stream did not end cleanly")
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("ListenAndServeTLS did not return after Shutdown")
	}
}

// TestServeRequestContext tests that HTTP/3 requests carry the context values
// of TCP requests.
func TestServeRequestContext(t *testing.T) {
	t.Parallel()

	type key struct{}
	srv := &http.Server{BaseContext: func(net.Listener) context.Context {
		return context.WithValue(context.Background(), key{}, "base")
	}}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		_, _ = fmt.Fprint(
			w,
			ctx.Value(key{}), " ",
			ctx.Value(http.ServerContextKey) == srv, " ",
			ctx.Value(http.LocalAddrContextKey),
		)
	})
	addr := serve(t, mustNew(t), srv)

	resp := awaitGET(t, newQUICClient(t, serverCert(t, srv)), "https://"+addr+"/")
	require.Equal(t, "base true "+addr, readAll(t, resp))
}

// TestServeReadTimeout tests that ReadTimeout limits reading an HTTP/3 request body.
func TestServeReadTimeout(t *testing.T) {
	t.Parallel()

	readErr := make(chan error, 1)
	srv := &http.Server{
		ReadTimeout: 100 * time.Millisecond,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				return
			}
			_, err := io.ReadAll(r.Body)
			readErr <- err
			w.WriteHeader(http.StatusRequestTimeout)
		}),
	}
	addr := serve(t, mustNew(t), srv)
	client := newQUICClient(t, serverCert(t, srv))
	_ = readAll(t, awaitGET(t, client, "https://"+addr+"/"))

	body, stall := io.Pipe()
	defer func() { _ = stall.Close() }()
	req, err := http.NewRequestWithContext(
		t.Context(), http.MethodPost, "https://"+addr+"/", body,
	)
	require.NoError(t, err)
	go func() {
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case err := <-readErr:
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("reading the body did not time out")
	}
}

// TestShutdownBeforeServe tests that Serve
// after Shutdown returns [http.ErrServerClosed].
func TestShutdownBeforeServe(t *testing.T) {
	t.Parallel()

	s := mustNew(t)
	require.NoError(t, s.Shutdown(t.Context()))
	conn := listenUDP(t)
	err := s.Serve(conn, &http.Server{}, newCert(t).serverConfig(), slog.New(slog.DiscardHandler))
	require.ErrorIs(t, err, http.ErrServerClosed)
}

// TestServeTwice tests that a 2nd Serve fails.
func TestServeTwice(t *testing.T) {
	t.Parallel()

	srv := &http.Server{Handler: http.NotFoundHandler()}
	s := mustNew(t)
	addr := serve(t, s, srv)
	_ = readAll(t, awaitGET(t, newQUICClient(t, serverCert(t, srv)), "https://"+addr+"/"))

	err := s.Serve(listenUDP(t), srv, srv.TLSConfig, slog.New(slog.DiscardHandler))
	require.EqualError(t, err, "http3: Serve called more than once")
}

// TestShutdownDeadline tests that Shutdown returns at its deadline while a
// handler that ignores its context still runs.
func TestShutdownDeadline(t *testing.T) {
	t.Parallel()

	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hold" {
			return
		}
		close(entered)
		<-release
	})}
	s := mustNew(t)
	addr := serve(t, s, srv)
	client := newQUICClient(t, serverCert(t, srv))
	_ = readAll(t, awaitGET(t, client, "https://"+addr+"/"))
	go func() {
		resp, err := client.Get("https://" + addr + "/hold")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler was never reached")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.ErrorIs(t, s.Shutdown(ctx), context.DeadlineExceeded)
	require.Less(t, time.Since(start), 3*time.Second)
}

func mustNew(t *testing.T) *http3.Server {
	t.Helper()
	s, err := http3.New(http3.Config{})
	require.NoError(t, err)
	return s
}

// serve runs s on 127.0.0.1 with a new certificate in srv.TLSConfig and
// returns the address. Cleanup shuts s down.
func serve(t *testing.T, s *http3.Server, srv *http.Server) string {
	t.Helper()
	srv.TLSConfig = newCert(t).serverConfig()
	conn := listenUDP(t)
	done := make(chan error, 1)
	go func() {
		done <- s.Serve(conn, srv, srv.TLSConfig, slog.New(slog.DiscardHandler))
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		select {
		case err := <-done:
			require.ErrorIs(t, err, http.ErrServerClosed)
		case <-time.After(5 * time.Second):
			t.Error("Serve did not return after Shutdown")
		}
	})
	return conn.LocalAddr().String()
}

func listenUDP(t *testing.T) net.PacketConn {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// awaitAddr returns the address the core bound.
func awaitAddr(t *testing.T, c *httpserve.Core, done <-chan error) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if addr := c.Addr(); addr != "" {
			return addr
		}
		select {
		case err := <-done:
			t.Fatalf("the core stopped before binding: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the core never bound an address")
		}
		time.Sleep(time.Millisecond)
	}
}

// awaitGET retries until the server reads its socket, which is bound first.
func awaitGET(t *testing.T, client *http.Client, target string) *http.Response {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(target)
		if err == nil {
			require.Equal(t, http.StatusOK, resp.StatusCode)
			return resp
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET %s: %v", target, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

func newQUICClient(t *testing.T, cert testCert) *http.Client {
	t.Helper()
	tr := &quichttp3.Transport{TLSClientConfig: cert.clientConfig()}
	t.Cleanup(func() { _ = tr.Close() })
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}
}

// testCert is a self-signed certificate for 127.0.0.1.
type testCert struct {
	leaf *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newCert(t *testing.T) testCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return testCert{leaf: leaf, key: key}
}

// serverCert returns the certificate [serve] stored in srv.TLSConfig.
func serverCert(t *testing.T, srv *http.Server) testCert {
	t.Helper()
	c := srv.TLSConfig.Certificates[0]
	return testCert{leaf: c.Leaf, key: c.PrivateKey.(*ecdsa.PrivateKey)}
}

func (c testCert) serverConfig() *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{c.leaf.Raw}, PrivateKey: c.key, Leaf: c.leaf,
	}}}
}

func (c testCert) clientConfig() *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(c.leaf)
	return &tls.Config{RootCAs: pool}
}

func (c testCert) writeFiles(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	keyDER, err := x509.MarshalECPrivateKey(c.key)
	require.NoError(t, err)
	dir := t.TempDir()
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	for path, block := range map[string]*pem.Block{
		certFile: {Type: "CERTIFICATE", Bytes: c.leaf.Raw},
		keyFile:  {Type: "EC PRIVATE KEY", Bytes: keyDER},
	} {
		require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(block), 0o600))
	}
	return certFile, keyFile
}
