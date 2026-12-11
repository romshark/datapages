package generator_test

import (
	"bytes"
	_ "embed"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/romshark/datapages/internal/generator"
	"github.com/romshark/datapages/internal/routepattern"
)

//go:embed testdata/routerharness_test.go.txt
var routerHarness []byte

var (
	routerBench = flag.Bool("routerbench", false,
		"run the benchmarks of TestRouterMatchesServeMux and log their results")
	routerFuzz = flag.Duration("routerfuzz", 0,
		"fuzz the routers of TestRouterMatchesServeMux for this long")
	routerSeed = flag.Uint64("routerseed", 1,
		"seed of the random route sets of TestRouterMatchesServeMux")
	routerRandomSets = flag.Int("routersets", 150,
		"number of random route sets of TestRouterMatchesServeMux")
)

type routerSet struct {
	patterns []string
	// assets is the pattern of the assets prefix, empty for none.
	assets string
}

// routerSets are route shapes the parser produces rarely or never, which the
// router must still match as net/http.ServeMux does.
var routerSets = map[string]routerSet{
	// A literal that fails further down falls back to the wildcard beside it.
	"backtracking": {patterns: []string{
		"GET /", "GET /a/c/d/{$}", "GET /a/{x}/e/{$}", "GET /a/{x}/{y}/{$}",
		"GET /a/c/{$}", "GET /b/{x}/c/{y}/{$}", "GET /b/{x}/{$}",
	}},
	"wildcards": {patterns: []string{
		"GET /", "GET /docs/{path...}", "GET /docs/intro/{$}",
		"GET /docs/intro/_$/{$}", "GET /files/{dir}/{rest...}",
	}},
	"root wildcard": {patterns: []string{
		"GET /", "GET /{user}/{$}", "GET /{user}/posts/{id}/{$}",
		"POST /{user}/follow/{$}", "GET /about/{$}",
	}},
	"methods": {patterns: []string{
		"GET /", "GET /x/{$}", "POST /x/{$}", "PUT /x/{$}", "DELETE /x/{id}/{$}",
		"PATCH /x/{id}/{$}", "QUERY /q/{$}", "POST /x/{id}/{$}", "OPTIONS /o/{$}",
	}},
	// The mux unescapes a pattern literal and the segment it compares it with.
	"escaped": {patterns: []string{
		"GET /", "GET /caf%C3%A9/{$}", "GET /a%2Fb/{$}", "GET /100%25/{$}",
		"POST /caf%C3%A9/{id}/{$}", "GET /x%20y/{$}", "GET /e/{v...}",
	}},
	"no catch-all": {patterns: []string{"GET /{$}", "GET /x/{$}", "POST /{$}"}},
	"no trailing slash": {patterns: []string{
		"GET /", "GET /exact", "GET /exact/{$}", "GET /e/{x}", "POST /p",
	}},
	"prefixes": {patterns: []string{
		"GET /a/", "GET /a/b/", "POST /a/", "GET /c/{x}/", "GET /c/d/{$}",
	}},
	"assets": {
		patterns: []string{"GET /", "GET /page/{$}", "GET /page/{x}/{$}"},
		assets:   "GET /static/",
	},
	"nested assets": {
		patterns: []string{"GET /", "GET /assets/{$}", "GET /{x}/img/"},
		assets:   "GET /assets/img/",
	},
}

// TestRouterMatchesServeMux tests that the router of DATAPAGES_EXPERIMENT=router
// answers requests as net/http.ServeMux does: the same handler with the same
// path values and pattern, and otherwise the same status, headers and body.
// It also tests that the router serves every route without wildcards itself
// and allocates nothing for it. README.md describes the harness.
func TestRouterMatchesServeMux(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a module")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	sets := maps.Clone(routerSets)
	maps.Copy(sets, committedRouteSets(t, repoRoot))
	rnd := rand.New(rand.NewPCG(*routerSeed, 0))
	for i := range *routerRandomSets {
		sets[fmt.Sprintf("random %d", i)] = randomRouteSet(rnd)
	}

	mod := t.TempDir()
	writeModuleFiles(t, mod, "routerharness", repoRoot)

	var src bytes.Buffer
	src.WriteString(generator.GeneratedHeader + `

package routerharness

import (
	"net/http"

	"github.com/romshark/datapages/runtime/httpserve"
)
`)
	names := slices.Sorted(maps.Keys(sets))
	for i, name := range names {
		set := sets[name]
		recv := fmt.Sprintf("router%d", i)
		fmt.Fprintf(&src, "\ntype %s struct{ *harness }\n", recv)
		src.Write(generator.WriteRouter(strconv.Itoa(i), recv, set.patterns, set.assets))
	}
	src.WriteString("\nvar routeSets = []*routeSet{\n")
	for i, name := range names {
		set := sets[name]
		fmt.Fprintf(&src, "\t{name: %q, patterns: %#v, assets: %q, table: routeTable%d,\n"+
			"\t\tserve: func(h *harness) func(http.ResponseWriter, *http.Request) "+
			"{ return router%d{h}.serveRoute }},\n",
			name, set.patterns, set.assets, i, i)
	}
	src.WriteString("}\n")
	require.NoError(t, os.WriteFile(
		filepath.Join(mod, "router_gen.go"), src.Bytes(), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(mod, "harness_test.go"), routerHarness, 0o644))

	run := func(args ...string) string {
		cmd := exec.Command("go", args...)
		cmd.Dir = mod
		// GOPROXY=off: see TestCompileFixtures.
		cmd.Env = append(os.Environ(), "GOPROXY=off", "GOFLAGS=-mod=mod")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "go %s:\n%s",
			strings.Join(args, " "), strings.TrimSpace(string(out)))
		return string(out)
	}
	run("vet", ".")
	run("test", "-count=1", ".")
	if *routerFuzz > 0 {
		t.Log(run("test", "-run=^$", "-fuzz=^FuzzRouterMatchesServeMux$",
			"-fuzztime="+routerFuzz.String(), "."))
	}
	if *routerBench {
		t.Log(run("test", "-run=^$", "-bench=.", "-benchmem", "-count=1", "."))
	}
}

