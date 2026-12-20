# Mnemon — Project Guidelines

## Development

- **Build**: `make build` (`mnemon`) or `make build-all` (`mnemon`, `mnemon-index`, `mnemon-horizon`)
- **Install**: `make install && mnemon setup`
- **Test**: `make test`
- **Integration**: `make test-integration` for CLI E2E and race verification
- **Dependencies**: `modernc.org/sqlite`, `spf13/cobra`, `google/uuid`
- **Optional**: Ollama with `nomic-embed-text` or OpenAI-compatible embeddings for vector recall
