# ADR-0012: Money as integer micro-USD

- **Status:** accepted (2026-12-08, Stage 5)
- **Code:** `internal/config/config.go` (`MicroUSD`, `Price.Cost`), `internal/limits/`; decision 6 in DESIGN.md §6.2

## Context

Prices are per million tokens, often fractions of a cent per call, and
budgets are summed across many calls and three instances.

## Decision

- **Every amount is an `int64` of micro-dollars** (`config.MicroUSD`):
  prices, reservations, spend, budgets. Redis stores and adds integers.
- **Config values are parsed from decimal text**, not through a float:
  `monthly_usd: 20.50` becomes 20,500,000. More than six decimals, or
  exponent notation, is refused.
- **A call's cost rounds up** to the next micro-dollar
  (`Price.Cost`), so many small calls can't each round down to free.
- **Lua formats integers with `%.0f`**, since Lua numbers are doubles and
  `tostring` switches to exponent notation for large values.

## Why

- Floats can't represent 0.1, and sums drift with the order of addition;
  three instances add in different orders.
- `int64` micro-dollars reach about $9.2 trillion, and are exact in a
  Lua double up to $9 billion (2⁵³ µ$), far above any monthly budget.
- One micro-dollar is below any real price per call.

## Rejected alternatives

- **float64 dollars:** inexact, and order-dependent sums.
- **A decimal library:** exact, but Redis and Lua would still need an
  integer form, so the conversion would only move.
- **Cents:** too coarse. Many calls cost less than a cent.
