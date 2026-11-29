# Governance

LLM-API-Gateway is an MIT-licensed open-source project. This document describes
how decisions are made and how contributors can become maintainers.

## Roles

- **Users** report bugs, ask questions and propose ideas.
- **Contributors** submit pull requests, documentation and tests.
- **Reviewers** are contributors with a sustained record of high-quality reviews.
- **Maintainers** merge changes, cut releases and manage the security process.

The current maintainers are listed in [`.github/CODEOWNERS`](.github/CODEOWNERS).

## Decision making

We use **lazy consensus**:

1. A proposal is made in an issue or pull request.
2. If no maintainer objects within 5 business days, it is accepted.
3. A single maintainer objection blocks consensus; the proposal is discussed
   until the objection is resolved or the proposal is withdrawn.
4. Changes that affect the public API, configuration compatibility, security or
   the data/resilience guarantees require an ADR (see `docs/adr/`) and at least
   one maintainer approval.

## Becoming a maintainer

A contributor may be invited after:

- 5+ merged pull requests with meaningful tests or documentation,
- consistently constructive reviews,
- demonstrated understanding of the project's operating principles
  (`docs/ROADMAP.md` §3, ADRs), and
- agreement to follow the Code of Conduct and security policy.

Maintainers can be removed for inactivity (6 months) or Code of Conduct
violations, by consensus of the remaining maintainers.

## Releases

- Semantic Versioning. A breaking change requires a major version.
- `VERSION` is the source of truth and must match the release tag.
- Every release has a CHANGELOG entry, reproducible artifacts and a signed
  image/SBOM (see `.github/workflows/release.yaml`).
- Security fixes may be released as patch versions outside the normal cadence.

## Changes to this document

Governance changes follow the same lazy-consensus process and require an ADR.
