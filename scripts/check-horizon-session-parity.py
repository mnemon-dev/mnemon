#!/usr/bin/env python3
"""Compare Horizon discovery with local AgentsView metadata. Only aggregate counts are emitted."""
import argparse
import collections
from contextlib import closing
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys


def physical(path):
    path = path.partition("!/")[0]
    if not os.path.exists(path):
        head, sep, _ = path.partition("#")
        if sep and os.path.exists(head):
            path = head
    return os.path.realpath(path)


def contains(root, path):
    return root == path or path.startswith(root.rstrip(os.sep) + os.sep)


class Inventory:
    def __init__(self, rows):
        self.by_id = {s["session_id"]: s for s in rows}
        self.artifacts = {sid: {physical(p) for p in s["artifacts"]} for sid, s in self.by_id.items()}
        self.parents = {(sid, p["session_id"], p["relation"])
                        for sid, s in self.by_id.items() for p in s.get("parents", [])}

    def artifact_matches(self, sid, reference):
        paths = self.artifacts.get(sid, ())
        if reference in paths:
            return True
        # Some providers record a session directory instead of the message artifact.
        return os.path.isdir(reference) and any(contains(reference, p) for p in paths)


def compare_provider(row, inventory):
    items = row.get("Sessions") or []
    ids = {i["ID"] for i in items}
    artifacts = {(i["ID"], physical(i["File"])) for i in items if i.get("File")}
    parents = {(i["ID"], i["Parent"], i["Relation"]) for i in items if i.get("Parent")}
    native_only = set(inventory.by_id) - ids
    return {
        "discovered_sources": row["Sources"], "parse_errors": row["ParseErrors"],
        "unique_ids": len(ids), "ids_matched": len(ids.intersection(inventory.by_id)),
        "parser_results": len(items), "results_without_artifact": sum(not i.get("File") for i in items),
        "distinct_id_artifacts": len(artifacts),
        "id_artifacts_matched": sum(inventory.artifact_matches(sid, artifact) for sid, artifact in artifacts),
        "parent_links": len(parents), "parent_links_matched": len(parents & inventory.parents),
        "native_only": len(native_only),
        "native_only_status": dict(collections.Counter(inventory.by_id[sid]["status"] for sid in native_only)),
    }


