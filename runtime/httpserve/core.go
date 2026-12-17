package httpserve

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/sync/errgroup"

	"github.com/romshark/datapages"
	"github.com/romshark/datapages/internal/exactpath"
	"github.com/romshark/datapages/internal/logsample"
	"github.com/romshark/datapages/modules/assetcompress"
	"github.com/romshark/datapages/runtime/prom"
	"github.com/romshark/datapages/runtime/sse"
)

const (
	DefaultHTTPReadTimeout       = 30 * time.Second
	DefaultHTTPReadHeaderTimeout = 5 * time.Second
	DefaultHTTPWriteTimeout      = 0 // SSE needs this disabled.
	DefaultHTTPIdleTimeout       = 60 * time.Second
	DefaultHTTPMaxHeaderBytes    = 1 << 20 // 1 MB

	// DefaultBodySizeLimit is how much of the request body of an action that
	// declares Signals is read before the request is refused.
	DefaultBodySizeLimit int64 = 1 << 20 // 1 MiB

	// DefaultShutdownTimeout is how long [Core.ListenAndServe] waits for
	// in-flight requests and stream cleanup after context cancellation.
	DefaultShutdownTimeout = 10 * time.Second

	// DefaultFileSendTimeout is how long the response of a file waits for its
	// client to accept more of it. nginx defaults its send_timeout to the same.
	DefaultFileSendTimeout = time.Minute

	// DefaultDatastarJSSrc is the default URL for the Datastar JavaScript bundle.
	DefaultDatastarJSSrc = "https://cdn.jsdelivr.net/gh/starfederation/datastar@1.0.5/bundles/datastar.js"
)

// Core is the HTTP server a generated server is built on.
// It holds the parts that carry nothing of the application:
// the listener, the routes, the middleware chain, the logger and the shutdown.
//
// A generated server embeds it, registers its routes on
// [Core.Mux] and calls [Core.Build].
type Core struct {
	// assetsURLPrefix is the path static files are served under.
	// Empty when the application serves none.
	assetsURLPrefix string

	// shutdown lets [Core.AfterShutdown] register callbacks without goroutines.
	shutdown       context.Context
	cancelShutdown context.CancelFunc
	shutdownOnce   sync.Once
	// lockRun guards runCancel against a signal goroutine
	// calling Shutdown while ListenAndServe runs.
	lockRun   sync.Mutex
	runCancel context.CancelFunc

	httpServer          *http.Server
	metricsServer       *http.Server
	http3               datapages.HTTP3Server
	mux                 *http.ServeMux
	handler             http.Handler
	logger              *slog.Logger
	sampledLogger       *slog.Logger
	middleware          []func(http.Handler) http.Handler
	outermost           func(http.Handler) http.Handler
	assetsFS            http.FileSystem
	assetsBrowsable     bool
	assetsCache         *datapages.AssetsCacheConfig
	crossOrigin         *http.CrossOriginProtection
	datastarJSSrc       string
	htmlHead            string
	htmlDatastar        string
	datastarJSSrcEsc    string
	cspNonce            func(*http.Request) string
	bodySizeLimit       int64
	shutdownTimeout     time.Duration
	fileSendTimeout     time.Duration
	sseCompression      *sse.Compression
	responseCompression *responseCompression // Nil when disabled.
	// assetsCompressor is nil for the compressor of the zero [assetcompress.Config].
	assetsCompressor datapages.AssetsCompressor

	// streamCompressions shares encoders by [sse.CompressionKey].
	lockStreamCompressions sync.Mutex
	streamCompressions     map[string]*sse.Compression

	// An empty buildID disables build checks.
	buildID       string
	htmlBuildMeta string

	// lockListen guards the fields [Core.listenAndServe] sets once it binds.
	lockListen sync.Mutex
	addr       string
	enabledTLS bool

	// altSvc is set on responses over TCP once HTTP/3 listens.
	// Responses share the slice, and its capacity of 1 makes an append copy it.
	altSvc atomic.Pointer[[]string]

	// maxStateInstances is the limit [Core.ReserveStateInstance] enforces.
	// A server built without [datapages.WithStateConfig] uses
	// [datapages.DefaultMaxConcurrentInstances]. A negative value disables the limit.
	// An app without [datapages.State] handlers never consults it.
	maxStateInstances int

	// stateLiveInstances counts the live per-page-instance states of every state type.
	// They share the memory and the budget in
	// [datapages.StateConfig.MaxConcurrentInstances].
	// Each Core has its own counter. Servers in 1 process don't share it.
	stateLiveInstances atomic.Int64
}

