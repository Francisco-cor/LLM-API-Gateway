# Architecture Decision Records

An ADR records a decision that is expensive to reverse, the context that forced
it, and the consequences the project accepts. Add a new ADR as
`ADR-00N-short-title.md` and link it here. Use `Status: proposed | accepted |
superseded by ADR-00M | deprecated`.

| ADR | Title | Status |
|---|---|---|
| [ADR-001](ADR-001-openai-pivot.md) | OpenAI-compatible pivot | accepted |
| [ADR-002](ADR-002-sharded-limiter.md) | Sharded token-bucket limiter | accepted |
| [ADR-003](ADR-003-cache-strategy.md) | Cache strategy | accepted |
| [ADR-004](ADR-004-professionalization.md) | Professionalization principles | accepted |
| [ADR-005](ADR-005-fail-closed-auth-and-strict-mode.md) | Fail-closed auth and strict mode | accepted |

When a decision changes, do not rewrite history: add a new ADR that supersedes
the old one and update the status column.
