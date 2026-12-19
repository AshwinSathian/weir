# Security policy

Weir decides what a shared cache stores and serves, so a bug in it can serve one user's response to another or let a client poison an entry for everyone. Reports like that are welcome.

## Reporting a vulnerability

Use GitHub private vulnerability reporting: the "Report a vulnerability" button under the repository's Security tab. Please do not open a public issue.

Include the Weir version or commit, the configuration involved (`Forward`, `Key`, `Storable` settings), and a request and origin response that reproduce the problem. A failing Go test is the most useful form.

You should get an acknowledgement within 7 days and an assessment (confirmed, not a vulnerability, or more information needed) within 14 days. Weir has one maintainer, so these are targets, not guarantees.

## Disclosure

- Fix target: 90 days from the report for a confirmed issue, sooner for one that lets a client read another user's response or poison a shared entry.
- Embargo: details stay private until a fixed release is published or 90 days have passed, whichever comes first. If a fix needs longer, we agree a new date with you before the 90 days end.
- Advisory: every confirmed issue gets a GitHub security advisory published with the fixed release, and a CVE requested through GitHub. The advisory names the affected versions and modules and credits the reporter unless you ask otherwise.
- Fixes ship as a patch release of the latest minor version for every affected module.

## Supported versions

The latest `v1.x` minor release gets security fixes; older minors do not get backports. `v0.x` tags are unsupported. A fix in the latest minor can carry that minor's changed tuning defaults, listed under "Changed behavior" in the [changelog](CHANGELOG.md).

Weir supports the two latest Go releases (currently 1.26 and 1.27), the same two CI tests. A vulnerability in the Go standard library is fixed by upgrading Go, not by a Weir release; the README names the lowest patch versions that `govulncheck` reports clean.

The root module, `weirhttp`, `observe/prom`, `store/valkey` and `caddy` are all in scope. They are versioned together, so a fix to the root module ships with a matching tag for each of the others.

## Scope

The threat model is in [docs/06-threat-model.md](docs/06-threat-model.md), with a plain-language summary of the residual risks at [weir.ashwinsathian.com/security](https://weir.ashwinsathian.com/security/). Its residual risks (§5) describe behavior that is out of scope, for example an origin that varies its response on an input without naming it in `Vary`.
