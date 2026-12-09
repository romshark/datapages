# Acceptance cases

Each directory here with a `go.mod` is 1 case: an application,
the code generated from it, and the tests that send it requests over HTTP.

Reading generated code as text checks 1 version of it. These cases send
requests and read responses, which checks the behaviour every version must provide.

A case is a module of its own, which keeps it out of `go build ./...` and
`go test ./...` of the root module. The generated code is committed,
and a case runs by hand:

```sh
(cd internal/acceptance/routing && GORACE=atexit_sleep_ms=0 go test -race ./...)
```

A binary built with `-race` sleeps 1s before it exits, which lets a goroutine still
running report a race. `GORACE=atexit_sleep_ms=0` drops the sleep, which halves the
run of a small case. The cleanup of `datapagestest` waits for the server's
connections to close, which leaves few goroutines running at exit.

`mage genDatapages` regenerates every case and every example.

## The runner

[`acceptance_test.go`](acceptance_test.go) is a plain test package of the root module.
Per case it:

1. scans the module for its `datapages.NewServer` calls, parses each `app` package
   they name, generates into a temporary directory, and compares the result with the
   committed `app/datapagesgen`.
   A difference fails with *run: mage genDatapages*.
   The case then runs what the generator writes today;
2. runs `go test -race -count=1 -coverpkg=<generated packages> ./...` inside the
   module and merges the coverage profile.

`go test ./internal/acceptance/ -run 'TestAcceptance/routing'` runs 1 case.
`-short` skips all of them.

A case gets `-timeout` set to 1/2 of the time the runner has left. A case that
hangs then times out before the runner, which prints the goroutine dump of the
case and the name of the test that hung.

Don't pass `-race` to the runner. It only shells out `go test` per case, and each
case is already run with the race detector. What the outer flag instruments is
the parser and the generator inside `requireGeneratedIsCurrent`, which triples
the wall time of the run and covers no shipped code.

The flag `-parallel` bounds how many cases run in parallel. It defaults to `GOMAXPROCS`.

3 rules a new test has to keep:

- Anything reaching the NATS server has to go through `brokers.Conn`,
  which serializes it against the other tests of the case.
  1 server serves the whole case and its subject space is shared.
- Building a server sets the package-level logger of the generated `href` package.
  `contract.Run` runs its `ExternalHref` test before it starts the parallel ones,
  and the `TestContract` of a case therefore does not call `t.Parallel`.
- No request goes over `http.DefaultTransport`, which `http.DefaultClient`,
  `http.Get` and an `http.Client` without a `Transport` use. Send through
  `datapagestest`, `Visitor.Client` or a transport the test creates.
  `httptest.Server.Close` closes the idle connections of `http.DefaultTransport`,
  and net/http returns a connection to the idle pool before it hands over a
  response without a body. A parallel test closing its server in that window
  fails the request with `http: CloseIdleConnections called`.

`minimal` carries `tools/gen.go`, a `//go:build ignore` command whose
`NewServer` call contradicts the real one. The scan skips what no build compiles,
or generating the module fails before any test runs.
A GOOS-specific file is not that and stays in the scan.

`anonstreams`, `events`, `sessions` and `wildcardsubjects` assert against both
brokers datapages ships. Their `TestMain` runs `brokers.Main`, which starts a
real NATS server in a container and needs a running Docker daemon.
Without one they fail with *starting NATS container*.
Every other case runs on the in-memory broker and needs nothing.

## Writing a case

Copy an existing case for the layout, rewrite `go.mod`, then run
`mage genDatapages`. The `cmd/server` a case carries is
generated once and committed; every run compiles it.

`mustNewServer` in `newserver_test.go` wraps `datapages.NewServer` with the
case's 4 type arguments and fails the test on a configuration error, which
no test can carry on from.

## Sending requests

A case sends its requests with [`datapagestest`](../../datapagestest), the package
an application's tests use. A visitor loads pages, sends actions and holds streams
the way a browser running Datastar does, over in-memory connections. The package
names no generated code: a case keeps everything the model decides.

