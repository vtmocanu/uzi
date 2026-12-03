# provider-key-shape: the D38 provider key-shape contract (PRD #4322 D38, issue #4948)

The worker refuses a provider-bound cross-check when the provider key has an unsafe shape. The
rule is `providerKeyShapeRefusal` in `agent/src/provider-verdict-guard.ts`. The API carries a Go
mirror of it, `CrossCheckKeyShape` in `api/internal/providers/keyshape.go`, so it can warn when a
key is saved or tested. This fixture pins both implementations to the same answers: change the
rule on one side only and that side's test goes red.

The rule, in the order it is applied (the first that matches names the refusal):

| refusal | when |
|---|---|
| `length` | the length in UTF-16 code units is outside 16..4096 |
| `character` | any character outside printable ASCII 0x21 to 0x7e (no space, control character, DEL or non-ASCII) |
| `structural_character` | any of the eight characters `"` `\` `,` `:` `[` `]` `{` `}` |
| `number_only` | nothing but the JSON number characters `0-9 . e E + -` |

The result is one of these names or nothing. It never carries any part of the input.

## The two readers

```
fixtures/provider-key-shape/cases.json   the shared case table and sweep
fixtures/provider-key-shape/README.md    this file
```

| | |
|---|---|
| Go | `api/internal/providers/keyshape_test.go`: `CrossCheckKeyShape` over every case, `KeyShapeWarning` over the same cases, the sweep and the self-checks |
| TS | `agent/test/provider-key-shape-fixture.test.ts`: `providerKeyShapeRefusal` over every case, the sweep and the self-checks |

Each reader runs its own production rule over the same inputs and compares with the stated
refusal. A rule change must change both implementations and this fixture together. An unreadable
fixture, one whose first JSON value does not parse, or one with zero cases, is a failure on both
sides, never a skip. Case names must be unique. For member names and trailing text the TS reader is
the stricter check: it fails on a member name it does not know, a missing member or trailing text
after the JSON value. The Go
reader rejects unknown members too, but Go's JSON decoder matches member names without regard to
case and reads only the first JSON value, so a fixture with an unknown, differently cased or missing
member, or with trailing text, fails on at least the TS side. Neither reader rejects a duplicate
member name, so keep member names unique by hand.

## The schema

```json
{
  "cases":        [ { "name": "...", "input": "...", "refusal": null } ],
  "repeat_cases": [ { "name": "...", "unit": "a", "count": 4097, "refusal": "length" } ],
  "sweep":        { "prefix": "...", "structural": "...", "number": "..." }
}
```

- `refusal` is `null` (accepted) or one of `length`, `character`, `structural_character`,
  `number_only`.
- A repeat case's input is `unit` repeated `count` times, so no 4 KiB literal sits in the file.
  `unit` may hold several characters. A repeat case with a non-ASCII `unit` pins the UTF-16
  count: 2100 repetitions of `é` are 2100 UTF-16 units (in bounds) but 4200 UTF-8 bytes, so
  the answer is `character`, where a byte count would answer `length`.
- The inputs are low-entropy synthetic strings, never a real provider value.

## The sweep

For every code unit `c` from 0x21 to 0x7e (exactly 94 values), each reader checks two inputs:

1. `prefix + c` is `structural_character` when `c` is in `structural`, else accepted. The prefix
   is plain, at least 16 characters long, holds no structural character and is not number-only.
2. `c` repeated 16 times is `structural_character` when `c` is in `structural`, else
   `number_only` when `c` is in `number`, else accepted.

Each reader also asserts that each of the two shapes generated exactly 94 inputs and that the
sweep block is present.

## Self-checks

The explicit and repeat cases together must cover all eight structural characters (each appears
in some case whose refusal is `structural_character`), and at least one case for each of
accepted, `length`, `character`, `structural_character` and `number_only`.

## Running it

The Go reader reads this directory by a relative path above the `api/` module, so a fixture-only
edit does not change the test's cache key and `go test` can print `ok (cached)` over a changed
fixture. Run it with `-count=1`:

```sh
cd api && go test -count=1 -run 'KeyShape' ./internal/providers
cd agent && node --import tsx --test test/provider-key-shape-fixture.test.ts
```

The Go side also has one test the JSON fixture cannot hold: bytes that are not valid UTF-8,
each of which counts as one UTF-16 unit.