// NewCore returns a core configured by cfg, serving static files under assetsURLPrefix.
// An empty prefix serves none. Every asset file system passes through
// [notBrowsableFS] unless cfg.AssetsBrowsable is set,
// whichever option carried the file system here.
func NewCore(cfg datapages.ServerConfig, assetsURLPrefix string) (*Core, error) {
	// Direct ServerConfig values bypass option validation.
	if conf := cfg.SSECompression; conf != nil {
		if err := conf.Validate(); err != nil {
			return nil, fmt.Errorf("SSE compression: %w", err)
		}
	}
	if conf := cfg.ResponseCompression; conf != nil {
		if err := conf.Validate(); err != nil {
			return nil, fmt.Errorf("response compression: %w", err)
		}
	}
	c := &Core{
		assetsURLPrefix:     assetsURLPrefix,
		mux:                 http.NewServeMux(),
		middleware:          cfg.Middleware,
		outermost:           cfg.OutermostMiddleware,
		assetsFS:            cfg.AssetsFS,
		assetsBrowsable:     cfg.AssetsBrowsable,
		assetsCache:         cfg.AssetsCache,
		crossOrigin:         http.NewCrossOriginProtection(),
		datastarJSSrc:       cfg.DatastarJS,
		cspNonce:            cfg.CSPNonce,
		logger:              cfg.Logger,
		httpServer:          cfg.HTTPServer,
		http3:               cfg.HTTP3,
		bodySizeLimit:       cfg.BodySizeLimit,
		shutdownTimeout:     cfg.ShutdownTimeout,
		fileSendTimeout:     cfg.FileSendTimeout,
		sseCompression:      sse.NewCompression(cfg.SSECompression),
		responseCompression: newResponseCompression(cfg.ResponseCompression),
		assetsCompressor:    cfg.AssetsCompressor,
	}
	c.shutdown, c.cancelShutdown = context.WithCancel(context.Background())
	c.maxStateInstances = datapages.DefaultMaxConcurrentInstances
	if cfg.State != nil && cfg.State.MaxConcurrentInstances != 0 {
		c.maxStateInstances = cfg.State.MaxConcurrentInstances
	}
	if c.bodySizeLimit <= 0 {
		c.bodySizeLimit = DefaultBodySizeLimit
	}
	if c.shutdownTimeout <= 0 {
		c.shutdownTimeout = DefaultShutdownTimeout
	}
	if c.fileSendTimeout <= 0 {
		c.fileSendTimeout = DefaultFileSendTimeout
	}
	if c.logger == nil {
		// Not in Build: the generated Init logs in between.
		opt := &slog.HandlerOptions{Level: slog.LevelInfo}
		if datapages.IsDevMode() {
			opt.Level = slog.LevelDebug
		}
		c.logger = slog.New(slog.NewJSONHandler(os.Stderr, opt))
	}
	c.buildID = cfg.BuildID
	if c.buildID == "" {
		c.buildID = defaultBuildID(c.logger)
	}
	c.sampledLogger = c.logger
	if cfg.LogSampling == nil || !cfg.LogSampling.Disabled {
		var limit int
		var interval time.Duration
		if cfg.LogSampling != nil {
			limit, interval = cfg.LogSampling.Limit, cfg.LogSampling.Interval
		}
		c.sampledLogger = slog.New(
			logsample.New(c.logger.Handler(), limit, interval),
		)
	}
	if c.httpServer == nil {
		c.httpServer = &http.Server{
			// Time to read request headers + body
			ReadTimeout: DefaultHTTPReadTimeout,
			// Time to read just headers (helps prevent Slowloris attacks)
			ReadHeaderTimeout: DefaultHTTPReadHeaderTimeout,
			// Time to write response
			WriteTimeout: DefaultHTTPWriteTimeout,
			// Time to wait for next request when using keep-alive
			IdleTimeout:    DefaultHTTPIdleTimeout,
			MaxHeaderBytes: DefaultHTTPMaxHeaderBytes,
		}
	}
	if p := cfg.Prometheus; p != nil {
		// An option other than [datapages.WithPrometheus] can set p without
		// the defaults of that option.
		reg, gatherer := p.Registerer, p.Gatherer
		if reg == nil {
			reg = prometheus.DefaultRegisterer
		}
		if gatherer == nil {
			gatherer = prometheus.DefaultGatherer
		}
		if c.outermost == nil {
			c.outermost = prom.Middleware
		}
		// The registering happens here rather than in [datapages.WithPrometheus]
		// so a rejected configuration leaves the registerer as it found it.
		if err := prom.Register(reg, p.Collectors...); err != nil {
			return nil, fmt.Errorf("registering prometheus metrics: %w", err)
		}
		h := p.Handler
		if h == nil {
			h = promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{})
		}
		mux := http.NewServeMux()
		mux.Handle("/metrics", h)
		c.metricsServer = &http.Server{
			Addr:              p.Host,
			Handler:           mux,
			ReadHeaderTimeout: DefaultHTTPReadHeaderTimeout,
			ErrorLog:          slog.NewLogLogger(c.logger.Handler(), slog.LevelError),
		}
	}
	return c, nil
}

