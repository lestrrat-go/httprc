# Changes planned for the next major version

These are changes that would break v3 callers, so they wait for the next major version.

## Ready and Add return the fetch error

In v3, `Ready`, and therefore `Add` with its default `WithWaitReady(true)`, returns only after a fetch has succeeded
or the context has ended. A caller whose endpoint keeps failing learns only that the context ended.
`ResourceBase.ReadyOrErr` reports the fetch error without changing that behavior.

The next major version is expected to:

- make `Ready` and `Add` return the fetch error once a fetch has failed, and
- give `Ready` an option to keep waiting until a fetch succeeds. The option name is not decided.

Background: [#145](https://github.com/lestrrat-go/httprc/pull/145).