// committedRouteSets returns the routes of every application of the
// repository, read from routePatterns and routeTable in its committed
// datapagesgen. TestExamplesAreUpToDate and the acceptance suite keep them
// what the generator writes.
func committedRouteSets(t *testing.T, repoRoot string) map[string]routerSet {
	t.Helper()
	var files []string
	for _, g := range []string{
		"example/*/app/datapagesgen/app_gen.go",
		"example/*/app/*/datapagesgen/app_gen.go",
		"internal/acceptance/*/app/datapagesgen/app_gen.go",
		"internal/acceptance/*/app/*/datapagesgen/app_gen.go",
		"internal/cmd/toxic/ui/datapagesgen/app_gen.go",
	} {
		m, err := filepath.Glob(filepath.Join(repoRoot, g))
		require.NoError(t, err)
		files = append(files, m...)
	}
	require.Greater(t, len(files), 30, "committed applications")

	sets := map[string]routerSet{}
	for _, file := range files {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		var patterns []string
		assets := 0
		ast.Inspect(f, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 ||
				vs.Names[0].Name != "routePatterns" && vs.Names[0].Name != "routeTable" {
				return true
			}
			lit, ok := vs.Values[0].(*ast.CompositeLit)
			if !ok {
				return true
			}
			for _, e := range lit.Elts {
				kv := e.(*ast.KeyValueExpr)
				switch vs.Names[0].Name {
				case "routePatterns":
					p, err := strconv.Unquote(kv.Value.(*ast.BasicLit).Value)
					require.NoError(t, err)
					patterns = append(patterns, p)
				case "routeTable":
					if kv.Key.(*ast.Ident).Name == "Assets" {
						assets, err = strconv.Atoi(kv.Value.(*ast.BasicLit).Value)
						require.NoError(t, err)
					}
				}
			}
			return true
		})
		rel, err := filepath.Rel(repoRoot, filepath.Dir(filepath.Dir(file)))
		require.NoError(t, err)
		require.NotEmpty(t, patterns, "routePatterns of %s", rel)
		set := routerSet{patterns: patterns}
		if assets != 0 {
			// The generator numbers the assets prefix last.
			require.Equal(t, len(patterns), assets, "assets route of %s", rel)
			set.patterns, set.assets = patterns[:assets-1], patterns[assets-1]
		}
		sets["app "+filepath.ToSlash(rel)] = set
	}
	return sets
}

// randomRouteSet returns up to 20 patterns of the methods the parser
// produces, which net/http.ServeMux registers together without a conflict.
func randomRouteSet(rnd *rand.Rand) routerSet {
	methods := []string{"GET", "GET", "GET", "POST", "POST", "PUT", "PATCH", "DELETE", "QUERY"}
	literals := []string{
		"a", "b", "c", "ab", "_$", "x%20y", "caf%C3%A9", "a%2Fb", "100%25", "%61",
	}
	mux := http.NewServeMux()
	accepts := func(p string) (ok bool) {
		if _, _, ok := routepattern.Parse(p); !ok {
			return false
		}
		defer func() {
			if recover() != nil {
				ok = false
			}
		}()
		mux.HandleFunc(p, func(http.ResponseWriter, *http.Request) {})
		return true
	}
	segment := func(vars *int) string {
		if rnd.IntN(3) == 0 {
			*vars++
			return fmt.Sprintf("{v%d}", *vars)
		}
		return literals[rnd.IntN(len(literals))]
	}

	var set routerSet
	if rnd.IntN(2) == 0 && accepts("GET /") {
		set.patterns = append(set.patterns, "GET /")
	}
	for range 1 + rnd.IntN(20) {
		var b strings.Builder
		vars := 0
		for range rnd.IntN(4) {
			b.WriteString("/" + segment(&vars))
		}
		switch rnd.IntN(4) {
		case 0:
			b.WriteString("/{$}")
		case 1:
			b.WriteString("/")
		case 2:
			b.WriteString("/{rest...}")
		default:
			b.WriteString("/" + segment(&vars))
		}
		p := methods[rnd.IntN(len(methods))] + " " + b.String()
		if accepts(p) {
			set.patterns = append(set.patterns, p)
		}
	}
	if rnd.IntN(3) == 0 {
		p := "GET /" + literals[rnd.IntN(len(literals))] + "/"
		if rnd.IntN(2) == 0 {
			p += literals[rnd.IntN(len(literals))] + "/"
		}
		if accepts(p) {
			set.assets = p
		}
	}
	if len(set.patterns) == 0 {
		set.patterns = []string{"GET /{$}"}
	}
	return set
}
