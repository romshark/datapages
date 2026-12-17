// Tests the HTTP/3 integration of [httpserve.Core] with a fake server.
// modules/http3 tests QUIC itself.

package httpserve_test

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/romshark/datapages"
	"github.com/romshark/datapages/runtime/httpserve"
)

// fakeHTTP3 records what the core passes to Serve and blocks Serve until Shutdown.
type fakeHTTP3 struct {
	served      chan fakeServe
	stop        chan struct{}
	stopOnce    sync.Once
	shutdowns   atomic.Int32
	shutdownErr error
}

type fakeServe struct {
	conn    net.PacketConn
	srv     *http.Server
	tlsConf *tls.Config
}

func newFakeHTTP3() *fakeHTTP3 {
	return &fakeHTTP3{served: make(chan fakeServe, 1), stop: make(chan struct{})}
}

func (f *fakeHTTP3) Serve(
	conn net.PacketConn, srv *http.Server, tlsConf *tls.Config, _ *slog.Logger,
) error {
	f.served <- fakeServe{conn: conn, srv: srv, tlsConf: tlsConf}
	<-f.stop
	return http.ErrServerClosed
}

func (f *fakeHTTP3) Shutdown(context.Context) error {
	f.shutdowns.Add(1)
	f.stopOnce.Do(func() { close(f.stop) })
	return f.shutdownErr
}

func (f *fakeHTTP3) AltSvc(port int) string {
	return `h3=":` + strconv.Itoa(port) + `"`
}

func (f *fakeHTTP3) awaitServe(t *testing.T) fakeServe {
	t.Helper()
	select {
	case s := <-f.served:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("the core never called Serve of the HTTP/3 server")
		return fakeServe{}
	}
}

// TestListenAndServeRefusesHTTP3 tests that ListenAndServe fails without
// binding when HTTP/3 is configured.
func TestListenAndServeRefusesHTTP3(t *testing.T) {
	t.Parallel()

	h3 := newFakeHTTP3()
	c := mustCore(t, datapages.ServerConfig{HTTP3: h3}, "")
	c.Build()

	err := c.ListenAndServe(t.Context(), "127.0.0.1:0")
	require.EqualError(t, err, "HTTP/3 requires ListenAndServeTLS")
	require.Empty(t, c.Addr())
	require.Empty(t, h3.served)
}

// TestListenAndServeTLSHTTP3 tests that ListenAndServeTLS serves HTTP/3 on its TCP port,
// sets Alt-Svc on TCP responses only, and closes the socket after Shutdown.
func TestListenAndServeTLSHTTP3(t *testing.T) {
	t.Parallel()

	certFile, keyFile := selfSignedCert(t)
	h3 := newFakeHTTP3()
	c := mustCore(t, datapages.ServerConfig{HTTP3: h3}, "")
	c.Mux().Handle("/", echoPath())
	c.Build()

	done := make(chan error, 1)
	go func() {
		done <- c.ListenAndServeTLS(t.Context(), "127.0.0.1:0", certFile, keyFile)
	}()
	addr := awaitAddr(t, c, done)
	s := h3.awaitServe(t)

	_, tcpPort, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	udpPort := strconv.Itoa(s.conn.LocalAddr().(*net.UDPAddr).Port)
	require.Equal(t, tcpPort, udpPort)
	require.Same(t, c, s.srv.Handler.(*httpserve.Core))
	require.NotNil(t, s.srv.BaseContext)
	require.Len(t, s.tlsConf.Certificates, 1)

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		},
	}
	require.Equal(t, "/served/", awaitGET(t, client, "https://"+addr+"/served/"))
	resp, err := client.Get("https://" + addr + "/served/")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, []string{`h3=":` + tcpPort + `"`}, resp.Header.Values("Alt-Svc"))

	r := httptest.NewRequest(http.MethodGet, "/served/", nil)
	r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/3.0", 3, 0
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code)
	require.Empty(t, w.Header().Values("Alt-Svc"))

	shutdownAndWait(t, c, done, "ListenAndServeTLS")
	require.Positive(t, h3.shutdowns.Load())
	_, err = s.conn.WriteTo([]byte{0}, s.conn.LocalAddr())
	require.ErrorIs(t, err, net.ErrClosed)
}

// TestHTTP3Certificate tests that HTTP/3 gets the certificate
// [http.Server.ServeTLS] would use.
func TestHTTP3Certificate(t *testing.T) {
	t.Parallel()

	certFile, keyFile := selfSignedCert(t)
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	require.NoError(t, err)
	getCert := func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &pair, nil }

	for name, tc := range map[string]struct {
		server            *http.Server
		certFile, keyFile string
		check             func(t *testing.T, conf *tls.Config)
	}{
		"files": {
			certFile: certFile, keyFile: keyFile,
			check: func(t *testing.T, conf *tls.Config) {
				t.Helper()
				require.Len(t, conf.Certificates, 1)
			},
		},
		"get certificate": {
			server: &http.Server{TLSConfig: &tls.Config{GetCertificate: getCert}},
			check: func(t *testing.T, conf *tls.Config) {
				t.Helper()
				require.Empty(t, conf.Certificates)
				require.NotNil(t, conf.GetCertificate)
			},
		},
		"files over config": {
			server: &http.Server{TLSConfig: &tls.Config{
				MinVersion: tls.VersionTLS13, GetCertificate: getCert,
			}},
			certFile: certFile, keyFile: keyFile,
			check: func(t *testing.T, conf *tls.Config) {
				t.Helper()
				require.Len(t, conf.Certificates, 1)
				require.Equal(t, uint16(tls.VersionTLS13), conf.MinVersion)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h3 := newFakeHTTP3()
			c := mustCore(t, datapages.ServerConfig{
				HTTPServer: tc.server, HTTP3: h3,
			}, "")
			c.Build()

			done := make(chan error, 1)
			go func() {
				done <- c.ListenAndServeTLS(
					t.Context(), "127.0.0.1:0", tc.certFile, tc.keyFile,
				)
			}()
			awaitAddr(t, c, done)
			tc.check(t, h3.awaitServe(t).tlsConf)
			shutdownAndWait(t, c, done, "ListenAndServeTLS")
		})
	}
}

// TestHTTP3CertificateMissing tests that ListenAndServeTLS fails before
// binding when the certificate cannot be loaded.
func TestHTTP3CertificateMissing(t *testing.T) {
	t.Parallel()

	h3 := newFakeHTTP3()
	c := mustCore(t, datapages.ServerConfig{HTTP3: h3}, "")
	c.Build()

	err := c.ListenAndServeTLS(t.Context(), "127.0.0.1:0", "missing.pem", "missing.pem")
	require.ErrorContains(t, err, "loading HTTP/3 certificate: ")
	require.Empty(t, c.Addr())
	require.Empty(t, h3.served)
}

// TestShutdownReportsHTTP3Error tests that Shutdown returns the HTTP/3 shutdown error.
func TestShutdownReportsHTTP3Error(t *testing.T) {
	t.Parallel()

	h3 := newFakeHTTP3()
	h3.shutdownErr = errors.New("draining")
	c := mustCore(t, datapages.ServerConfig{HTTP3: h3}, "")
	c.Build()

	require.EqualError(t, c.Shutdown(t.Context()), "HTTP/3: draining")
	require.Equal(t, int32(1), h3.shutdowns.Load())
}