A request a browser does not send goes through the visitor's `Client`: a stream
under a forged instance id, a stream refused at the instance cap, a stream request
with a header of its own. See [`statefulpages`](statefulpages/acceptance_test.go).
A test that needs a real socket, such as one of `ListenAndServe`, dials its own.

A test shows that an event did not reach a stream with `Stream.Absent` and an
anchor: an event published afterwards that the stream does receive. The brokers
deliver in publication order, which makes the anchor arrive after anything
published before it. See [`events`](events/events_test.go). A fixed wait passes
when the event arrives after it, and slows every run by its length.

Event streams and bodies of at least 256 bytes are compressed when the request
names an encoding. `Visitor.Send` asks for `Accept-Encoding: identity` unless the
request names one, which makes what a test reads the bytes the handler wrote.
The in-memory broker matches NATS subjects. `*` covers 1 token, and `>` covers
the rest. See `wildcardsubjects`.

## Where the calls live

A case usually keeps 1 `datapages.NewServer` call in `cmd/server/main.go` and
1 in `newserver_test.go`. A module is not held to that:

- `multicall` builds 1 application from 4 packages: the command, a library
  package beside it, one under `internal/`, and the test package. Every call
  names the same app and the same 4 type arguments, which every call naming
  the same app package has to do. The case builds a server from each constructor and
  asserts they serve the same routes.
- `multiapp` builds 2 applications whose type arguments are the opposite of
  each other: `app/frontend` names a session type and
  `datapages.DisablePrometheus`, `app/admin` names `datapages.DisableSessions`
  and `datapages.EnablePrometheus`. Neither is a property of the module. 1 run
  generates the session handling into one package and the metrics
  instrumentation into the other, and each generated server refuses the option
  it was not generated for. Both `NewServer` calls sit in `serve/` subpackages;
  the command picks one at startup. `instances_test.go` then runs 4 servers
  at once, 2 per app, which is where package-level state in generated code
  would show.

Neither case asserts what the scan read. A call the scan misses generates
nothing, and the case stops compiling.

### Configuration

A case configures nothing. What shapes generation is in the code: the app directory,
the generated package and the metrics mode are the type arguments of the
`datapages.NewServer` calls the module holds, wherever they are written,
which `serverscan.Scan` reads, and the assets come from the `embed.FS` the app package
declares. No case carries a `datapages.yaml`.

The runner reads an optional `acceptance.json` next to the `go.mod`
(`readCaseOptions` in `acceptance_test.go`) with 1 field, `no_race`, which
drops the race detector for that case. Add the file only when a case is too
slow or too noisy under `-race`, and say in the case why.

## The shared contract suite

[`contract`](contract) holds the assertions that apply to every generated server,
whatever the application: the page shell, compression, URL canonicalization,
`ListenAndServe`, `ListenAndServeTLS`, `Shutdown` closing open streams,
the `main.go` options, opening and reopening an SSE stream, an event dispatched from
an action arriving on it, per-tab state released when its stream closes,
and every URL `href` and `action` build addressing a real route.

The server is generated per model. The same assertion therefore runs against
different code in each case. A case joins with 1 `TestContract` that fills in
a `contract.Case`; every `contract_case_test.go` here is an example. See
[`minimal`](minimal/contract_case_test.go).

The generated package differs per case, and the suite cannot name it. `Case`
therefore carries the generated symbols the assertions need. `contract.Opt`
adapts an option constructor and `contract.Options` converts the values back on
the way in. Fields left nil skip the assertions that need them.

## Recording a defect

The suite has no way to record an open defect: a case either passes or the
build is broken. Cover a defect the framework has not fixed yet with a case
that asserts what the framework does today. Name it after that behaviour,
and say at the assertion what the correct one would be:

```go
// Fixing this turns the case red here,
// which is the signal to assert the correct behaviour instead.
require.Equal(t, http.StatusOK, resp.Status,
	"a URL no page claims is still answered with 200")
```

[`TestCompileFixtures`](../generator/compile_test.go) builds the generated code
of every parser fixture. It accepts no exceptions.
