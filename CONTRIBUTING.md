# Contributing to Relay

Thank you for your interest in Relay. Relay is currently maintained as a small, focused Go project with a strict zero-dependency Layer 0 kernel and formal TLA+ specifications.

## Reporting Issues and Asking Questions

- Open a GitHub issue at <https://github.com/Vlln/relay/issues> for bug reports, specification questions, or benchmark discrepancies.
- For bugs, please include your Go version (`go version`), OS/architecture, exact command or API call, and minimal reproduction steps.
- For security issues, please contact the maintainer directly at `gaosheng24@mails.ucas.ac.cn` before opening a public issue.

## Local Development Setup

Relay requires Go 1.26.1+ (matching `go.mod` and CI) and has **zero third-party Go module dependencies**.

Run the standard verification gates before submitting changes:

```sh
make guard       # Dependency, forbidden-import, SLOC, and API surface gates
make vet         # go vet across all packages
make test        # Unit, integration, and verification tests with -race
make cross-check # Multi-OS/arch + js/wasm + wasip1/wasm build check
```

Optional verification tools:

- **Fuzzing:** `make fuzz` runs all 11 native Go fuzz targets.
- **Formal model checking:** `make tlc` (requires `tla2tools.jar` and Java) checks `docs/spec/kernel.tla` and verifies all four fault mutants in `docs/spec/KernelMutants.tla`.

## Pull Request Expectations

- **Keep Layer 0 pure:** `pkg/relay` and the core kernel must remain free of OS, network, clock, randomness, and third-party imports.
- **Match the specification:** Changes affecting state transitions, mailboxes, compaction cuts, or recovery semantics must update `docs/spec/kernel.tla` and pass `make tlc`.
- **Small, focused PRs:** One logical change per pull request with tests covering new behavior or bug fixes.

## License

By contributing to Relay, you agree that your contributions will be licensed under the repository's [MIT License](LICENSE).
