# Contributing

Issues are welcome: open one for a bug, or for a change you'd like. For now only the repository's
collaborators can open pull requests. For a vulnerability, follow [SECURITY.md](SECURITY.md)
instead. By contributing, you agree that your contribution is licensed under the
[MIT licence](LICENSE).

## TypeScript

Node 22.18+, 24.11+ or 26+ (CI uses 24), from the repository's root:

```sh
npm ci --ignore-scripts
npm run build
npm test
npm run typecheck
```

`npm run build` comes first: `tests/frameworks` imports the built `lsquare`.
`npm run test:bun -w @lsquare/frameworks-test` runs the Bun checks too, with the Bun that npm
installed.

## Python

[uv](https://docs.astral.sh/uv/), and Node 22.18+, 24.11+ or 26+ with the root's `npm ci` done (some tests
run the TypeScript SDK to compare the two):

```sh
cd packages/python
uv sync --frozen
uv run pytest tests
```

The MCP wrapper's tests run against one MCP SDK line at a time:

```sh
uv run --group mcp1 pytest tests/wrapper
```

The other lines are `mcp2`, `fastmcp3` and `fastmcp4`. Add `--group frameworks` for
`tests/frameworks`.

## Go

Go 1.25 or later, and Node 22.18+, 24.11+ or 26+ with the root's `npm ci` done (the tests run the
contract's validator on the events, and the TypeScript SDK's sources to compare the two SDKs'
events):

```sh
cd packages/go
go vet ./...
go test -race ./...
```

Without Node, the tests that need it are skipped; `LSQUARE_REQUIRE_VALIDATOR=1`, which CI sets,
makes them fail instead. The tests find the contract in `packages/contract`, or where
`LSQUARE_CONTRACT_DIR` says: a checkout's, with its sources (`src/validate.ts`), and with the
TypeScript SDK's sources next to it in `lsquare/src`.

## Rust

The toolchain `packages/rust/rust-toolchain.toml` pins, which rustup installs, and Node 22.18+,
24.11+ or 26+ with the root's `npm ci` done (the shared cases' events are checked by the
contract's validator, and compared with what TypeScript writes):

```sh
cd packages/rust
cargo fmt --check
cargo clippy --all-targets -- -D warnings
cargo test
```

`cargo test -- --nocapture` also prints how many shared cases give the expected event, and how
many are written byte for byte as TypeScript writes them. The tests find the contract through
`LSQUARE_CONTRACT_DIR` (`../contract` by default).

CI also builds the library with the oldest Rust its `Cargo.toml` declares (`rust-version`), from
the same `Cargo.lock`. `.cargo/config.toml` has `cargo update` keep to versions that build with
it; to check here, `rustup toolchain install 1.88` and `cargo +1.88 check --locked`.

`Cargo.lock` has the newest `rmcp` the crate accepts, and CI runs the tests with the oldest too.
Each week a job (`mcp-sdk-releases.yml`) runs them with the newest there is, and fails if the crate
doesn't accept it yet; and it builds a new project made as the crate's README says. To check the
oldest here, keeping a copy of the lockfile and putting it back after:

```sh
cp Cargo.lock Cargo.lock.saved
cargo update -p rmcp --precise 3.11.0 && cargo update -p rmcp-macros --precise 3.11.0
cargo test
mv Cargo.lock.saved Cargo.lock
```

One test makes 1,500 inputs and fails if any event differs from the one TypeScript writes for it.
After a change to shaping or redaction, run it on more, from other seeds:

```sh
LSQUARE_GENERATED_CASES=20000 LSQUARE_GENERATED_SEED=7 cargo test generated_inputs -- --nocapture
```

## Pull requests

Pull requests go into `main`. CI runs the checks above, on the Node, Python and Go versions each
package supports. A change to what the SDKs send changes each of them, and the shared cases in
`packages/contract/cases`. A change under `packages/contract`, other than `REDACTION.md` and its
tests, raises its version in `packages/contract/package.json`.
