package httpserve_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/romshark/datapages"
	"github.com/romshark/datapages/internal/experiment"
	"github.com/romshark/datapages/internal/testlog"
	"github.com/romshark/datapages/runtime/httpserve"
)

func TestRoutablePath(t *testing.T) {
	t.Parallel()

	for p, want := range map[string]bool{
		"/":         true,
		"/a":        true,
		"/a/":       true,
		"/a/b/":     true,
		"/.a/..b/":  true,
		"/a./":      true,
		"/...":      true,
		"/a/.../":   true,
		"":          false,
		"*":         false,
		"a/":        false,
		"//":        false,
		"/a//b/":    false,
		"/a//":      false,
		"/.":        false,
		"/./":       false,
		"/..":       false,
		"/../":      false,
		"/a/.":      false,
		"/a/./b":    false,
		"/a/../b/":  false,
		"/a/b/..":   false,
		"/a/b/../":  false,
		"/a/b/./c/": false,
	} {
		t.Run(p, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, want, httpserve.RoutablePath(p))
		})
	}
}

// muxCleanPath is cleanPath of net/http. [http.ServeMux] redirects a request
// to the cleaned path when it differs.
func muxCleanPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	np := path.Clean(p)
	if p[len(p)-1] == '/' && np != "/" {
		np += "/"
	}
	return np
}

// FuzzRoutablePath tests that RoutablePath accepts exactly the paths
// [http.ServeMux] matches without redirecting them to their cleaned form.
func FuzzRoutablePath(f *testing.F) {
	for _, p := range []string{
		"/", "", "//", "/a/b/", "/a/../b", "/./", "/a/.", "/a/..b/", "x/", "/a//",
	} {
		f.Add(p)
	}
	f.Fuzz(func(t *testing.T, p string) {
		require.Equal(t, muxCleanPath(p) == p, httpserve.RoutablePath(p), "path %q", p)
	})
}

func TestCutSegment(t *testing.T) {
	t.Parallel()

	for p, want := range map[string][2]string{
		"/":             {"/", ""},
		"/a":            {"a", ""},
		"/a/":           {"a", "/"},
		"/a/b/":         {"a", "/b/"},
		"/_$/x/":        {"_$", "/x/"},
		"/caf%C3%A9/":   {"café", "/"},
		"/a%2Fb/c/":     {"a/b", "/c/"},
		"/%2F":          {"/", ""},
		"/100%25/":      {"100%", "/"},
		"/%zz/%41/":     {"%zz", "/%41/"},
		"/a%20b/c%20d/": {"a b", "/c%20d/"},
	} {
		t.Run(p, func(t *testing.T) {
			t.Parallel()
			seg, rest := httpserve.CutSegment(p)
			require.Equal(t, want, [2]string{seg, rest})
		})
	}
}

func TestNewRouterRejects(t *testing.T) {
	t.Parallel()

	match := func(string, string, bool) int { return 0 }
	mux := http.NewServeMux()
	for name, tc := range map[string]struct {
		routes httpserve.RouteTable
		assets http.Handler
		mux    http.Handler
	}{
		"no match": {
			routes: httpserve.RouteTable{Patterns: []string{1: "GET /{$}"}},
			mux:    mux,
		},
		"no mux": {
			routes: httpserve.RouteTable{Patterns: []string{1: "GET /{$}"}, Match: match},
		},
		"assets without route": {
			routes: httpserve.RouteTable{Patterns: []string{1: "GET /{$}"}, Match: match},
			assets: http.NotFoundHandler(),
			mux:    mux,
		},
		"invalid pattern": {
			routes: httpserve.RouteTable{Patterns: []string{1: "/{$}"}, Match: match},
			mux:    mux,
		},
		"HEAD": {
			routes: httpserve.RouteTable{Patterns: []string{1: "HEAD /{$}"}, Match: match},
			mux:    mux,
		},
		"CONNECT": {
			routes: httpserve.RouteTable{Patterns: []string{1: "CONNECT /{$}"}, Match: match},
			mux:    mux,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := httpserve.NewRouter(tc.routes, tc.assets, tc.mux)
			require.Error(t, err)
		})
	}
}