// Build applies the defaults and composes the handler.
// The routes must be registered on [Core.Mux] before it runs.
func (c *Core) Build() {
	// Reverse handlers such that they're invoked in the order of definition.
	slices.Reverse(c.middleware)

	if c.datastarJSSrc == "" {
		c.datastarJSSrc = DefaultDatastarJSSrc
	}
	c.datastarJSSrcEsc = html.EscapeString(c.datastarJSSrc)
	if c.buildID != "" {
		c.htmlBuildMeta = `<meta name="` + buildMetaName + `" content="` +
			html.EscapeString(c.buildID) + `"/>`
	}
	// appendHTMLHead fails only on attributes, and there are none.
	head, _ := c.appendHTMLHead(nil, "", nil)
	c.htmlHead = string(head)
	c.htmlDatastar = string(c.appendDatastarScript(nil, ""))

	if c.httpServer.ErrorLog == nil {
		c.httpServer.ErrorLog = slog.NewLogLogger(c.logger.Handler(), slog.LevelError)
	}

	if c.assetsFS != nil && c.assetsURLPrefix != "" {
		fsys := c.assetsFS
		if !c.assetsBrowsable {
			fsys = notBrowsableFS{fsys: fsys}
		}
		compressor := c.assetsCompressor
		if compressor == nil {
			// New accepts the zero Config.
			compressor, _ = assetcompress.New(assetcompress.Config{})
		}
		tags := new(assetTags)
		// Compressed ETags extend the cache middleware's base tag.
		h := compressor.Handler(
			fsys, tags.sum, typedFonts(http.FileServer(fsys)), c.sampledLogger,
		)
		// c.assetsFS lists the directories that fsys hides.
		exact := exactpath.New(c.assetsFS).Exact
		if datapages.IsDevMode() {
			// Dev files may change while the server runs. The browser asks
			// before every reuse, and without Last-Modified it gets the file.
			h = DevNoCache(typedFonts(http.FileServer(noModTimeFS{fsys})))
			exact = func(p string) bool { return exactpath.New(c.assetsFS).Exact(p) }
		} else {
			// An embed.FS has no modification time, which leaves the ETag as the
			// only validator of its files.
			var conf datapages.AssetsCacheConfig
			if c.assetsCache != nil && !c.assetsCache.Disabled {
				conf = *c.assetsCache
			}
			h = newAssetsCache(fsys, tags, conf, h)
		}
		h = exactSpellings(exact, h)
		c.mux.Handle("GET "+c.assetsURLPrefix,
			http.StripPrefix(c.assetsURLPrefix, servingAssets(h)))
	}

	c.handler = http.Handler(c.mux)
	if c.metricsServer != nil {
		// The application middleware between the mux and the outermost
		// [prom.Middleware] may hand the mux a copy of the request.
		c.handler = prom.RecordRoute(c.handler)
	}
	if c.buildID != "" {
		// Application middleware wraps [Core.rejectStaleBuild]
		// and sees the requests it rejects.
		c.handler = c.rejectStaleBuild(c.handler)
	}
	for _, h := range c.middleware {
		c.handler = h(c.handler)
	}
	if c.responseCompression != nil {
		// Application middleware reads and edits the uncompressed body.
		assetsPrefix := c.assetsURLPrefix
		if c.assetsFS == nil {
			assetsPrefix = ""
		}
		c.handler = c.responseCompression.wrap(c.handler, assetsPrefix)
	}
	if c.outermost != nil {
		c.handler = c.outermost(c.handler)
	}
	c.httpServer.Handler = c
}

// servingAssets marks the responses of next as files, as [ServeFile] does.
// Middleware that edits bodies passes them through unchanged,
// and [limitFileWrites] limits their writes.
func servingAssets(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		passFileThrough(w)
		limitFileWrites(w)
		next.ServeHTTP(w, r)
	})
}

// Mux is the router the routes are registered on.
//
// Handlers registered directly on it pass through the configured middleware.
// They don't receive the Datastar, session, CSRF, or origin checks emitted into
// generated handlers. The caller must apply the checks each handler needs.
func (c *Core) Mux() *http.ServeMux { return c.mux }

// Logger is the logger the server writes to.
func (c *Core) Logger() *slog.Logger { return c.logger }

// SampledLogger is the logger for a warning the framework emits on every render
// or request.
// It writes 1 record of each kind per interval and counts what it throttles,
// which [github.com/romshark/datapages.WithLogSampling] configures.
// Application code writes to [Core.Logger] instead.
func (c *Core) SampledLogger() *slog.Logger { return c.sampledLogger }

