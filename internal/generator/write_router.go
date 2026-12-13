package generator

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"

	"github.com/romshark/datapages/internal/parser/model"
	"github.com/romshark/datapages/internal/routepattern"
)

// This file writes the router of DATAPAGES_EXPERIMENT=router. It serves the
// requests [net/http.ServeMux] would serve with a route without wildcards and
// passes the rest to the mux. The mux serves a route with wildcards faster,
// because the router could set its path values only with
// [net/http.Request.SetPathValue], which allocates a map.
//
// matchRoute is the literal part of the segment tree of the mux, unrolled into
// nested switches. At each segment it tries a literal and backtracks on a
// miss, which is the precedence of the mux. Where the mux would try a {name}
// or a {name...} next, matchRoute returns -1 and leaves the request to the mux.

type routerRoute struct {
	Route
	num    int
	segs   []routepattern.Segment
	vars   int  // named wildcards
	assets bool // the assets prefix, which exists only with an asset handler
}

// routeNode is a node of the segment tree of 1 method.
type routeNode struct {
	leaf     *routerRoute // the route ending here
	literals []routeEdge
	wild     bool         // a {name} follows
	multi    *routerRoute // the route ending in a {name...} or a trailing slash
}

type routeEdge struct {
	lit  string
	node *routeNode
}

func (n *routeNode) insert(rt *routerRoute, segs []routepattern.Segment) {
	if len(segs) == 0 {
		n.leaf = rt
		return
	}
	seg := segs[0]
	switch {
	case seg.Multi:
		n.multi = rt
	case seg.Wild:
		// matchRoute never looks past a {name}.
		n.wild = true
	default:
		i := slices.IndexFunc(n.literals,
			func(e routeEdge) bool { return e.lit == seg.S })
		if i < 0 {
			n.literals = append(n.literals, routeEdge{lit: seg.S, node: &routeNode{}})
			i = len(n.literals) - 1
		}
		n.literals[i].node.insert(rt, segs[1:])
	}
}

type routerTree struct {
	method string
	root   *routeNode
}

func routerRoutes(m *model.App, assetsURLPrefix string) []*routerRoute {
	var routes []*routerRoute
	for _, r := range Routes(m) {
		routes = append(routes, newRouterRoute(r, len(routes)+1, false))
	}
	if assetsURLPrefix != "" {
		routes = append(routes, newRouterRoute(
			Route{Pattern: "GET " + assetsURLPrefix}, len(routes)+1, true))
	}
	return routes
}

func newRouterRoute(r Route, num int, assets bool) *routerRoute {
	_, segs, ok := routepattern.Parse(r.Pattern)
	if !ok {
		// validateModel rejects a model with a route that doesn't parse.
		panic(fmt.Sprintf("generator: route pattern %q does not parse", r.Pattern))
	}
	n := 0
	for _, s := range segs {
		if s.Wild && s.S != "" {
			n++
		}
	}
	return &routerRoute{Route: r, num: num, segs: segs, vars: n, assets: assets}
}

