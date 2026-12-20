# Native session compatibility fixtures

`native-v0.48.0.zip` holds the 163 files from the public AgentsView v0.48.0 parser data-version corpus, under the original 79 provider directories. Another 13 files in `supplement/` come from that release's parser and importer tests. The fixtures are redistributed under the included MIT license. [Upstream corpus](https://github.com/kenn-io/agentsview/tree/v0.48.0/internal/parser/testdata/data-version-corpus) · [Upstream importer fixtures](https://github.com/kenn-io/agentsview/tree/v0.48.0/internal/importer/testdata)

`TestAgentsViewProviderCoverage` unpacks this archive under Go's temporary test directory and adds small synthetic examples for exports and sparse or tool-only transcripts. Each of the 83 provider IDs has an expected public phrase and speaker. The tests exercise the normal directory reader. Other tests cover selected branches, interrupted input, edits, compressed SQLite events, live WAL visibility, copied WALs, and Source writes against the product handler. The archive is a test input and is excluded from the product binary.

`provider-identities-v0.48.0.tsv` records the distinct session IDs and nonempty parent relationships emitted by the upstream provider's `Discover` and `Parse` on its original 79 corpus directories at commit `14ab8dd347ec341f15ba0cf8ae519ee198d61557`. Columns are provider, provider-local ID, optional parent ID and relationship. Aider uses path-dependent IDs. Its two entries encode the file relative to the fixture root, heading timestamp and occurrence so the native hash can be compared on another machine. `TestNativeIdentityAgainstReleasedProviders` checks each directory, including directories with zero native IDs.

For an independent local audit, build the reference reader inside a temporary checkout of that upstream release (its parser package is internal). Prepare the release's normal pricing snapshot for embedding if it is absent. The reference reader can resolve the upstream configuration in read-only mode, including its metadata directories. It writes only paths, session IDs and lineage. Keep those files local. The last command reports aggregate counts.

```sh
"$MNEMON" hz source inventory-sessions --installed > "$AUDIT/inventory.json"
mkdir -p "$AGENTSVIEW/.horizon-reference"
cp scripts/testdata/agentsview-reference/main.go "$AGENTSVIEW/.horizon-reference/"
(cd "$AGENTSVIEW" && GOEXPERIMENT=jsonv2 go build -o "$AUDIT/provider-reader" ./.horizon-reference)
"$AUDIT/provider-reader" --configured-roots > "$AUDIT/roots.json"
"$AUDIT/provider-reader" "$AUDIT/roots.json" > "$AUDIT/provider.jsonl"
python3 scripts/check-horizon-session-parity.py --mnemon "$MNEMON" \
  --agentsview-db ~/.agentsview/sessions.db --provider-results "$AUDIT/provider.jsonl" \
  --reference-roots "$AUDIT/roots.json" --inventory "$AUDIT/inventory.json"
```

`AUDIT` is a private temporary directory. `MNEMON` is the absolute path of the just-built Horizon executable, and `AGENTSVIEW` points to the temporary upstream checkout. Either reference may be supplied independently. Parse errors, native-only identities and excluded archive rows are reported separately. A missed in-scope ID, artifact association or parent relationship makes the comparison exit nonzero.
