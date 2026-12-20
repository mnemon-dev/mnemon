"""Run the documented examples against fresh binaries, synthetic input and no credentials."""

import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile


ROOT = Path(__file__).resolve().parents[1]
GUIDES = (
    "index-README.md", "horizon-README.md", "horizon-session-import.md",
    "horizon-v1-abi.md", "HORIZON_UPGRADING.md", "COMPATIBILITY.md",
)


def check_translations(docs):
    for name in GUIDES:
        terms = []
        for path, alternate in ((docs / name, f"zh/{name}"), (docs / "zh" / name, f"../{name}")):
            text = path.read_text(encoding="utf-8")
            assert f"]({alternate})" in text, f"Missing language link in {path}"
            terms.append(set(re.findall(r"(?<!`)`([^`\n]+)`(?!`)", text)))
            for link in re.findall(r"\]\(([^)]+\.md)\)", text):
                if not link.startswith("https://"):
                    assert (path.parent / link).is_file(), f"Broken link in {path}: {link}"
        assert terms[0] == terms[1], f"Inline code differs in {name}: {terms[0] ^ terms[1]}"

    def api_examples(path):
        source = (path / "horizon-v1-abi.md").read_text(encoding="utf-8")
        return [json.loads(block) for block in re.findall(r"^```json\n(.*?)^```$", source, re.M | re.S)]

    requests = api_examples(docs)
    assert len(requests) == 2 and requests == api_examples(docs / "zh"), "API examples differ or are missing"


def example(name, cwd, env):
    doc = name.read_text(encoding="utf-8")
    blocks = re.findall(r"^<!-- test:quickstart -->\n```bash\n(.*?)^```$", doc, re.M | re.S)
    if not blocks:
        raise ValueError(f"{name}: missing marked Bash example")
    result = subprocess.run(
        ["bash", "-euo", "pipefail", "-c", "\n".join(blocks)], cwd=cwd,
        env=env, stdout=subprocess.PIPE, text=True, timeout=60,
    )
    if result.returncode:
        sys.exit(f"{name}: example exited with status {result.returncode}")
    return [json.loads(line) for line in result.stdout.splitlines() if line.strip()]


def check(binaries, tmp, docs):
    env = {"HOME": str(tmp), "TMPDIR": str(tmp), "PATH": f"{tmp}:/usr/bin:/bin"}
    versions = set()
    for name in ("mnemon-index", "mnemon-horizon"):
        shutil.copy2(binaries / name, tmp / name)
        output = subprocess.check_output([tmp / name, "--version"], cwd=tmp, env=env, text=True, timeout=10)
        match = re.fullmatch(rf"{name} version (\S+)\n", output)
        assert match, f"Unexpected version output: {output!r}"
        versions.add(match[1])
    assert len(versions) == 1, f"Engine versions differ: {versions}"

    sync, search, query, resolved, reread = example(docs / "index-README.md", tmp, env)
    assert sync["messagesWritten"] == 2
    assert search["rows"][0]["message_uid"] == resolved["messageUid"] == "session://codex/demo#user/m1"
    assert query["rows"] == [{"agent": "codex", "message_count": 2, "session_uid": "codex:demo"}]
    assert resolved["status"] == "verified" and resolved["hashVerified"]
    assert resolved["quote"] == "SQLite WAL busy timeout"
    assert resolved["contentSha256"] and reread["status"] == "verified" and reread["hashVerified"]
    for key in ("messageUid", "contentSha256", "quote"):
        assert reread[key] == resolved[key], f"Saved reference changed: {key}"

    write, result, receipt, document, discussion = example(docs / "horizon-README.md", tmp, env)
    assert write["record"]["id"] == "adr-001"
    assert result["content"] == write["record"]["content"]
    assert receipt["opId"] == result["opId"] and receipt["state"] == "succeeded"

    assert document["record"]["content"] == "# Release policy\nKeep one receipt per operation.\n"
    assert [row["id"] for row in discussion["records"]] == ["m1", "m2"]

    env["ROLLOUT"] = resolved["sourcePath"]
    batch, hit = example(docs / "horizon-session-import.md", tmp, env)
    assert [row["role"] for row in batch["records"]] == ["user", "assistant"]
    assert batch["records"][0]["locator"] == resolved["messageUid"]
    assert hit["content"] == resolved["quote"]


if __name__ == "__main__":
    docs = Path(sys.argv[2]).resolve() if len(sys.argv) > 2 else ROOT / "docs"
    check_translations(docs)
    for language in (docs, docs / "zh"):
        with tempfile.TemporaryDirectory() as tmp:
            check(Path(sys.argv[1]).resolve(), Path(tmp).resolve(), language)
    print("English and Chinese Index, Horizon and session import examples passed.")