def read_index(reference, roots, inventory, result):
    archive = reference.resolve(strict=True)
    wal = Path(str(archive) + "-wal")
    live = wal.is_file() and wal.stat().st_size > 0
    if live and not Path(str(archive) + "-shm").is_file():
        raise ValueError("Active WAL has no read-only index; use a consistent snapshot of the archive")
    uri = archive.as_uri() + ("?mode=ro" if live else "?mode=ro&immutable=1")
    excluded = collections.Counter()
    with closing(sqlite3.connect(uri, uri=True)) as db:
        db.execute("PRAGMA query_only=ON")
        sql = "SELECT agent,id,file_path,parent_session_id,relationship_type,deleted_at FROM sessions"
        for agent, sid, path, parent, relation, deleted in db.execute(sql):
            if deleted or not path or not os.path.isabs(path):
                excluded["deleted_or_nonlocal"] += 1
                continue
            provider = "codebuff" if agent == "freebuff" else agent
            artifact = physical(path)
            if not os.path.exists(artifact) or not any(contains(r, artifact) for r in roots.get(provider, [])):
                excluded["not_in_selected_roots_or_file_missing"] += 1
                continue
            row = result[provider]
            native = inventory[provider]
            prefix = "" if provider == "claude" else provider + ":"
            raw = sid.removeprefix(prefix)
            row["reference_in_scope"] += 1
            if raw not in native.by_id:
                row["missing"] += 1
            elif native.artifact_matches(raw, artifact):
                row["id_and_artifact_matched"] += 1
            else:
                row["id_only"] += 1
            if parent:
                row["parent_links_expected"] += 1
                row["parent_links_matched"] += (raw, parent.removeprefix(prefix), relation) in native.parents
    return dict(excluded)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mnemon", required=True)
    parser.add_argument("--agentsview-db", type=Path, help="existing local sessions.db")
    parser.add_argument("--provider-results", type=Path, help="metadata JSONL from the upstream reference reader")
    parser.add_argument("--reference-roots", type=Path, help="upstream --configured-roots JSON")
    parser.add_argument("--inventory", type=Path, help="reuse inventory-sessions --installed output for these roots")
    args = parser.parse_args()
    if not (args.agentsview_db or args.provider_results):
        parser.error("supply at least one reference")
    formats = json.loads(subprocess.check_output([args.mnemon, "hz", "source", "session-formats", "--installed"]))
    roots = {f["id"]: [physical(p) for p in f["roots"]] for f in formats}
    if args.inventory:
        inventories = json.loads(args.inventory.read_text())
    else:
        inventories = json.loads(subprocess.check_output([args.mnemon, "hz", "source", "inventory-sessions", "--installed"]))
    actual = {f["format"]: Inventory(f["sessions"]) for f in inventories}
    if actual.keys() != roots.keys():
        raise ValueError("selected format roots changed since inventory")
    result = {}
    for f in inventories:
        result[f["format"]] = {
            "files": f["files"], "native_sessions": len(f["sessions"]),
            "status": dict(collections.Counter(s["status"] for s in f["sessions"])),
            "diagnostics": len(f.get("diagnostics", [])),
            "unidentified_artifacts": len(f.get("unidentified_artifacts", [])),
            "auxiliary_artifacts": len(f.get("auxiliary_artifacts", [])),
            "public_messages": sum(s["public_messages"] for s in f["sessions"]),
            "pending_messages": sum(s.get("pending_messages", 0) for s in f["sessions"]),
            "withdrawn_messages": sum(s.get("withdrawn_messages", 0) for s in f["sessions"]),
            "reference_in_scope": 0, "id_and_artifact_matched": 0, "id_only": 0, "missing": 0,
            "parent_links_expected": 0, "parent_links_matched": 0,
        }
    excluded = read_index(args.agentsview_db, roots, actual, result) if args.agentsview_db else {}
    output = {"formats": result, "excluded_reference_rows": excluded}
    mismatch = any(r["missing"] or r["id_only"] or r["parent_links_expected"] != r["parent_links_matched"]
                   for r in result.values())
    if args.reference_roots:
        reference_roots = {(r["id"], physical(p)) for r in json.loads(args.reference_roots.read_text())
                           for p in r["roots"]}
        selected_roots = {(kind, p) for kind, paths in roots.items() for p in paths}
        output["root_comparison"] = {
            "reference_formats": len({kind for kind, _ in reference_roots}),
            "reference_roots": len(reference_roots), "matched": len(reference_roots & selected_roots),
            "missing_by_format": dict(collections.Counter(k for k, _ in reference_roots - selected_roots)),
            "additional_by_format": dict(collections.Counter(k for k, _ in selected_roots - reference_roots)),
        }
        mismatch |= bool(reference_roots - selected_roots)
    if args.provider_results:
        ref = {}
        for line in args.provider_results.read_text().splitlines():
            row = json.loads(line)
            kind = row["Format"]
            if kind in ref or kind not in actual:
                raise ValueError("duplicate or unselected format in provider results")
            ref[kind] = compare_provider(row, actual[kind])
        if ref.keys() != actual.keys():
            raise ValueError("reference reader did not finish all selected formats")
        output["provider_results"] = ref
        mismatch |= any(r["unique_ids"] != r["ids_matched"] or r["results_without_artifact"]
                        or r["distinct_id_artifacts"] != r["id_artifacts_matched"]
                        or r["parent_links"] != r["parent_links_matched"] for r in ref.values())
    print(json.dumps(output, indent=2, sort_keys=True))
    return int(mismatch)


if __name__ == "__main__":
    sys.exit(main())
