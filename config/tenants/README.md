# Tenant policies

One `<tenant>.yaml` per tenant; the file name must match the `tenant` field.
The gateway loads the whole directory as one snapshot, all or nothing, and
reloads it every `policy.reload_interval` and on `SIGHUP` (DESIGN.md §6.4,
decision 16). An invalid change keeps the last valid snapshot live and sets
`tollgate_policy_reload_failed` to 1.

- `allowed_regions` empty or missing: the tenant can reach nothing (default deny).
- `deny_providers` wins over `allowed_regions`.
- `mode: record` lets calls through but counts and logs the ones the policy
  would refuse (`tollgate_policy_would_deny_total`).
- Regions are the ones providers *declare* in the main config (decision 18).
- `limits` (`requests_per_minute`, `burst`) is a rate limit shared by all
  gateway instances; `budget` (`monthly_usd`, `default_max_tokens`) a monthly
  spend limit. Without them the tenant has no limit or no budget (decision 23).
- `cache` isn't accepted yet: it arrives with the stage that enforces it
  (decision 17).

Keys for a tenant are issued with `gwctl key create -tenant <id>`.
