# Testing and release gates

[Documentation index](README.md)

Start standalone development with `go test ./...`: deterministic tests, native
fuzz seeds and saved corpus regressions do not need sibling checkouts or an
ecosystem ledger. `scripts/check.sh` runs the same checks as CI: `go vet`, the
tests with race detection, the glippy lint in `.glippy.toml`, govulncheck and
gosec, with tool versions pinned in `tools/go.mod`. CI also runs a 10s fuzz
smoke for each of the four fuzz targets, scans for secrets with gitleaks and
checks pull requests for incompatible API changes. Mutation testing is optional
and local, never a required PR status. See
[contributor verification](../CONTRIBUTING.md#verification) for a
single-target 2s fuzz command.

A future release requires the approved
[independent review record](security-review.md) for its source, plus applicable
CI and release gates. The existing
`v1.0.0` tag predates that review and must not be interpreted as its evidence.

Official vectors cover every official language and entropy size. The
interoperability tests compare every English entropy size, parsing, checksum
rejection, normalized Japanese seed input, and PBKDF2 output with an independent
mature Go implementation. Property tests cover policy satisfaction and round
trips.

The focused `TestSeedStrictFIPSRejectsShortBIP39Salt` check runs with
`GODEBUG=fips140=only` to verify typed, no-seed rejection rather than disabling
strict enforcement; ordinary BIP-39 vector tests run in the supported default
crypto mode.

Statistical checks use documented false-positive thresholds only to catch
obvious selection regressions. Race tests share immutable lists and default
generators. Fuzz targets cover alphabets, lists, mnemonic normalization and
malformed input, and passphrase parsing.
