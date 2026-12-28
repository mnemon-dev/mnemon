# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in Mnemon, please report it responsibly:

1. **Do NOT open a public GitHub issue.**
2. Use [GitHub Security Advisories](https://github.com/mnemon-dev/mnemon/security/advisories/new) to report privately.
3. Include steps to reproduce, affected versions, and potential impact.

We will acknowledge receipt within 48 hours and aim to release a fix within 7 days for critical issues.

## Scope

Key security boundaries across Mnemon's three local/service database binaries:

- **Classic `mnemon` Memory CLI (`~/.mnemon/`)**:
  - **SQLite database** — stores local insights in `mnemon.db`, protected by filesystem permissions.
  - **Hook scripts** — lifecycle scripts executed by host LLM CLIs, written with `0755` permissions.
  - **Embedding provider connection** — optional requests send insight or query text to a configured Ollama or OpenAI-compatible server. Use HTTPS whenever `MNEMON_EMBED_ENDPOINT` points outside a trusted local network.
  - **Decision-model judge connection** — only when `--judge` is passed and `MNEMON_JUDGE_MODEL` is set, `recall` and `remember` send the query and the text of the judged memories to `MNEMON_JUDGE_ENDPOINT`. A cloud endpoint therefore receives that text. The default local Ollama endpoint does not use TLS; use HTTPS for any other endpoint to protect content and the `MNEMON_JUDGE_API_KEY` bearer token.
  - **Entity extraction model connection** — only when `MNEMON_EXTRACT_MODEL` is set, `remember` and `import` send the full text of each memory stored without entities to `MNEMON_EXTRACT_ENDPOINT`. A cloud endpoint therefore receives that text. Use HTTPS to protect content and the `MNEMON_EXTRACT_API_KEY` bearer token.
- **Standalone `mnemon-index` (`index.db`)**:
  - **Read-only SQL guard (`sqlguard`)** — restricts `mnemon-index query` strictly to read-only `SELECT` / `WITH` queries, rejecting writes, `ATTACH`, `PRAGMA` mutations, filesystem/loadable-extension functions, and connection-URI metadata exposure.
- **Standalone `mnemon-horizon` (`horizon.db` & `/v1/*` service)**:
  - **Data plane & tenant isolation** — HTTP `/v1/*` routes verify bearer API keys or scoped `hz_u1_*` tenant tokens in constant time (`docs/horizon-v1-abi.md`), isolating each tenant under its own `horizon.db` directory.
  - **Admin plane & secrets** — `/v1/admin/*` requires a separate admin token; API keys, admin tokens, and model provider keys are never echoed in logs, metrics, or status payloads (only truncated SHA-256 fingerprints are reported).

## Supported Versions

| Version | Supported |
|---|---|
| Latest release | Yes |
| Older releases | Best effort |
