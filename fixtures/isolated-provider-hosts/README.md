# isolated-provider-hosts: the operator-listed provider gateway host grammar (PRD #4322 M3, D41)

An isolated-lane Claude run may reach a provider gateway only when the operator listed the
gateway's exact host name. The list is written once, as `workers.isolatedLane.providerHosts` in the
chart, and read twice: the chart renders it into the lane's network policies and into the api's
`UZI_ISOLATED_PROVIDER_HOSTS`, and the api parses that variable at boot. Both sides must agree on
what counts as a host name, or the chart would open an address the api refuses (or the reverse).
This fixture pins both to one rule.

The rule. A name is accepted when all of these hold, and refused when any fails:

| check | accepted |
|---|---|
| characters | only lowercase ASCII letters, digits, hyphens and dots (so no uppercase, `*`, scheme, port, path, query, `@`, space, `:`, `[` or non-ASCII) |
| length | at most 253 bytes in all |
| labels | at least two, separated by single dots (no leading, trailing or doubled dot), each 1 to 63 bytes, none starting or ending with a hyphen; `xn--` punycode labels are ordinary labels |
| last label | starts with a letter `a-z`, which refuses dotted-decimal IPs, numeric TLDs and numeric shorthand such as `0x7f.0x1` and `a.1b` |
| special-use suffix | does not end in `.localhost`, `.local`, `.internal`, `.arpa`, `.svc` or `.cluster.local` (and `localhost` alone is one label, so it fails the label count) |

The suffixes are names the cluster's own DNS can be steered to answer, so an in-cluster or private
gateway is unsupported by design: the lane's Drop rules keep those addresses unreachable anyway.

## The two readers

```
fixtures/isolated-provider-hosts/cases.json   {"accept": [...], "refuse": [...]}
fixtures/isolated-provider-hosts/README.md    this file
```

| | |
|---|---|
| Go | `api/internal/config/isolated_provider_hosts_test.go`: every `accept` entry passes and every `refuse` entry fails the api's parser, and a refusal never echoes the entry |
| shell | `scripts/assert-openshift-render.sh` section (h): every `accept` entry as one `providerHosts` list renders, and every `refuse` entry alone makes `helm template` fail naming `workers.isolatedLane.providerHosts` |

Editing `cases.json` changes both the Go test and the render script. A rule change must change the
Go validator (`api/internal/config/config.go`), the chart helper
(`uzi.isolatedProviderHostRefusal` in `deploy/chart/templates/_helpers.tpl`) and this fixture
together. An unreadable fixture, or one with an empty `accept` or `refuse` list, is a failure on
both sides, never a skip.

## The schema

```json
{
  "accept": [ "gateway.example.com", "xn--bcher-kva.example" ],
  "refuse": [ "Gateway.example.com", "*.example.com", "gw.example.com:443" ]
}
```

- Each entry is one candidate host name, as the operator would write it in the list. The Go reader
  checks it with the validator directly, so an entry with surrounding whitespace is judged exactly
  as written (the env parser trims whitespace before it validates, the chart does not).
- The long entries are literal: a 63-byte label is accepted, a 64-byte label is refused, a
  253-byte name is accepted and a 254-byte name is refused. The names are low-entropy synthetic
  strings, never a real host.
- `api.anthropic.com` is in `accept` on purpose: listing the model host explicitly is allowed, and
  the chart then renders one rule for it, not two.

## Running it

The Go reader reads this directory by a relative path above the `api/` module, so a fixture-only
edit does not change the test's cache key and `go test` can print `ok (cached)` over a changed
fixture. Run it with `-count=1`:

```sh
cd api && go test -count=1 -run 'IsolatedProviderHost' ./internal/config
./scripts/assert-openshift-render.sh
```
