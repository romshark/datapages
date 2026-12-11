package generator

// WriteRouter writes the router of the routes of patterns as writeRouter
// writes it for an application: routePatterns, matchRoute and routeTable, each
// ending in suffix, and serveRoute on recv. assets is the pattern of the
// assets prefix, empty for none. In place of a handler, serveRoute calls
//
//	s.handle(w, r, route)
//
// The file needs imports of net/http and httpserve.
func WriteRouter(suffix, recv string, patterns []string, assets string) []byte {
	var routes []*routerRoute
	for _, p := range patterns {
		routes = append(routes, newRouterRoute(Route{Pattern: p}, len(routes)+1, false))
	}
	if assets != "" {
		routes = append(routes, newRouterRoute(Route{Pattern: assets}, len(routes)+1, true))
	}
	w := &Writer{}
	w.writeRouterCode(routes, routerCode{
		suffix: suffix,
		recv:   recv,
		doc:    "// serveRoute answers r as net/http.ServeMux would.\n",
		call: func(rt *routerRoute, indent int) {
			w.Linef(indent, "s.handle(w, r, %d)", rt.num)
		},
	})
	return w.Buf
}
