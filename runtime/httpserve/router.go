package httpserve

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/romshark/datapages"
	"github.com/romshark/datapages/internal/experiment"
	"github.com/romshark/datapages/internal/routepattern"
)

// The router of DATAPAGES_EXPERIMENT=router serves the requests
// [http.ServeMux] would serve with a route without wildcards and passes the
// rest to the mux. The helpers mirror unexported functions of net/http in
// Go 1.27, which internal/generator/router_test.go compares with the mux.

// RouteTable describes the routes of a generated router.
type RouteTable struct {
	// Patterns holds the pattern of route n at index n, from 1.
	Patterns []string
	// Assets is the route of the assets URL prefix, 0 for none.
	Assets int
	// Match returns the route without wildcards that [http.ServeMux] matches
	// to method and the escaped path, 0 if the mux matches none, or -1 if it
	// may match a route with wildcards. It skips route Assets unless assets
	// is set.
	Match func(method, path string, assets bool) int
}

// Router holds what a generated router needs at run time.
// [Core] embeds the one it builds from [Core.SetRouter].
type Router struct {
	routes []routeInfo
	match  func(method, path string, assets bool) int
	assets http.Handler
	mux    http.Handler
	// check compares the route the router serves with the route of
	// net/http.ServeMux. Nil unless checking.
	check func(r *http.Request, pattern string)
}

type routeInfo struct {
	pattern  string
	multi    bool
	segments int
}

// NewRouter returns the router of routes, which passes the requests it serves
// no route for to mux. assets serves route routes.Assets. When assets is nil,
// the router acts as if that route did not exist.
func NewRouter(routes RouteTable, assets, mux http.Handler) (*Router, error) {
	if routes.Match == nil || mux == nil {
		return nil, fmt.Errorf("route table without Match or no mux")
	}
	if assets != nil && routes.Assets == 0 {
		return nil, fmt.Errorf("assets handler without a route")
	}
	rt := &Router{
		routes: make([]routeInfo, len(routes.Patterns)),
		match:  routes.Match,
		assets: assets,
		mux:    mux,
	}
	for n, p := range routes.Patterns {
		if n == 0 || n == routes.Assets && assets == nil {
			continue
		}
		method, segs, ok := routepattern.Parse(p)
		if !ok {
			return nil, fmt.Errorf("route %d: pattern %q does not parse", n, p)
		}
		// Match handles HEAD in the GET routes and matches no CONNECT
		// request, which the mux answers.
		if method == http.MethodHead || method == http.MethodConnect {
			return nil, fmt.Errorf("route %d: pattern %q: method %s", n, p, method)
		}
		rt.routes[n] = routeInfo{
			pattern:  p,
			multi:    segs[len(segs)-1].Multi,
			segments: len(segs),
		}
	}
	return rt, nil
}

// ServesAssets reports whether route Assets of the [RouteTable] exists.
func (rt *Router) ServesAssets() bool { return rt.assets != nil }

// ServeAssets serves route Assets of the [RouteTable].
func (rt *Router) ServeAssets(w http.ResponseWriter, r *http.Request) {
	rt.assets.ServeHTTP(w, r)
}

// ServeWithMux serves r with the mux of [NewRouter].
func (rt *Router) ServeWithMux(w http.ResponseWriter, r *http.Request) {
	rt.mux.ServeHTTP(w, r)
}

// RouteMatched sets [http.Request.Pattern] to the pattern of the route
// serveRoute serves r with.
func (rt *Router) RouteMatched(r *http.Request, pattern string) {
	if rt.check != nil {
		rt.check(r, pattern)
	}
	r.Pattern = pattern
}

// ServesRoute reports whether [http.ServeMux] serves r with route, which Match
// returned for p, the escaped path of r. It reports false for the asterisk
// request, which gets 400, for a path the mux redirects to its cleaned form
// or to add a trailing slash, and for r routed here by a pattern with
// wildcards, whose path values only a mux replaces.
func (rt *Router) ServesRoute(r *http.Request, p string, route int) bool {
	return r.RequestURI != "*" && !hasNamedWildcard(r.Pattern) &&
		RoutablePath(p) && !rt.redirectsToSlash(r.Method, p, route)
}

