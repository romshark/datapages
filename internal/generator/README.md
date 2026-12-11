# Generator tests

4 tests answer the questions below. Each of the other tests in this package
pins 1 rule of the generator.

| test | question |
| ---- | -------- |
| [`TestCompileFixtures`](compile_test.go) | does the generator emit code that builds, for every model shape the parser accepts? |
| [`TestGeneratePartialModels`](partial_test.go) | does the generator refuse an application the parser rejected, without writing anything? |
| [`TestExamplesAreUpToDate`](generator_test.go) | is the generated code committed under `example/` still what the generator produces? |
| [`TestRouterMatchesServeMux`](router_test.go) | does the router of `DATAPAGES_EXPERIMENT=router` answer every request as `net/http.ServeMux` does? |

What the generated code does when it runs is answered outside this package,
by the acceptance cases under [../acceptance](../acceptance). Each is an
application with its generated code committed next to it, tested over HTTP.

3 tests read generated source. `TestExamplesAreUpToDate` reads it because the
committed files are the artifact. `TestError500PageReportsWithoutRenderingItself`
and `TestError404PageReportsWithoutRenderingItself` read it because running the
code they check overflows the stack and takes the rest of the test binary with it.
Every other assertion is a request, a response, a call to a generated function,
or a value the application recorded while a generated handler ran.

## TestCompileFixtures

Every acceptance case builds its module too. This looks redundant. It is not,
for 3 reasons:

- A fixture whose generated code does not compile cannot be an acceptance case.
  A module that does not build never reaches an assertion. This test accepts no
  exceptions.
- A `go build` per fixture is cheap and reuses fixtures the parser maintains. A
  fixture added by parser work is covered the day it lands.
- It builds the app package in a directory named `pages` while the package is
  named `app`. The directory is whatever the `datapages.NewServer` call points
  at and the package name is whatever the source declares, so the 2 need not match.
  No acceptance case uses that combination.

## TestGeneratePartialModels

The parser returns a partial model next to its errors, and any caller can pass
that model to `Generate`. It describes an application nobody wrote. `Generate`
validates it and returns an error. It also writes nothing unless every file
renders. On error the destination is left as it was.

`datapages gen` parses and checks every app of the module before it generates
any. An app that fails keeps the code an earlier run generated for it. A
package that was never generated is written as stubs. Stubs hold no
application code and let the import resolve. See `TestGenFailure*` and
`TestGenSubjectAcrossApps` in [../cmd/cmd_test.go](../cmd/cmd_test.go).

## TestRouterMatchesServeMux

The router of `DATAPAGES_EXPERIMENT=router` must answer every request as
`net/http.ServeMux` does. The test writes a router with `WriteRouter` of
[export_test.go](export_test.go) for each route set into a temporary module,
next to [testdata/routerharness_test.go.txt](testdata/routerharness_test.go.txt).
The route sets are the shapes of `routerSets` in
[router_test.go](router_test.go), the routes of every application committed in
the repository and 150 random sets. `-routersets` and `-routerseed` change the
random sets.

The harness sends each request to the router and to a mux with the same
routes, on their own and behind a `ServeMux` that routed the request before.
Status, headers, body, `r.Pattern` and `r.PathValue` must be equal in the
handler and after it. The requests combine paths built from the patterns and
300 random paths per set with 12 methods, queries, HTTP/1.0, the asterisk
request, path values set before routing and URLs a handler rewrote. The
harness also checks that the router serves each route without wildcards
itself and allocates nothing for it.

`-routerfuzz=1m` also fuzzes the method, the target and the route set.
`-routerbench` runs `BenchmarkRouter` and `BenchmarkServeMux` and logs the
results.

The acceptance cases run the router in a server, with every route it serves
compared with the mux. See [../acceptance/README.md](../acceptance/README.md).

## Coverage

`mage coverage` reports how much of this package the suite runs, next to how
much of the code it writes the acceptance cases run.

```
generator (./internal/generator/...):  92.6% of statements
code it generates:           78.4% of statements (run by the acceptance cases)
```
