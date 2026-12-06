# Tollgate

An OpenAI-compatible LLM gateway in Go with **fail-closed data-residency policy**, routing,
failover (including defined mid-stream semantics), distributed rate limits and budgets, caching,
and metering.

> **Status: in development.** Nothing below the design is implemented yet, and this README
> makes no performance claims until they are measured.

- Design: [docs/DESIGN.md](docs/DESIGN.md)
- Plan and measured results per stage: [docs/PLAN.md](docs/PLAN.md)

## Local dependencies

```sh
cp .env.example .env
make up      # Redis + Postgres (pgvector), waits until healthy
make check   # vet + staticcheck + tests
```

## License

[Apache-2.0](LICENSE)
