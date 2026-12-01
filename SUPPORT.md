# Support

## Where to ask

- **Bug reports and feature requests:** open an issue using the templates in
  `.github/ISSUE_TEMPLATE/`.
- **Usage questions:** open a discussion or an issue with the `question` label.
- **Security vulnerabilities:** **do not open a public issue**. Use the
  repository's private security advisory form. See `SECURITY.md`.
- **Commercial/hosted support:** not provided by this project. The software is
  supplied under the MIT license, without warranty.

## What to include in a bug report

1. Gateway version (`./portico -version`) and deployment method (Docker, Compose,
   Kubernetes, binary).
2. The relevant configuration with **secrets removed** (provider keys, admin
   key, tenant keys, Redis URL credentials).
3. The request and response, or a minimal reproduction with `curl`/SDK. Include
   `X-Request-ID` when available.
4. Provider and model involved, plus whether the request was streaming.
5. Logs around the request (`logging.level: debug` if safe).

## Before opening an issue

- Read the README, `docs/PROVIDERS.md`, `docs/RUNBOOK.md` and the OpenAPI spec.
- Search existing issues.
- Check `/health`, `/readyz` and `/health/providers`.
- Reproduce with the latest `main` or release.

## Supported versions

Security fixes are provided for the latest minor release. Older releases may
receive fixes at the maintainers' discretion.

## Response expectations

This is a volunteer project. Maintainers aim to triage issues within a week but
cannot guarantee response times. Paid support is not available.