// routedCore returns a built core with the routes "GET /a/{$}" and
// "GET /b/{x}/{$}" and a router written as the generator writes one. If
// misroute is set, the router serves /b/1/ with route 1. lastPattern returns
// the pattern a middleware saw.
func routedCore(
	t *testing.T, cfg datapages.ServerConfig, misroute bool,
) (c *httpserve.Core, lastPattern func() string) {
	t.Helper()
	var pattern string
	cfg.Middleware = append(cfg.Middleware, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
			pattern = r.Pattern
		})
	})
	c = mustCore(t, cfg, "")
	c.Mux().HandleFunc("GET /a/{$}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("mux a"))
	})
	c.Mux().HandleFunc("GET /b/{x}/{$}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("mux b " + r.PathValue("x")))
	})
	match := func(method, p string, _ bool) int {
		switch {
		case method != http.MethodGet && method != http.MethodHead:
			return 0
		case p == "/a/" || misroute && p == "/b/1/":
			return 1
		case strings.HasPrefix(p, "/b/"):
			return -1
		}
		return 0
	}
	c.SetRouter(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.EscapedPath()
		route := match(r.Method, p, c.ServesAssets())
		if route > 0 && !c.ServesRoute(r, p, route) {
			route = 0
		}
		switch route {
		case 1:
			c.RouteMatched(r, "GET /a/{$}")
			_, _ = w.Write([]byte("router a"))
		default:
			c.ServeWithMux(w, r)
		}
	}, httpserve.RouteTable{
		Patterns: []string{1: "GET /a/{$}", 2: "GET /b/{x}/{$}"},
		Match:    match,
	})
	c.Build()
	return c, func() string { return pattern }
}

// TestRouterServesRoutesWithoutWildcards tests that the router serves the
// routes without wildcards and passes the rest to the mux, and that a
// middleware sees the pattern of either.
func TestRouterServesRoutesWithoutWildcards(t *testing.T) {
	t.Parallel()

	c, pattern := routedCore(t, datapages.ServerConfig{}, false)
	require.NotNil(t, c.Router)

	require.Equal(t, "router a", serve(t, c, "/a/").Body.String())
	require.Equal(t, "GET /a/{$}", pattern())

	require.Equal(t, "mux b 1", serve(t, c, "/b/1/").Body.String())
	require.Equal(t, "GET /b/{x}/{$}", pattern())

	require.Equal(t, http.StatusNotFound, serve(t, c, "/c/").Code)
	require.Empty(t, pattern())
}

// TestRouterPassesRequestsRoutedWithWildcards tests that a request a ServeMux
// in front of the server routed with a wildcard goes to the mux of the
// server, which replaces the path values that ServeMux set.
func TestRouterPassesRequestsRoutedWithWildcards(t *testing.T) {
	t.Parallel()

	for pattern, want := range map[string]string{
		"/{any...}": "mux a",
		"/":         "router a",
	} {
		t.Run(pattern, func(t *testing.T) {
			t.Parallel()
			c, _ := routedCore(t, datapages.ServerConfig{}, false)
			front := http.NewServeMux()
			front.Handle(pattern, c)
			w := httptest.NewRecorder()
			front.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/a/", nil))
			require.Equal(t, want, w.Body.String())
		})
	}
}