// redirectsToSlash reports whether [http.ServeMux] may redirect the escaped
// path to path+"/" instead of serving route, which matched path.
func (rt *Router) redirectsToSlash(method, path string, route int) bool {
	if !rt.routes[route].multi || strings.HasSuffix(path, "/") || path == "" {
		return false
	}
	path += "/"
	switch to := rt.match(method, path, rt.assets != nil); to {
	case -1:
		return true
	case 0:
		return false
	default:
		return rt.exact(to, path)
	}
}

// exact is exactMatch of net/http: a route ending in a trailing slash matches
// path exactly only where the slash ends path.
func (rt *Router) exact(route int, path string) bool {
	ri := rt.routes[route]
	if !ri.multi {
		return true
	}
	if path != "" && path[len(path)-1] != '/' {
		return false
	}
	return ri.segments == strings.Count(path, "/")
}

// RoutablePath reports whether cleanPath of net/http leaves the escaped path p
// as it is, which is when p starts with "/" and has no "." or ".." segment
// and no empty segment except the last.
func RoutablePath(p string) bool {
	if p == "" || p[0] != '/' || strings.Contains(p, "//") {
		return false
	}
	// strings.Index skips the paths without a dot segment faster than a loop
	// over the bytes.
	for rest := p; ; {
		i := strings.Index(rest, "/.")
		if i < 0 {
			return true
		}
		rest = rest[i+1:]
		seg := rest
		if j := strings.IndexByte(rest, '/'); j >= 0 {
			seg = rest[:j]
		}
		if seg == "." || seg == ".." {
			return false
		}
	}
}

// CutSegment is firstSegment of net/http. It cuts the first segment off the
// escaped path p and unescapes it. seg is "/" for the trailing slash, which
// {$} matches. rest is empty or starts with "/". p must not be empty.
// Match calls it before [Router.ServesRoute] checks that p starts with "/".
func CutSegment(p string) (seg, rest string) {
	if p == "/" {
		return "/", ""
	}
	p = p[1:]
	if i := strings.IndexByte(p, '/'); i >= 0 {
		return pathUnescape(p[:i]), p[i:]
	}
	return pathUnescape(p), ""
}

// pathUnescape is pathUnescape of net/http.
func pathUnescape(s string) string {
	if strings.IndexByte(s, '%') < 0 {
		return s
	}
	u, err := url.PathUnescape(s)
	if err != nil {
		return s
	}
	return u
}

// hasNamedWildcard reports whether pattern has a wildcard other than {$}.
func hasNamedWildcard(pattern string) bool {
	for {
		i := strings.IndexByte(pattern, '{')
		if i < 0 {
			return false
		}
		pattern = pattern[i+1:]
		if !strings.HasPrefix(pattern, "$}") {
			return true
		}
	}
}

// muxMatchesPatterns reports whether [http.ServeMux] matches patterns with a
// method and wildcards, which GODEBUG=httpmuxgo121=1 turns off.
func muxMatchesPatterns() bool {
	mux := http.NewServeMux()
	var got string
	mux.HandleFunc("GET /{x}/{$}", func(_ http.ResponseWriter, r *http.Request) {
		got = r.PathValue("x")
	})
	mux.ServeHTTP(&answerRecorder{}, &http.Request{
		Method: http.MethodGet, URL: &url.URL{Path: "/a/"}, RequestURI: "/a/",
	})
	return got == "a"
}

// SetRouter makes serve route the requests in place of [Core.Mux] when
// [Core.Build] runs. serve must answer every request as the mux would, which
// holds the routes routes describes. See [Core.Mux].
func (c *Core) SetRouter(serve func(http.ResponseWriter, *http.Request), routes RouteTable) {
	c.serveRoute, c.routes = serve, routes
}

