// Package routepattern parses net/http ServeMux route patterns.
package routepattern

import (
	"iter"
	"net/url"
	"strings"
)

// Segment is a path segment of a pattern, as [net/http.ServeMux] parses it.
type Segment struct {
	// S is the unescaped literal or the wildcard name. {$} is the literal "/",
	// and a trailing slash is a Multi wildcard without a name.
	S     string
	Wild  bool // {name} or {name...}
	Multi bool // {name...} or a trailing slash
}

// Parse splits a pattern such as "GET /post/{slug}/{$}" into its method and
// path segments, as [net/http.ServeMux] does. Unlike the mux, it requires a
// method and rejects a host. It does not reject every pattern the mux rejects,
// such as one with a duplicate wildcard name.
func Parse(pattern string) (method string, segs []Segment, ok bool) {
	method, p, ok := strings.Cut(pattern, " ")
	if !ok || method == "" || !strings.HasPrefix(p, "/") {
		return "", nil, false
	}
	for p != "" {
		p = p[1:]
		if p == "" {
			segs = append(segs, Segment{Wild: true, Multi: true})
			break
		}
		var seg string
		if i := strings.IndexByte(p, '/'); i >= 0 {
			seg, p = p[:i], p[i:]
		} else {
			seg, p = p, ""
		}
		if !strings.HasPrefix(seg, "{") {
			if u, err := url.PathUnescape(seg); err == nil {
				// The mux matches an invalid escape as it is written.
				seg = u
			}
			segs = append(segs, Segment{S: seg})
			continue
		}
		name, ok := strings.CutSuffix(seg[1:], "}")
		if !ok {
			return "", nil, false
		}
		if name == "$" {
			if p != "" {
				return "", nil, false
			}
			segs = append(segs, Segment{S: "/"})
			break
		}
		name, multi := strings.CutSuffix(name, "...")
		if name == "" || multi && p != "" {
			return "", nil, false
		}
		segs = append(segs, Segment{S: name, Wild: true, Multi: multi})
	}
	return method, segs, true
}

// Vars returns an iterator over the wildcard variable names in a route pattern
// like /foo/{id}/bar/{slug}. It skips the special {$} exact-match marker
// and strips the {name...} trailing wildcard suffix.
func Vars(route string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for {
			i := strings.IndexByte(route, '{')
			if i < 0 {
				return
			}
			route = route[i+1:]
			j := strings.IndexByte(route, '}')
			if j < 0 {
				return
			}
			name := route[:j]
			route = route[j+1:]
			name = strings.TrimSuffix(name, "...")
			if name != "$" && name != "" {
				if !yield(name) {
					return
				}
			}
		}
	}
}

// EndsInWildcard reports whether the route's last segment is a {name...} wildcard,
// which matches the rest of the path.
func EndsInWildcard(route string) bool {
	last := route[strings.LastIndex(route, "/")+1:]
	return strings.HasPrefix(last, "{") && strings.HasSuffix(last, "...}")
}

// WithTrailingSlash strips any {$} suffix and ensures a trailing slash.
//   - "/settings" -> "/settings/"
//   - "/user/{name}/{$}" -> "/user/{name}/"
//   - "/" -> "/"
func WithTrailingSlash(route string) string {
	route = strings.TrimSuffix(route, "{$}")
	if !strings.HasSuffix(route, "/") {
		return route + "/"
	}
	return route
}

// StreamPath returns the path the SSE stream of a page route is served under:
//   - "/settings/" -> "/settings/_$/"
//   - "/post/{slug}/" -> "/post/{slug}/_$/"
//   - "/" -> "/_$/"
func StreamPath(route string) string { return WithTrailingSlash(route) + "_$/" }

// Segments splits a route into alternating literal and variable segments:
//
//	URL = literals[0] + vars[0] + literals[1] + ... + literals[len(literals)-1]
//
// The last literal carries the trailing slash.
func Segments(route string) (literals []string, vars []string) {
	r := strings.TrimSuffix(route, "{$}")
	r = strings.TrimSuffix(r, "/")

	// pending holds the literal a nameless wildcard did not get to close.
	// It contributes no variable, so a literal of its own would break the
	// invariant above and the callers index params[i-1] off the end.
	pending := ""
	for {
		i := strings.IndexByte(r, '{')
		if i < 0 {
			if pending+r == "" {
				literals = append(literals, "/")
			} else {
				literals = append(literals, pending+r+"/")
			}
			return literals, vars
		}
		lit := pending + r[:i]
		r = r[i+1:]

		j := strings.IndexByte(r, '}')
		if j < 0 {
			literals = append(literals, lit)
			return literals, vars
		}
		name := strings.TrimSuffix(r[:j], "...")
		r = r[j+1:]
		if name == "$" || name == "" {
			pending = lit
			continue
		}
		literals = append(literals, lit)
		vars = append(vars, name)
		pending = ""
	}
}
