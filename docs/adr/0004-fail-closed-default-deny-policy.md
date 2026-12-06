# ADR-0004: Fail-closed, default-deny tenant policy

- **Status:** accepted (2026-12-06, Stage 4)
- **Code:** `internal/policy/policy.go`, `internal/policy/load.go`, `internal/api/server.go`; design in DESIGN.md §6.4, decisions 2, 16, 17

## Context

A tenant policy says where a tenant's prompts may be processed. The
gateway's whole promise rests on one property: when anything about the
policy is missing, wrong or unknown, prompts don't go anywhere they
shouldn't. A policy engine that "fails open" (no policy, or a broken one,
means no restriction) turns every operator mistake into a data leak.

## Decision

Every unclear case is answered with "refuse":

| Situation | Behaviour |
|---|---|
| `allowed_regions` empty or missing | Nothing is allowed (default deny) |
| A provider is in `deny_providers` and in an allowed region | Refused: deny wins |
| Unknown field in a policy file (typo, or a field not enforced yet) | Validation error, the file is rejected (decision 17) |
| `mode` missing | `enforce`, not `record` |
| One invalid file in the directory | The whole load fails: snapshots are all or nothing (decision 16) |
| File name doesn't match its `tenant` | Rejected, so a copied file can't replace another tenant's policy |
| No valid policy at startup | Gateway runs, `/readyz` says not ready, every request gets `503 policy_unavailable` |
| Invalid file on reload | The last known good snapshot stays live, `tollgate_policy_reload_failed` = 1 (decision 2) |
| Valid key, tenant without a policy | `403 no_policy` |
| No model candidate allowed | `403 policy_denied`, no upstream call |
| A call without a `Decision` in its context | The guard refuses it (ADR-0005) |
| Record mode, but the live policy can't be found | Refused: the mode is unknown |

The Decision type is built so that misuse is hard: its fields are
unexported and never written after the snapshot is made, and the zero
`Decision{}` allows nothing.

## Consequences

- Operator mistakes show up as refusals and an alert, never as leaks. The
  cost is availability: a broken policy at startup means a gateway that
  refuses everything until it is fixed. That is the intended trade.
- Keeping the last known good snapshot on a bad reload is not fail-open:
  that snapshot was validated, and no request ever runs without one.
- Fields for later stages (`limits`, `budget`, `cache`) are refused until
  they are enforced, so nobody can believe a limit is active when it isn't.

## Evidence

- Unit tests in `internal/policy/policy_test.go` and `reload_test.go` cover
  every row of the table; `internal/api/auth_policy_test.go` checks the
  HTTP answers and that no refusal reaches the mock provider.
- Mutation check: letting allow win over deny fails 3 tests.

## Rejected alternatives

- **Missing `allowed_regions` means "anywhere":** the natural YAML default,
  and exactly the fail-open bug this ADR exists to prevent.
- **Deny everything on a bad reload:** turns a typo into a full outage
  although the previous snapshot was valid (decision 2).
- **Ignore unknown fields with a warning:** a typo like `alowed_regions`
  would then silently mean "no regions listed", or worse, a misspelled deny
  would be dropped.
