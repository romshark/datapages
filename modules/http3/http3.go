// Package http3 implements [github.com/romshark/datapages.HTTP3Server] with [quic-go].
//
// The timeouts and MaxHeaderBytes of the HTTP server apply per request,
// as on HTTP/2. 0-RTT is disabled.
//
// [quic-go]: https://github.com/quic-go/quic-go
package http3

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	quichttp3 "github.com/quic-go/quic-go/http3"

	"github.com/romshark/datapages"
)

// keepAlivePeriod keeps idle SSE streams within the 30s idle timeout of
// quic-go and the UDP timeouts of most middleboxes. See [RFC 9308 section 3.2].
//
// [RFC 9308 section 3.2]: https://www.rfc-editor.org/rfc/rfc9308#section-3.2
const keepAlivePeriod = 15 * time.Second

// Config configures a [Server].
type Config struct {
	// Port replaces the port announced in Alt-Svc, for a load balancer that
	// maps another public port. 0 announces the listening port.
	Port int
}

// Server implements [github.com/romshark/datapages.HTTP3Server].
type Server struct {
	port int
	srv  quichttp3.Server

	lock    sync.Mutex
	serving bool

	shutdownOnce sync.Once
	shutdownDone chan struct{}
	shutdownErr  error
}

var _ datapages.HTTP3Server = (*Server)(nil)

// New returns a server for [github.com/romshark/datapages.WithHTTP3].
func New(conf Config) (*Server, error) {
	if conf.Port < 0 || conf.Port > 65535 {
		return nil, fmt.Errorf("port (%d) must be from 0 to 65535", conf.Port)
	}
	return &Server{port: conf.Port}, nil
}

// Serve may be called once.
func (s *Server) Serve(
	conn net.PacketConn, srv *http.Server, tlsConf *tls.Config,
	logger *slog.Logger,
) error {
	s.lock.Lock()
	if s.serving {
		s.lock.Unlock()
		return errors.New("http3: Serve called more than once")
	}
	s.serving = true
	s.srv.Handler = withTimeouts(srv.Handler, srv.ReadTimeout, srv.WriteTimeout)
	s.srv.TLSConfig = tlsConf
	// Non-nil also disables 0-RTT, which quic-go enables by default.
	// 0-RTT requests can be replayed.
	s.srv.QUICConfig = &quic.Config{KeepAlivePeriod: keepAlivePeriod}
	s.srv.MaxHeaderBytes = srv.MaxHeaderBytes
	// net/http falls back to ReadTimeout for both.
	s.srv.ReadHeaderTimeout = srv.ReadHeaderTimeout
	if s.srv.ReadHeaderTimeout == 0 {
		s.srv.ReadHeaderTimeout = srv.ReadTimeout
	}
	s.srv.IdleTimeout = srv.IdleTimeout
	if s.srv.IdleTimeout == 0 {
		s.srv.IdleTimeout = srv.ReadTimeout
	}
	s.srv.Logger = logger
	s.srv.ConnContext = connContext(srv)
	s.lock.Unlock()
	return s.srv.Serve(conn)
}

// Shutdown sends GOAWAY and waits for active requests. When ctx ends,
// it closes the connections and returns without waiting for the handlers.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		s.shutdownDone = make(chan struct{})
		// quic-go keeps waiting for the handlers after ctx ends.
		go func() {
			defer close(s.shutdownDone)
			s.shutdownErr = s.srv.Shutdown(ctx)
		}()
	})
	select {
	case <-s.shutdownDone:
		return s.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// AltSvc announces port, or [Config.Port] when set.
func (s *Server) AltSvc(port int) string {
	if s.port != 0 {
		port = s.port
	}
	return fmt.Sprintf(`h3=":%d"; ma=86400`, port)
}

// withTimeouts applies ReadTimeout and WriteTimeout per request,
// like net/http does on HTTP/2. quic-go supports neither.
func withTimeouts(next http.Handler, read, write time.Duration) http.Handler {
	if read <= 0 && write <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		rc := http.NewResponseController(w)
		if read > 0 {
			_ = rc.SetReadDeadline(now.Add(read))
		}
		if write > 0 {
			_ = rc.SetWriteDeadline(now.Add(write))
		}
		next.ServeHTTP(w, r)
	})
}

// connContext sets the context values net/http sets on TCP connections.
func connContext(
	srv *http.Server,
) func(context.Context, *quic.Conn) context.Context {
	var base context.Context
	if srv.BaseContext != nil {
		base = srv.BaseContext(nil)
	}
	if base == nil {
		base = context.Background()
	}
	return func(ctx context.Context, conn *quic.Conn) context.Context {
		ctx = context.WithValue(ctx, http.ServerContextKey, srv)
		ctx = context.WithValue(ctx, http.LocalAddrContextKey, conn.LocalAddr())
		return withValues{Context: ctx, values: base}
	}
}

// withValues falls back to the values of another context.
type withValues struct {
	context.Context
	values context.Context
}

func (c withValues) Value(key any) any {
	if v := c.Context.Value(key); v != nil {
		return v
	}
	return c.values.Value(key)
}