// installRouter makes the router of [Core.SetRouter] route the requests.
// assets is the handler of the assets prefix, nil for none.
func (c *Core) installRouter(assets http.Handler) {
	if !muxMatchesPatterns() {
		c.logger.Warn(routerOff, slog.String("reason",
			"net/http.ServeMux does not match methods and wildcards, "+
				"as with GODEBUG=httpmuxgo121=1"))
		return
	}
	rt, err := NewRouter(c.routes, assets, c.mux)
	if err == nil && assets != nil &&
		c.routes.Patterns[c.routes.Assets] != "GET "+c.assetsURLPrefix {
		err = fmt.Errorf("route %d is %q, not the assets prefix %q",
			c.routes.Assets, c.routes.Patterns[c.routes.Assets], c.assetsURLPrefix)
	}
	if err != nil {
		// The generated code that called SetRouter disagrees with itself.
		panic("httpserve: router: " + err.Error())
	}
	if routeCheckTag || datapages.IsDevMode() {
		c.shadow = shadowMux(rt)
		rt.check = c.checkRoute
	}
	c.Router = rt
	c.handler = http.HandlerFunc(c.serveRouted)
}

const routerOff = "net/http.ServeMux routes the requests in place of the router of " +
	experiment.EnvVar + "=" + experiment.NameRouter

func (c *Core) serveRouted(w http.ResponseWriter, r *http.Request) {
	if c.muxOnly.Load() {
		c.mux.ServeHTTP(w, r)
		return
	}
	c.serveRoute(w, r)
}

// useMux makes the mux route every request from now on.
func (c *Core) useMux(reason string) {
	if c.muxOnly.CompareAndSwap(false, true) {
		c.logger.Warn(routerOff, slog.String("reason", reason))
	}
}

// shadowMux returns a mux with the routes of rt, whose handlers record their
// pattern in an [answerRecorder].
func shadowMux(rt *Router) *http.ServeMux {
	mux := http.NewServeMux()
	for _, ri := range rt.routes {
		if ri.pattern == "" {
			continue
		}
		mux.HandleFunc(ri.pattern, func(w http.ResponseWriter, r *http.Request) {
			w.(*answerRecorder).pattern = r.Pattern
		})
	}
	return mux
}

// checkRoute compares pattern, the route the router serves r with, with the
// route net/http.ServeMux serves r with, and reports a difference.
func (c *Core) checkRoute(r *http.Request, pattern string) {
	var a answerRecorder
	rc := *r
	c.shadow.ServeHTTP(&a, &rc)
	if a.pattern != pattern {
		c.reportRoute(r, pattern, a.String())
	}
}

func (c *Core) reportRoute(r *http.Request, router, mux string) {
	if routeCheckTag {
		// net/http recovers a panic of a handler. A test would pass.
		fmt.Fprintf(os.Stderr, "datapages: router and net/http.ServeMux disagree "+
			"on %s %s:\n  router: %s\n  mux:    %s\n", r.Method, r.RequestURI, router, mux)
		os.Exit(3)
	}
	c.sampledLogger.Error("router and net/http.ServeMux disagree",
		slog.String("method", r.Method),
		slog.String("target", r.RequestURI),
		slog.String("router", router),
		slog.String("mux", mux))
}

// answerRecorder records how [http.ServeMux] answers a request.
type answerRecorder struct {
	// pattern is the pattern of the route that served the request,
	// empty if the mux answered it itself.
	pattern string
	status  int
	header  http.Header
}

func (a *answerRecorder) Header() http.Header {
	if a.header == nil {
		a.header = http.Header{}
	}
	return a.header
}

func (a *answerRecorder) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
}

func (a *answerRecorder) Write(b []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	return len(b), nil
}

func (a *answerRecorder) String() string {
	if a.pattern != "" {
		return a.pattern
	}
	return fmt.Sprintf("no route, status %d", a.status)
}

// Experiment returns the experiments [experiment.EnvVar] enabled
// when [NewCore] ran.
func (c *Core) Experiment() experiment.Set { return c.experiment }
