package acceptance_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/romshark/datapages"
	"github.com/romshark/datapages/internal/acceptance/routing/app"
	"github.com/romshark/datapages/internal/acceptance/routing/app/datapagesgen"
	"github.com/romshark/datapages/internal/experiment"
	"github.com/romshark/datapages/internal/testlog"
	"github.com/romshark/datapages/modules/messaging"
	"github.com/romshark/datapages/modules/messaging/inmem"
)

// routeVars are the wildcards of the routes of the app.
var routeVars = []string{
	"value", "s_value", "s_s_value", "rest", "i8", "i16", "i32", "i64", "u8",
	"u16", "u32", "org", "id", "str", "i", "u", "f", "flag", "cat", "slug",
	"name",
}

// newServerWithExperiment builds a server with DATAPAGES_EXPERIMENT=exp.
// routed returns what a middleware saw of the last request after routing.
func newServerWithExperiment(
	t *testing.T, exp string, opts ...datapages.ServerOption,
) (srv *datapagesgen.Server, routed func() string) {
	t.Helper()
	t.Setenv(experiment.EnvVar, exp)
	var last string
	opts = append(opts, datapages.WithMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
			last = fmt.Sprintf("pattern=%q", r.Pattern)
			for _, n := range routeVars {
				if v := r.PathValue(n); v != "" {
					last += fmt.Sprintf(" %s=%q", n, v)
				}
			}
		})
	}))
	s := mustNewServer(t, &app.App{}, inmem.New(messaging.DefaultBrokerChanBuffer), opts...)
	return s.(*datapagesgen.Server), func() string { return last }
}

// TestRouterExperimentInstallsRouter tests that the generated router routes
// the requests only when DATAPAGES_EXPERIMENT lists it.
func TestRouterExperimentInstallsRouter(t *testing.T) {
	for exp, want := range map[string]bool{"router": true, "": false} {
		t.Run(exp, func(t *testing.T) {
			srv, _ := newServerWithExperiment(t, exp)
			require.Equal(t, want, srv.Experiment().Router)
			require.Equal(t, want, srv.Router != nil)
		})
	}
}

// TestRouterExperimentMuxAfterNewServer tests that a handler registered on
// the mux after NewServer serves its route with and without the router,
// which leaves the routing to the mux from then on and logs why.
func TestRouterExperimentMuxAfterNewServer(t *testing.T) {
	for exp, wantLog := range map[string]bool{"router": true, "": false} {
		t.Run(exp, func(t *testing.T) {
			var log testlog.Buffer
			srv, _ := newServerWithExperiment(t, exp, datapages.WithLogger(log.Logger()))
			srv.Mux().HandleFunc("GET /titled/mux/{$}",
				func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte("registered on the mux"))
				})

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/titled/mux/", nil))
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "registered on the mux", w.Body.String())
			const warning = `level=WARN msg="net/http.ServeMux routes the requests ` +
				`in place of the router of DATAPAGES_EXPERIMENT=router" ` +
				`reason="Mux was called after the server was built"`
			if wantLog {
				log.RequireLogged(t, warning)
			} else {
				require.NotContains(t, log.Lines(), warning)
			}
		})
	}
}

// TestRouterExperimentUnknown tests that NewServer fails on an unknown experiment.
func TestRouterExperimentUnknown(t *testing.T) {
	t.Setenv(experiment.EnvVar, "routing")
	_, err := datapages.NewServer[
		app.App,
		datapages.DisableSessions,
		datapages.DisablePrometheus,
		datapagesgen.Server,
	](&app.App{}, inmem.New(messaging.DefaultBrokerChanBuffer))
	require.ErrorContains(t, err, `unknown experiment "routing"`)
}

// TestRouterAnswersLikeMux tests that a server with the generated router gives
// the same status, headers and body as one without it, and leaves a
// middleware the same pattern and path values. The requests reach every page
// and kind of wildcard, and paths the mux redirects or rejects.
func TestRouterAnswersLikeMux(t *testing.T) {
	type answer struct {
		status int
		header http.Header
		body   string
		routed string
	}
	serve := func(srv *datapagesgen.Server, routed func() string, method, url string) answer {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest(method, url, nil))
		h := w.Header().Clone()
		// The pages render the time of the request.
		h.Del("Date")
		return answer{w.Code, h, w.Body.String(), routed()}
	}

	muxSrv, muxRouted := newServerWithExperiment(t, "")
	routerSrv, routerRouted := newServerWithExperiment(t, "router")
	require.Nil(t, muxSrv.Router)
	require.NotNil(t, routerSrv.Router)

	pages := map[string]bool{}
	for _, url := range []string{
		"/",
		"/p/hello/-42/1/2.5/true/",
		"/p/hello/-42/1/2.5/true",
		"/p/a%20b/1/2/3.5/true/",
		"/p/a%2Fb/1/2/3.5/true/",
		"/p/x/notanint/1/2.5/true/",
		"/ints/1/2/3/4/5/6/7/",
		"/q/?term=go&limit=3",
		"/q",
		"/titled/x/",
		"/titled/caf%C3%A9/",
		"/reflect/?q=1",
		"/when/",
		"/shop/books/",
		"/org/acme/item/7/?tab=open&page=2",
		"/c/1/2/three/",
		"/files/",
		"/files/a",
		"/files/a/b/c/",
		"/files/a%2Fb/",
		"/slug/some-slug/",
		"/nothing/",
		"/nothing",
		"/p/",
		"/p/x/1/1/",
		"/p/../titled/x/",
		"//titled/x/",
		"/titled/./x/",
		"/%2F/",
		"/q/%2E/",
	} {
		for _, method := range []string{
			http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
			http.MethodDelete, http.MethodOptions, http.MethodConnect, "QUERY",
		} {
			want := serve(muxSrv, muxRouted, method, url)
			got := serve(routerSrv, routerRouted, method, url)
			require.Equal(t, want, got, "%s %s", method, url)
			if want.status == http.StatusOK {
				pages[want.routed] = true
			}
		}
	}
	// 2 servers answering only errors would agree too. The app has 12 pages,
	// and 2 requests to some of them differ in their path values.
	require.GreaterOrEqual(t, len(pages), 12, "answered with 200: %v", pages)
}
