"""Run the documented examples against fresh binaries, synthetic input and no credentials."""

import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile


ROOT = Path(__file__).resolve().parents[1]


def example(name, cwd, env):
    doc = (ROOT / "docs" / name).read_text(encoding="utf-8")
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


def check(binaries, tmp):
    for name in ("mnemon-index", "mnemon-horizon"):
        shutil.copy2(binaries / name, tmp / name)
    env = {"HOME": str(tmp), "TMPDIR": str(tmp), "PATH": f"{tmp}:/usr/bin:/bin"}
    sync, search, query, resolved = example("index-README.md", tmp, env)
    assert sync["messagesWritten"] == 2
    assert search["rows"][0]["message_uid"] == resolved["messageUid"] == "session://codex/demo#user/m1"
    assert query["rows"] == [{"agent": "codex", "message_count": 2, "session_uid": "codex:demo"}]
    assert resolved["status"] == "verified" and resolved["hashVerified"]
    assert resolved["quote"] == "SQLite WAL busy timeout"

    write, result, receipt, document, discussion = example("horizon-README.md", tmp, env)
    assert write["record"]["id"] == "adr-001"
    assert result["content"] == write["record"]["content"]
    assert receipt["opId"] == result["opId"] and receipt["state"] == "succeeded"

    assert document["record"]["content"] == "# Release policy\nKeep one receipt per operation.\n"
    assert [row["id"] for row in discussion["records"]] == ["m1", "m2"]

    env["ROLLOUT"] = resolved["sourcePath"]
    batch, hit = example("horizon-session-import.md", tmp, env)
    assert [row["role"] for row in batch["records"]] == ["user", "assistant"]
    assert batch["records"][0]["locator"] == resolved["messageUid"]
    assert hit["content"] == resolved["quote"]


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp:
        check(Path(sys.argv[1]).resolve(), Path(tmp).resolve())
    print("Index, Horizon and session import examples passed.")
