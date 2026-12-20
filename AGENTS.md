# Mnemon Agent Guidelines

## Development

- Build the classic Memory CLI with `make build` (`go build -o bin/mnemon .`), or build all three standalone database binaries (`mnemon`, `mnemon-index`, `mnemon-horizon`) with `make build-all`.
- Run `make test` for the deterministic CI suite across all three engines. It excludes CLI E2E shell scripts, race sweeps, Docker, and live provider calls.
- Run `make test-integration` explicitly for CLI E2E, full package tests, and `-race` verification.
- Keep the three database models strictly decoupled (enforced by `internal/horizon/arch_isolation_test.go`):
  - `mnemon` (`cmd/memory`, `internal/memory/...`, `web/`): classic active Agent Memory CLI over `mnemon.db`.
  - `mnemon-index` (`cmd/mnemon-index`, `pkg/sessioninput`, `pkg/index`): standalone session & document SQLite FTS5/trigram index and read-only `sqlguard` over `index.db` (zero `internal/*` imports).
  - `mnemon-horizon` (`cmd/mnemon-horizon`, `cmd/horizon`, `internal/horizon/...`): standalone evidence-witnessed structured memory graph database over `horizon.db`.
- Treat `.claude/`, `.codex/`, `.openclaw/`, and similar host directories as local projection surfaces, not canonical project state.

## Go Engineering

- Read and follow [the Go engineering standard](docs/development/go-engineering-standard.md)
  before changing Go architecture, concurrency, durable state, or shared
  infrastructure.
- Use patterns, channels, generics, callbacks, and registries only when they
  reduce sources of truth, state combinations, or modification points. They are
  not usage quotas, and reducing `if` statements or total lines is not a goal.
- Keep authority, digest, fence, bounds, CAS cardinality, and fail-closed checks
  explicit. Every goroutine must have an owner, cancellation, bounded work, and
  a wait path.
- Preserve independent replay, crash, authorization, and race oracles while
  compressing fixtures and shared setup.

## Commit Discipline

- Prefer small, logical commits. Split unrelated work instead of committing a
  broad mixed diff.
- Keep tightly coupled changes together when splitting would leave either commit
  misleading or incomplete.
- Use the project style already present in history: a concise Conventional
  Commit title plus one or two focused body paragraphs, with bullets only when
  they improve scanning.
- Choose the commit type by the primary project effect:
  - `feat` for new developer-facing capabilities.
  - `fix` for correctness repairs.
  - `test` for tests, eval scenarios, or fixtures that do not add a new
    reusable capability.
  - `docs` for documentation-only changes.
  - `refactor` for structure changes without intended behavior changes.
  - `chore` for repository hygiene and maintenance.
- Mention validation in the body when tests, evals, or manual checks are part of
  the work.
- Do not include agent attribution or co-author lines unless explicitly asked.
