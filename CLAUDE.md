# CLAUDE.md

Terraform provider for [NextDNS](https://nextdns.io/), built on [terraform-plugin-framework](https://github.com/hashicorp/terraform-plugin-framework). Published as `jfgmesquita/nextdns`. Not affiliated with NextDNS.

## Commands

```shell
make build     # go build
make test      # unit tests (no network, no account)
make generate  # format examples/ and regenerate docs/
make testacc   # acceptance tests: real API, needs NEXTDNS_API_KEY of a test-only account
golangci-lint run
```

CI (`.github/workflows/test.yml`) runs build, lint, `make generate` with a diff check, and all tests. Acceptance tests are skipped when `NEXTDNS_API_KEY` is not set. CI runs them with the `NEXTDNS_API_KEY` repository secret (a test-only account). Pull requests from forks do not receive it, so their acceptance tests are skipped.

## Layout

- `internal/nextdns/`: API client. `client.go` has `Do` (JSON, `X-Api-Key`, errors as `APIError`, no redirects to other hosts); one file per API section. Knows nothing about Terraform.
- `internal/provider/`: the provider (`provider.go`), one file per resource or data source, shared helpers (`lists.go`).
- `examples/`: hand-written HCL used in the docs. `templates/`: doc page templates. `docs/`: generated, never edit by hand.

## Design rules

- Settings and list resources (security, privacy, settings, parental control, denylist, allowlist, rewrites) manage the whole section: anything left out of the configuration is reset to its default or removed. Create and Update send the whole section.
- Their `Delete` does not call the API; it only removes the resource from the state. `nextdns_profile`'s `Delete` deletes the profile.
- They are imported by profile ID. Their description has one `~>` box saying that removing the resource does not change NextDNS.
- `Read` removes the resource from the state on HTTP 404.
- Every attribute has a `MarkdownDescription`. Descriptions use the official wording of the NextDNS dashboard where it exists.
- Lists of IDs are sets. Lists of objects with one defaulted attribute are set blocks; with several defaulted attributes, use a map keyed by ID (the framework applies all defaults in a set element when only one is set).
- Examples target enterprise use (office or team profiles).
- After changing a description or example, run `make generate` and commit `docs/`.
- Options NextDNS stops supporting are deprecated, not removed: they stay in the schema with a `DeprecationMessage`, are never sent, and `Read` keeps their values from the state. Remove them in a later MINOR release.
- A new attribute becomes managed on upgrade, so a value set only in the dashboard is reset to its default. Release notes must tell users to check the first plan.

## Releasing

- Versions follow SemVer. While on `0.x`, new features and breaking changes bump MINOR; bug fixes bump PATCH.
- Tag `vX.Y.Z` on an up-to-date `main` and push the tag. The Release workflow builds the binaries, signs the checksums with the GPG key in the `GPG_PRIVATE_KEY` and `PASSPHRASE` secrets, and creates the GitHub release; the Terraform Registry picks it up.
- Release notes are generated from the titles of the merged pull requests. Add breaking changes and upgrade notes (deprecations, newly managed options) at the top of the notes by hand.
- Never move or reuse a published tag: fix problems with a new PATCH release.
- On a MINOR release, update the `version` constraint in the README's usage example.
- The Registry shows the `docs/` of each tag, so documentation changes appear there with the next release.

## API behaviour

The official docs (https://nextdns.github.io/api/) are incomplete. Verified behaviour:

- Errors can come with any status, including HTTP 200 with an `errors` list. Validation errors point to the field with `source.pointer`.
- Several changes to the same profile at the same time make some fail with HTTP 500. The client sends changes to a profile one at a time (`profileLock` in `client.go`); Terraform applies resources in parallel.
- `POST /profiles` returns the ID in `fingerprint`; `GET` returns the real fingerprint.
- `PATCH` on a section only changes the fields sent. An invalid value rejects the whole request.
- Rate limit: about 300 requests a minute per API key, reads included. Then HTTP 429 (`rateLimit`) for up to a minute, without `Retry-After`. `Do` waits and retries for about two minutes.
- Unknown fields are rejected with HTTP 400 (`extraneous`), and types are checked. Never send a field on every request if NextDNS might remove it.
- Security: `dga`, `idnHomographs` and `typosquatting` are accepted but ignored, and `tlds` is stored but not enforced (verified 2026-12). The client leaves them out.
- `csam` is one value, returned in both security and settings. The dashboard shows it under Settings; the provider manages it only in `nextdns_security`.
- `fastFluxNetworks` and `dnsDataExfiltration` are returned but undocumented, and have no dashboard toggle (issue #27).
- Denylist and allowlist are replaced with `PUT`; NextDNS reorders them.
- Rewrites cannot be replaced at once: add with `POST`, remove with `DELETE` by ID. Add before deleting.
- Parental control returns HTTP 500 (after almost a minute) when the recreation schedule is sent together with services and categories: send it in its own request. Updates use three requests to fail closed.
- Recreation times are stored as `HH:MM:SS`; the schedule replaces the previous one; an empty schedule has a `null` timezone.
- Settings: `bav` is bypass age verification; log `drop` fields are the inverse of the dashboard's "log" options; log locations are `us`, `eu` and `ch`.
- Setup: the `dnscrypt` field is a DNS stamp of the DNS-over-HTTPS endpoint.
- Public catalogs (no API key): `/privacy/blocklists`, `/privacy/natives`, `/parentalcontrol/services`, `/parentalcontrol/categories`.
