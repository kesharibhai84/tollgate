// Package tollgate is an OpenAI-compatible LLM gateway with fail-closed
// data-residency policy, routing, failover, distributed rate limits and
// budgets, caching, and metering.
//
// The gateway binary lives in cmd/gateway; implementation packages live
// under internal/. See docs/DESIGN.md for the architecture.
package tollgate
