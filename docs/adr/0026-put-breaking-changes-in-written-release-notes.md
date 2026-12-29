# 0026 — Put breaking changes in written release notes

- **Status:** Accepted
- **Date:** 2026-12-29
- **Amends in part:** [ADR-0025](0025-migration-notes-for-breaking-changes.md)

## Context

A numbered release uses written notes when they render successfully.
GoReleaser's generated list of commits is a fallback. A `!` in the commit
subject affects the version calculation but cannot put a notice into
written notes by itself.

## Decision

This amends ADR-0025's migration-note rule where it says that adding `!`
to the commit subject makes the breaking change show in the changelog.
Keep the `!` for versioning. Also add a fragment in `changelog.d/` that
explains what stops working, who is affected and what to do before or
after upgrading. Keep the pull request's Migration section. The rest of
ADR-0025 stands.

## Consequences

The written notes tell users what to do before upgrading. The fragment
check stays advisory, and the generated list is still the fallback.

## Alternatives considered

- **Use only the commit subject:** It does not appear in the written release
  notes unless the change is described in a fragment.

## References

- Amends in part: [ADR-0025](0025-migration-notes-for-breaking-changes.md)
- Shapes: [agent instructions](../../AGENTS.md), [fragment instructions](../../changelog.d/README.md)