// TestMuxAfterBuildSwitchesToMux tests that a call of Mux after Build makes
// the mux serve every request, since the router doesn't know the routes
// registered from then on, and that it logs this once.
func TestMuxAfterBuildSwitchesToMux(t *testing.T) {
	t.Parallel()

	var log testlog.Buffer
	c, _ := routedCore(t, datapages.ServerConfig{Logger: log.Logger()}, false)
	require.Equal(t, "router a", serve(t, c, "/a/").Body.String())
	log.RequireLines(t)

	c.Mux().HandleFunc("GET /c/{$}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("mux c"))
	})
	_ = c.Mux()
	log.RequireLines(t, `level=WARN msg="net/http.ServeMux routes the requests `+
		`in place of the router of DATAPAGES_EXPERIMENT=router" `+
		`reason="Mux was called after the server was built"`)

	require.Equal(t, "mux a", serve(t, c, "/a/").Body.String())
	require.Equal(t, "mux c", serve(t, c, "/c/").Body.String())
}

// TestRouterOffWithGODEBUG tests that GODEBUG=httpmuxgo121=1, which turns off
// the patterns of net/http.ServeMux, leaves the router uninstalled. net/http
// reads the setting at init, which takes a process of its own.
func TestRouterOffWithGODEBUG(t *testing.T) {
	if os.Getenv("DATAPAGES_TEST_HTTPMUXGO121") == "" {
		t.Parallel()
		cmd := exec.Command(os.Args[0], "-test.run=^TestRouterOffWithGODEBUG$", "-test.v")
		cmd.Env = append(os.Environ(),
			"DATAPAGES_TEST_HTTPMUXGO121=1", "GODEBUG=httpmuxgo121=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Contains(t, string(out), "--- PASS: TestRouterOffWithGODEBUG")
		return
	}
	var log testlog.Buffer
	c, _ := routedCore(t, datapages.ServerConfig{Logger: log.Logger()}, false)
	require.Nil(t, c.Router)
	log.RequireLines(t, `level=WARN msg="net/http.ServeMux routes the requests `+
		`in place of the router of DATAPAGES_EXPERIMENT=router" `+
		`reason="net/http.ServeMux does not match methods and wildcards, `+
		`as with GODEBUG=httpmuxgo121=1"`)
}

// TestRouteCheckInDevMode tests that in dev mode the router compares each
// route it serves with the route of net/http.ServeMux and logs a difference.
func TestRouteCheckInDevMode(t *testing.T) {
	t.Setenv(datapages.EnvVarDevMode, "1")

	var log testlog.Buffer
	c, _ := routedCore(t, datapages.ServerConfig{Logger: log.Logger()}, true)

	require.Equal(t, "router a", serve(t, c, "/a/").Body.String())
	log.RequireLines(t)

	require.Equal(t, "router a", serve(t, c, "/b/1/").Body.String())
	log.RequireLines(t, `level=ERROR msg="router and net/http.ServeMux disagree" `+
		`method=GET target=/b/1/ router="GET /a/{$}" mux="GET /b/{x}/{$}"`)
}

// TestRouteCheckOffOutsideDevMode tests that outside dev mode the router
// skips the comparison, which would route every request twice.
func TestRouteCheckOffOutsideDevMode(t *testing.T) {
	t.Setenv(datapages.EnvVarDevMode, "")
	t.Setenv("TEMPL_DEV_MODE", "")

	var log testlog.Buffer
	c, _ := routedCore(t, datapages.ServerConfig{Logger: log.Logger()}, true)
	require.Equal(t, "router a", serve(t, c, "/b/1/").Body.String())
	log.RequireLines(t)
}

func TestNewCoreExperiment(t *testing.T) {
	t.Setenv(experiment.EnvVar, experiment.NameRouter)
	c := mustCore(t, datapages.ServerConfig{}, "")
	require.True(t, c.Experiment().Router)

	t.Setenv(experiment.EnvVar, "")
	c = mustCore(t, datapages.ServerConfig{}, "")
	require.False(t, c.Experiment().Router)

	t.Setenv(experiment.EnvVar, "nosuchexperiment")
	_, err := httpserve.NewCore(datapages.ServerConfig{}, "")
	require.Error(t, err)
}