// LogErr logs err under msg.
func (c *Core) LogErr(msg string, err error) {
	c.logger.Error(msg, slog.Any("err", err))
}

// HTTPErrBad answers 400 with msg as the body and logs msg as the cause.
func (c *Core) HTTPErrBad(w http.ResponseWriter, msg string, err error) {
	c.logger.Debug("bad request", slog.String("cause", msg), slog.Any("err", err))
	http.Error(w, msg, http.StatusBadRequest)
}

// CheckDatastarRequest reports whether r was issued by the Datastar client.
// It answers r with 406 when it was not, in which case the handler must
// write nothing more.
func (c *Core) CheckDatastarRequest(w http.ResponseWriter, r *http.Request) (ok bool) {
	if !IsDatastarRequest(r.Header) {
		c.logger.Debug("not a datastar request",
			slog.Any("method", r.Method),
			slog.String("path", r.URL.Path))
		http.Error(w,
			http.StatusText(http.StatusNotAcceptable),
			http.StatusNotAcceptable)
		return false
	}
	return true
}

// CheckSameOrigin reports whether r may proceed. A request passes when:
//
//   - it uses a safe method,
//   - it is same-origin, or
//   - it carries neither Sec-Fetch-Site nor Origin,
//     which keeps non-browser clients working.
//
// Anything else gets a 403 and the handler must write nothing more.
//
// It stands in for [Core.CheckDatastarRequest] on the actions that don't call it.
// Those take no signals and no SSE, which makes them reachable by a plain HTML form,
// and a page on another site can host that form too. [http.CrossOriginProtection] reads
// Sec-Fetch-Site and falls back to Origin against Host.
func (c *Core) CheckSameOrigin(w http.ResponseWriter, r *http.Request) (ok bool) {
	if err := c.crossOrigin.Check(r); err != nil {
		c.logger.Debug("cross-origin request",
			slog.Any("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Any("err", err))
		http.Error(w,
			http.StatusText(http.StatusForbidden),
			http.StatusForbidden)
		return false
	}
	return true
}

// ShutdownCh is closed when the shutdown begins.
func (c *Core) ShutdownCh() <-chan struct{} { return c.shutdown.Done() }

// AfterShutdown schedules f when shutdown begins. See [context.AfterFunc].
func (c *Core) AfterShutdown(f func()) (stop func() bool) {
	return context.AfterFunc(c.shutdown, f)
}

// htmlDoctype and htmlHeadStart are the parts of the prefix
// [Core.appendHTMLHead] writes around the attributes of the html element.
const (
	htmlDoctype   = "<!DOCTYPE html>"
	htmlHeadStart = `<head><meta charset="UTF-8"/>`
)

// CSPNonce returns the Content-Security-Policy nonce of r,
// empty when [datapages.WithCSPNonce] was not given.
// The value is HTML escaped, which leaves a valid base64 nonce unchanged.
func (c *Core) CSPNonce(r *http.Request) string {
	if c.cspNonce == nil {
		return ""
	}
	return html.EscapeString(c.cspNonce(r))
}

// ScriptTagOpen returns the opening tag for an inline script on the page of r.
// It includes the CSP nonce when one is configured.
func (c *Core) ScriptTagOpen(r *http.Request) string {
	nonce := c.CSPNonce(r)
	if nonce == "" {
		return "<script>"
	}
	return `<script nonce="` + nonce + `">`
}

// HTMLHead is the start of a document without a CSP nonce or document
// attributes, through the build script. [Core.WriteHTML] writes the content
// of the head after it.
func (c *Core) HTMLHead() string { return c.htmlHead }

// HTMLDatastarScript is the Datastar script tag without a CSP nonce.
// [Core.WriteHTML] writes it last in the head.
func (c *Core) HTMLDatastarScript() string { return c.htmlDatastar }

// noStateInstanceLimit reports whether MaxConcurrentInstances disables the limit.
// The counter remains enabled because every release decrements it.
func (c *Core) noStateInstanceLimit() bool {
	return c.maxStateInstances < 0
}

// ReserveStateInstance increments the live instance count unless the server
// has reached its limit. It reports whether it reserved the instance.
//
// Generated code calls this when a stream allocates its state.
func (c *Core) ReserveStateInstance() bool {
	n := c.stateLiveInstances.Add(1)
	if !c.noStateInstanceLimit() && n > int64(c.maxStateInstances) {
		c.stateLiveInstances.Add(-1)
		return false
	}
	if c.MetricsEnabled() {
		prom.StateInstanceReserved()
	}
	return true
}

// ReleaseStateInstance gives 1 instance back to the budget.
// Generated code calls this when a stream drops its state.
func (c *Core) ReleaseStateInstance() {
	c.stateLiveInstances.Add(-1)
	if c.MetricsEnabled() {
		prom.StateInstanceReleased()
	}
}

// StateLiveInstances is how many per-tab state instances this server holds,
// across all state types. It's what [datapages.StateConfig.MaxConcurrentInstances] caps.
//
// A server built with Prometheus exports the same number as datapages_state_instances.
// This reads it without one, for an application that reports its own health.
func (c *Core) StateLiveInstances() int64 { return c.stateLiveInstances.Load() }

// AssetsFS is the file system static files are served from, nil when unset.
func (c *Core) AssetsFS() http.FileSystem { return c.assetsFS }

// MetricsEnabled reports whether a metrics server is configured.
func (c *Core) MetricsEnabled() bool { return c.metricsServer != nil }

// BodySizeLimit is how much of the request body of
// an action that declares Signals is read.
func (c *Core) BodySizeLimit() int64 { return c.bodySizeLimit }

// OpenSSE starts an event stream with the server's compression settings.
func (c *Core) OpenSSE(w http.ResponseWriter, r *http.Request) *sse.Stream {
	return sse.Open(w, r, c.sseCompression)
}

// SSECompression returns the server's compression, or nil when disabled.
func (c *Core) SSECompression() *sse.Compression { return c.sseCompression }

// maxStreamCompressions bounds the request-configured encoder pools.
const maxStreamCompressions = 64

// StreamCompression resolves a StreamConfig result. It propagates err, uses
// the server setting for nil Compression and rejects invalid configurations.
func (c *Core) StreamCompression(
	conf datapages.StreamConfig, err error,
) (*sse.Compression, error) {
	if err != nil {
		return nil, err
	}
	if conf.Compression == nil {
		return c.sseCompression, nil
	}
	if err := conf.Compression.Validate(); err != nil {
		return nil, fmt.Errorf("compression: %w", err)
	}
	key := sse.CompressionKey(conf.Compression)
	if key == "" {
		return nil, nil
	}
	c.lockStreamCompressions.Lock()
	defer c.lockStreamCompressions.Unlock()
	if comp, ok := c.streamCompressions[key]; ok {
		return comp, nil
	}
	comp := sse.NewCompression(conf.Compression)
	if len(c.streamCompressions) < maxStreamCompressions {
		if c.streamCompressions == nil {
			c.streamCompressions = make(map[string]*sse.Compression)
		}
		c.streamCompressions[key] = comp
	}
	return comp, nil
}

// ShutdownTimeout returns the grace period used by [Core.ListenAndServe].
// [Core.Shutdown] uses the deadline of its context instead.
func (c *Core) ShutdownTimeout() time.Duration { return c.shutdownTimeout }

// FileSendTimeout returns how long a write of the response of a file may block,
// see [datapages.WithFileSendTimeout].
func (c *Core) FileSendTimeout() time.Duration { return c.fileSendTimeout }

// TLSEnabled reports whether the server listens for HTTPS connections.
func (c *Core) TLSEnabled() bool {
	c.lockListen.Lock()
	defer c.lockListen.Unlock()
	return c.enabledTLS
}

// Addr is the address the server bound. A caller that passed port 0
// reads the chosen port here. Empty until it listens.
func (c *Core) Addr() string {
	c.lockListen.Lock()
	defer c.lockListen.Unlock()
	return c.addr
}

// tracked records whether any of the response body went out. A body cannot be
// taken back: an error page appended to a half-written page is 2 documents.
//
// The status alone doesn't count. A handler that wrote one and nothing else
// still has a body to write, which is what the error path writes into.
//
// In the response of a file, see [limitFileWrites], tracked also gives each
// write a deadline of sendTimeout.
type tracked struct {
	http.ResponseWriter
	wroteBody bool

	sendTimeout time.Duration
	sending     bool
	// deadline is the write deadline last set, zero for none.
	deadline time.Time
}

func (t *tracked) Write(b []byte) (int, error) {
	t.wroteBody = true
	t.keepDeadline()
	return t.ResponseWriter.Write(b)
}

// WriteString forwards to the writer underneath. Without it, io.WriteString
// copies every string written through this wrapper into a new byte slice.
func (t *tracked) WriteString(s string) (int, error) {
	t.wroteBody = true
	t.keepDeadline()
	return io.WriteString(t.ResponseWriter, s)
}

// limitFileWrites makes every write of the rest of the response through w
// fail once it blocks for the send timeout of the server. The server has no
// write timeout, which would end SSE streams, and without this a client that
// stops reading holds the request for as long as it keeps the connection.
// A middleware that hides the writer behind one without an Unwrap method
// leaves the writes unlimited.
//
// The deadline outlives the handler, which bounds what net/http still
// writes after it. net/http clears it once the response is written,
// and on HTTP/2 when the stream closes.
func limitFileWrites(w http.ResponseWriter) {
	for {
		if t, ok := w.(*tracked); ok {
			t.sending = t.sendTimeout > 0
			return
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

// keepDeadline moves the write deadline of a file being sent to the send
// timeout from now. It moves it only once 1/8 of the timeout has passed,
// which leaves a write at least 7/8 of the timeout and makes a few calls per
// timeout: on HTTP/2, each is a message to the goroutine of the connection.
func (t *tracked) keepDeadline() {
	if !t.sending {
		return
	}
	now := time.Now()
	if t.deadline.Sub(now) > t.sendTimeout-t.sendTimeout/8 {
		return
	}
	t.deadline = now.Add(t.sendTimeout)
	_ = http.NewResponseController(t.ResponseWriter).SetWriteDeadline(t.deadline)
}

// ReadFrom is how http.ServeContent copies a file into the response.
// Without it, io.Copy allocates a copy buffer per response.
//
// A source the kernel can send goes to the ReadFrom of the writer underneath,
// where net/http sends a file with sendfile and a socket with splice.
// Any other source is copied through Write with a pooled buffer.
// Over plain TCP, net/http copies such a source with a new buffer per response
// and more allocations than Write takes.
//
// wroteBody is set before the copy: 0 bytes for an empty file is
// the same case as Write(nil), which sets it too.
func (t *tracked) ReadFrom(src io.Reader) (int64, error) {
	t.wroteBody = true
	if rf, ok := t.ResponseWriter.(io.ReaderFrom); ok && zeroCopySource(src) {
		if t.sending {
			return t.readFromInChunks(rf, src)
		}
		return rf.ReadFrom(src)
	}
	buf := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(buf)
	return io.CopyBuffer(writeOnly{t}, src, *buf)
}

// sendChunk is the most 1 sendfile call of a file being sent may copy.
// The deadline moves between calls only, which makes a client that reads
// less than this per 7/8 of the send timeout run out of time.
const sendChunk = 64 << 10

// readFromInChunks is ReadFrom for a file being sent from a source the kernel copies.
// It hands the source to rf a chunk at a time.
func (t *tracked) readFromInChunks(
	rf io.ReaderFrom, src io.Reader,
) (n int64, err error) {
	lr, ok := src.(*io.LimitedReader)
	if !ok {
		lr = &io.LimitedReader{R: src, N: math.MaxInt64}
	}
	remaining := lr.N
	defer func() { lr.N = remaining }()
	for remaining > 0 {
		t.keepDeadline()
		lr.N = min(remaining, sendChunk)
		m, err := rf.ReadFrom(lr)
		n += m
		remaining -= m
		// A chunk left unread is the end of the source.
		if err != nil || lr.N > 0 {
			return n, err
		}
	}
	return n, nil
}

// zeroCopySource reports whether src is a [syscall.Conn], the only kind of
// source net sends without copying it through user space: an [os.File] with sendfile,
// a TCP or Unix socket with splice. An [io.LimitedReader],
// which http.ServeContent passes, counts by the source it reads from.
func zeroCopySource(src io.Reader) bool {
	if lr, ok := src.(*io.LimitedReader); ok {
		src = lr.R
	}
	_, ok := src.(syscall.Conn)
	return ok
}

// copyBufPool holds the buffers [tracked.ReadFrom] copies through.
// 32 KB is the size io.Copy allocates.
var copyBufPool = sync.Pool{New: func() any {
	b := make([]byte, 32<<10)
	return &b
}}

// writeOnly is the writer underneath t without its ReadFrom,
// which io.CopyBuffer would otherwise call. It holds a single pointer,
// which converts to an io.Writer without an allocation.
type writeOnly struct{ t *tracked }

func (w writeOnly) Write(p []byte) (int, error) {
	w.t.keepDeadline()
	return w.t.ResponseWriter.Write(p)
}

func (t *tracked) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// FlushError is what [http.ResponseController.Flush] prefers over Flush,
// and the only one of the 2 that can report a failed flush.
func (t *tracked) FlushError() error {
	if f, ok := t.ResponseWriter.(interface{ FlushError() error }); ok {
		return f.FlushError()
	}
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
		return nil
	}
	return http.ErrNotSupported
}

// Unwrap returns the writer this one wraps.
//
// [http.ResponseController] walks Unwrap and nothing else:
// without it SetWriteDeadline, SetReadDeadline and EnableFullDuplex return
// ErrNotSupported for every handler and every middleware below Core.ServeHTTP.
func (t *tracked) Unwrap() http.ResponseWriter { return t.ResponseWriter }

func (t *tracked) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := t.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("http.Hijacker not supported")
}

func (t *tracked) Push(target string, opts *http.PushOptions) error {
	if p, ok := t.ResponseWriter.(http.Pusher); ok {
		return p.Push(target, opts)
	}
	return http.ErrNotSupported
}

// LimitRequestBody caps how much of r's body is read. A read past the limit
// returns an [http.MaxBytesError]; generated action handlers answer it with 400.
//
// It hands [http.MaxBytesReader] the writer underneath w rather than w itself.
// MaxBytesReader marks the connection for close through an unexported method
// on *http.response, which it finds by type assertion and which no wrapper can
// implement: given a wrapper it silently skips the marking, and net/http then
// drains up to 256 KiB of the oversized body and reuses the connection.
func LimitRequestBody(w http.ResponseWriter, r *http.Request, limit int64) {
	r.Body = http.MaxBytesReader(unwrapWriter(w), r.Body, limit)
}

// unwrapWriter walks the Unwrap chain down to the writer net/http handed the handler.
// A wrapper without an Unwrap method ends the walk.
func unwrapWriter(w http.ResponseWriter) http.ResponseWriter {
	for {
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return w
		}
		w = u.Unwrap()
	}
}

// ResponseBodyWritten reports whether any of the response body was written.
// A handler that failed past this point can be logged and nothing more.
//
// A middleware that holds the body back from the writer underneath,
// as offline.Middleware does with a page, reports it through a BodyWritten method.
// Reports false when a middleware wraps the writer without an Unwrap method.
func ResponseBodyWritten(w http.ResponseWriter) bool {
	for {
		if t, ok := w.(*tracked); ok {
			return t.wroteBody
		}
		if b, ok := w.(interface{ BodyWritten() bool }); ok && b.BodyWritten() {
			return true
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = u.Unwrap()
	}
}

func (c *Core) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Normalize trailing slashes: ensure all paths end with /
	// except for static file paths.
	if p := r.URL.Path; p != "/" && !strings.HasSuffix(p, "/") {
		if c.assetsURLPrefix == "" || !strings.HasPrefix(p, c.assetsURLPrefix) {
			r.URL.Path = p + "/"
			if r.URL.RawPath != "" {
				r.URL.RawPath = r.URL.RawPath + "/"
			}
		}
	}
	if altSvc := c.altSvc.Load(); altSvc != nil && r.ProtoMajor < 3 {
		w.Header()["Alt-Svc"] = *altSvc
	}

	c.handler.ServeHTTP(&tracked{ResponseWriter: w, sendTimeout: c.fileSendTimeout}, r)
}

// WildcardPathValue reads the value of a {name...} route wildcard.
//
// [Core.ServeHTTP] appends a slash to a path that carries none.
// A wildcard runs to the end of the path, so that slash lands inside its
// value instead of after it, and every request reaches the handler with one,
// however the client wrote the URL. Trimming it is what makes the value
// the handler reads the value the caller built the URL with.
//
// A value that ends in a slash of its own cannot be told apart from one the
// normalization added and loses it too.
func WildcardPathValue(r *http.Request, name string) string {
	return strings.TrimSuffix(r.PathValue(name), "/")
}

// ListenAndServe starts the HTTP server.
//
// The provided context controls graceful shutdown.
// It fails when HTTP/3 is configured, which requires TLS.
func (c *Core) ListenAndServe(ctx context.Context, addr string) error {
	if c.http3 != nil {
		return errors.New("HTTP/3 requires ListenAndServeTLS")
	}
	return c.listenAndServe(ctx, addr, false, nil, func(ln net.Listener) error {
		c.logger.Info("listening HTTP",
			slog.String("addr", c.Addr()),
			slog.String("build", c.buildID))
		return c.httpServer.Serve(ln)
	})
}

// ListenAndServeTLS acts identically to [Core.ListenAndServe],
// except that it expects HTTPS connections.
// With [datapages.WithHTTP3], it also serves HTTP/3 over UDP on the same port.
func (c *Core) ListenAndServeTLS(
	ctx context.Context, addr, certFile, keyFile string,
) error {
	var quicTLS *tls.Config
	if c.http3 != nil {
		var err error
		if quicTLS, err = c.quicTLSConfig(certFile, keyFile); err != nil {
			return fmt.Errorf("loading HTTP/3 certificate: %w", err)
		}
	}
	return c.listenAndServe(ctx, addr, true, quicTLS, func(ln net.Listener) error {
		c.logger.Info("listening HTTP",
			slog.String("addr", c.Addr()),
			slog.String("build", c.buildID),
			slog.String("tls.cert", certFile),
			slog.String("tls.key", keyFile))
		return c.httpServer.ServeTLS(ln, certFile, keyFile)
	})
}

// quicTLSConfig builds the TLS config the way [http.Server.ServeTLS] does.
func (c *Core) quicTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	conf := new(tls.Config)
	if c.httpServer.TLSConfig != nil {
		conf = c.httpServer.TLSConfig.Clone()
	}
	hasCert := len(conf.Certificates) > 0 || conf.GetCertificate != nil ||
		conf.GetConfigForClient != nil
	if hasCert && certFile == "" && keyFile == "" {
		return conf, nil
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	conf.Certificates = []tls.Certificate{cert}
	return conf, nil
}

// listenAndServe also serves HTTP/3 when quicTLS is set.
func (c *Core) listenAndServe(
	ctx context.Context, addr string, useTLS bool, quicTLS *tls.Config,
	serve func(net.Listener) error,
) error {
	if datapages.IsDevMode() {
		// Assets come from the source tree here,
		// which a deployment that inherited the variable doesn't have.
		c.logger.Warn("dev mode is on",
			slog.String("env", datapages.EnvVarDevMode+"/TEMPL_DEV_MODE"))
	}
	c.httpServer.Addr = addr
	// Bind here rather than in [http.Server.ListenAndServe] so that the port
	// is known before anything serves. A caller that passed port 0 reads the
	// one the kernel chose from [Core.Addr].
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", addr, err)
	}
	boundAddr := ln.Addr().String()
	var udp net.PacketConn
	if quicTLS != nil {
		// boundAddr, not addr, which with port 0 would get another port.
		if udp, err = net.ListenPacket("udp", boundAddr); err != nil {
			_ = ln.Close()
			return fmt.Errorf("listening on UDP %s: %w", boundAddr, err)
		}
		// Kept open until Shutdown returns, since draining connections write to it.
		defer func() { _ = udp.Close() }()
		altSvc := []string{c.http3.AltSvc(udp.LocalAddr().(*net.UDPAddr).Port)}
		c.altSvc.Store(&altSvc)
	}
	c.lockListen.Lock()
	c.addr, c.enabledTLS = boundAddr, useTLS
	c.lockListen.Unlock()

	ctx, cancel := context.WithCancel(ctx)
	c.lockRun.Lock()
	c.runCancel = cancel
	c.lockRun.Unlock()
	// Shutdown may have begun before runCancel existed.
	if c.shutdown.Err() != nil {
		cancel()
	}

	g, gctx := errgroup.WithContext(ctx)

	// Not gctx. Cancelling BaseContext ends r.Context() for every request in flight,
	// which aborts a handler at t=0 instead of letting [http.Server.Shutdown] drain it.
	// SSE streams watch ShutdownCh instead.
	baseCtx := context.WithoutCancel(gctx)
	c.httpServer.BaseContext = func(net.Listener) context.Context { return baseCtx }

	// Main frontend server
	g.Go(func() error {
		if err := serve(ln); err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})

	if udp != nil {
		g.Go(func() error {
			c.logger.Info("listening HTTP/3",
				slog.String("addr", udp.LocalAddr().String()))
			err := c.http3.Serve(udp, c.httpServer, quicTLS, c.logger)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("HTTP/3 server failed: %w", err)
			}
			return nil
		})
	}

	// Metrics server
	if c.metricsServer != nil {
		c.metricsServer.BaseContext = func(net.Listener) context.Context {
			return baseCtx
		}
		g.Go(func() error {
			err := c.metricsServer.ListenAndServe()
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("metrics server failed: %w", err)
			}
			return nil
		})
	}

	// Coordinated shutdown
	g.Go(func() error {
		select {
		case <-gctx.Done():
		case <-c.shutdown.Done():
			// Nothing cancels gctx when Shutdown ran before runCancel existed.
		}

		shutdownCtx, cancel := context.WithTimeout(
			context.Background(), c.shutdownTimeout,
		)
		defer cancel()

		// An SSE stream open when the grace period ends is routine here.
		// Returning the error would mark every such shutdown a failed run.
		if err := c.Shutdown(shutdownCtx); err != nil {
			c.LogErr("shutting down", err)
		}
		return nil
	})

	return g.Wait()
}

// Shutdown gracefully shuts down all server components.
func (c *Core) Shutdown(ctx context.Context) error {
	c.shutdownOnce.Do(func() {
		c.logger.Info("server shutdown initiated")
		c.lockRun.Lock()
		cancel := c.runCancel
		c.lockRun.Unlock()
		if cancel != nil {
			cancel()
		}
		// Canceled even when runCancel is nil. listenAndServe checks it.
		c.cancelShutdown()
	})
	// Drain HTTP/3 and TCP concurrently.
	var http3Err error
	var wg sync.WaitGroup
	if c.http3 != nil {
		wg.Go(func() { http3Err = c.http3.Shutdown(ctx) })
	}
	var errs []error
	if c.metricsServer != nil {
		if err := c.metricsServer.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if err := c.httpServer.Shutdown(ctx); err != nil {
		errs = append(errs, err)
	}
	wg.Wait()
	if http3Err != nil {
		errs = append(errs, fmt.Errorf("HTTP/3: %w", http3Err))
	}
	return errors.Join(errs...)
}
