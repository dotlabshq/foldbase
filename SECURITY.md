# Security policy

Please report security issues privately through GitHub's
[Report a vulnerability](https://github.com/dotlabshq/foldbase/security/advisories/new) on this
repository, or by email to **security@dotlabs.dev** (English or Turkish). Do not open a public issue.

- We acknowledge within 5 business days and send a first assessment within 15.
- We coordinate disclosure: by default 90 days, or when a fix is released if sooner.
- Good-faith research within this policy is welcome. Please do not degrade a running service, access
  other people's data beyond what is needed to show the issue, or use social engineering.
- Scope: this code (the Go server, the TypeScript and Python clients, the conformance suites), the
  `ghcr.io/dotlabshq/foldbase` image and the `@baseworks/foldbase` npm package. For someone else's
  deployment, report issues in the code, not in that deployment.
- There is no bug bounty; we credit reporters in the release notes if they wish.

## Supported versions

The server and the clients are versioned separately (see `CHANGELOG.md` and `clients/ts/CHANGELOG.md`).

| Component | Supported |
|---|---|
| foldbase server and image, the latest 0.x release | yes: fixes ship as a new release |
| `@baseworks/foldbase`, the latest 0.x release | yes: fixes ship as a new release |
| older releases | no: upgrade to the latest |

Before 1.0 a minor release may change behaviour; the CHANGELOG says how.
Releases of `@baseworks/foldbase` since it moved to trusted publishing carry npm provenance; check it
with `npm audit signatures`.