// buildRouterTrees returns 1 tree per method in a stable order, GET first.
func buildRouterTrees(routes []*routerRoute) []routerTree {
	var trees []routerTree
	for _, r := range routes {
		method, _, _ := routepattern.Parse(r.Pattern)
		i := slices.IndexFunc(trees,
			func(t routerTree) bool { return t.method == method })
		if i < 0 {
			trees = append(trees, routerTree{method: method, root: &routeNode{}})
			i = len(trees) - 1
		}
		trees[i].root.insert(r, r.segs)
	}
	slices.SortFunc(trees, func(a, b routerTree) int {
		if (a.method == "GET") != (b.method == "GET") {
			if a.method == "GET" {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.method, b.method)
	})
	return trees
}

// routerCode is what writeRouterCode needs besides the routes.
type routerCode struct {
	// suffix ends the names of the package-level declarations.
	suffix string
	// recv is the receiver type of serveRoute, which embeds an
	// httpserve.Router.
	recv string
	// doc is the doc comment of serveRoute.
	doc string
	// call writes the call of the handler of rt.
	call func(rt *routerRoute, indent int)
}

// writeRouterCode writes routePatterns, matchRoute and routeTable, all with
// c.suffix, and serveRoute on c.recv.
func (w *Writer) writeRouterCode(routes []*routerRoute, c routerCode) {
	sfx := c.suffix
	assets := 0
	w.Linef(0, "")
	w.Linef(0, "// routePatterns%s holds the pattern of each route by number.", sfx)
	w.Linef(0, "var routePatterns%s = [...]string{", sfx)
	for _, rt := range routes {
		w.Linef(1, "%d: %s,", rt.num, strconv.Quote(rt.Pattern))
		if rt.assets {
			assets = rt.num
		}
	}
	w.Line(0, "}")

	w.Linef(0, "")
	w.Linef(0, "// matchRoute%s returns the route without wildcards net/http.ServeMux", sfx)
	w.Line(0, "// matches to method and the escaped path p0, 0 if it matches none, or -1")
	w.Line(0, "// if it may match a route with wildcards. It skips the route of the assets")
	w.Line(0, "// unless assets is set.")
	w.Linef(0, "func matchRoute%s(method, p0 string, assets bool) int {", sfx)
	w.writeRouterSwitch(buildRouterTrees(routes))
	w.Line(1, "return 0")
	w.Line(0, "}")

	w.Linef(0, "")
	w.Linef(0, "var routeTable%s = httpserve.RouteTable{", sfx)
	w.Linef(1, "Patterns: routePatterns%s[:],", sfx)
	w.Linef(1, "Assets:   %d,", assets)
	w.Linef(1, "Match:    matchRoute%s,", sfx)
	w.Line(0, "}")

	w.Linef(0, "")
	w.Raw(c.doc)
	w.Linef(0, "func (s %s) serveRoute(w http.ResponseWriter, r *http.Request) {", c.recv)
	// Passing r to the mux is always right, which leaves the checks of
	// ServesRoute to the requests the router would serve.
	w.Line(1, "p := r.URL.EscapedPath()")
	w.Linef(1, "route := matchRoute%s(r.Method, p, s.ServesAssets())", sfx)
	w.Line(1, "if route > 0 && !s.ServesRoute(r, p, route) {")
	w.Line(2, "route = 0")
	w.Line(1, "}")
	w.Line(1, "switch route {")
	for _, rt := range routes {
		if rt.vars > 0 {
			continue
		}
		w.Linef(1, "case %d:", rt.num)
		w.Linef(2, "s.RouteMatched(r, %s)", strconv.Quote(rt.Pattern))
		if rt.assets {
			w.Line(2, "s.ServeAssets(w, r)")
			continue
		}
		c.call(rt, 2)
	}
	w.Line(1, "default:")
	w.Line(2, "s.ServeWithMux(w, r)")
	w.Line(1, "}")
	w.Line(0, "}")
}

// writeRouterSwitch writes a switch over method with 1 case per tree, which
// returns the route that matches p0.
func (w *Writer) writeRouterSwitch(trees []routerTree) {
	w.Line(1, "switch method {")
	for _, t := range trees {
		if t.method == "GET" {
			// validateModel rejects HEAD routes, which leaves GET to match HEAD.
			w.Line(1, `case "GET", "HEAD":`)
		} else {
			w.Linef(1, "case %s:", strconv.Quote(t.method))
		}
		w.writeRouteNode(t.root, 0, 2)
	}
	w.Line(1, "}")
}

// writeRouteNode writes the code that matches p<depth>, the rest of the path,
// against the routes below n. A miss falls through to the next branch of the
// parent, which is how the router backtracks.
func (w *Writer) writeRouteNode(n *routeNode, depth, indent int) {
	p := "p" + strconv.Itoa(depth)
	if n.leaf != nil {
		w.Linef(indent, `if %s == "" {`, p)
		w.writeRouteReturn(n.leaf, indent+1)
		w.Line(indent, "}")
	}
	if len(n.literals) == 0 && !n.wild && n.multi == nil {
		return
	}
	w.Linef(indent, `if %s != "" {`, p)
	indent++

	seg := "seg" + strconv.Itoa(depth+1)
	literals := slices.SortedFunc(slices.Values(n.literals),
		func(a, b routeEdge) int { return cmp.Compare(a.lit, b.lit) })
	switch len(literals) {
	case 0:
	case 1:
		w.Linef(indent, "%s, p%d := httpserve.CutSegment(%s)", seg, depth+1, p)
		w.Linef(indent, "if %s == %s {", seg, strconv.Quote(literals[0].lit))
		w.writeRouteNode(literals[0].node, depth+1, indent+1)
		w.Line(indent, "}")
	default:
		w.Linef(indent, "%s, p%d := httpserve.CutSegment(%s)", seg, depth+1, p)
		w.Linef(indent, "switch %s {", seg)
		for _, e := range literals {
			w.Linef(indent, "case %s:", strconv.Quote(e.lit))
			w.writeRouteNode(e.node, depth+1, indent+1)
		}
		w.Line(indent, "}")
	}
	if n.wild {
		// The mux tries the {name} next, which never matches the trailing
		// slash. Without a literal, the escaped p is compared, which sends a
		// "%2F" segment to the mux as well.
		if len(literals) > 0 {
			w.Linef(indent, `if %s != "/" {`, seg)
		} else {
			w.Linef(indent, `if %s != "/" {`, p)
		}
		w.Line(indent+1, "return -1")
		w.Line(indent, "}")
	}

	if rt := n.multi; rt != nil {
		// A {name...} or a trailing slash matches any rest. The mux tries
		// nothing after it.
		if rt.vars > 0 {
			w.Line(indent, "return -1")
		} else {
			w.writeRouteReturn(rt, indent)
		}
	}

	indent--
	w.Line(indent, "}")
}

func (w *Writer) writeRouteReturn(rt *routerRoute, indent int) {
	if rt.assets {
		w.Linef(indent, "if assets {")
		w.Linef(indent+1, "return %d", rt.num)
		w.Line(indent, "}")
		return
	}
	w.Linef(indent, "return %d", rt.num)
}

// writeRouter writes the router of DATAPAGES_EXPERIMENT=router.
func (w *Writer) writeRouter(m *model.App) {
	w.writeRouterCode(routerRoutes(m, w.assetsURLPrefix), routerCode{
		recv: "*Server",
		doc: `// serveRoute serves r as net/http.ServeMux would. It passes r to the mux
// unless the mux would serve it with a route without wildcards.
// setupHandlers installs it when DATAPAGES_EXPERIMENT lists router.
`,
		call: func(rt *routerRoute, indent int) {
			w.Linef(indent, "%s{s}.%s(w, r)", handlerRecvType(rt.Owner), rt.Handler)
		},
	})
}
