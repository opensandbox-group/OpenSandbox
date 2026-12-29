# Copyright 2026 The OpenSandbox Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Explicit real-API acceptance, run only in an isolated metadata namespace.

Creates/deletes its own SnapshotRecords only. No sandbox, runtime CR or checkpoint.
Each worker is a fresh process with its own authenticated client and preflight.
"""

import argparse
from dataclasses import replace
from datetime import datetime, timezone
import json
from pathlib import Path
import subprocess
import sys
from uuid import uuid4

from kubernetes.client import ApiException

from opensandbox_server.config import AppConfig
from opensandbox_server.repositories.snapshots.factory import create_snapshot_repository
from opensandbox_server.repositories.snapshots.serialization import decode_spec, encode_spec
from opensandbox_server.services.snapshot_models import SnapshotRecord, SnapshotVersion
from opensandbox_server.services.snapshot_repository import SnapshotListQuery


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--kubeconfig", required=True)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--worker")
    args = parser.parse_args()
    cfg = AppConfig.model_validate({
        "store": {"type": "kubernetes"},
        "runtime": {"type": "kubernetes", "execd_image": "unused:metadata-only"},
        "kubernetes": {"namespace": args.namespace, "kubeconfig_path": args.kubeconfig,
                       "enable_vm_snapshot": False, "enable_vm_snapshot_restore": False},
    })
    repo = create_snapshot_repository(cfg)

    if args.worker:
        data = json.load(sys.stdin)
        if args.worker == "get":
            result = repo.get(data["id"])
        elif args.worker == "create":
            result = repo.create(SnapshotRecord(
                id=data["id"], source_sandbox_id="metadata-acceptance",
                created_at=datetime.now(timezone.utc), updated_at=datetime.now(timezone.utc),
            ))
        else:
            record = decode_spec(data["spec"])
            record.metadata_version = SnapshotVersion(**data["version"])
            if args.worker == "delete":
                print(json.dumps(repo.delete(record.id, expected_version=record.metadata_version)))
                return
            result = repo.update_if_state(replace(record, name=data["name"]), record.status.state)
        print(json.dumps(None if result is None else {
            "spec": encode_spec(result), "version": {
                "uid": result.metadata_version.uid, "revision": result.metadata_version.revision,
            },
        }))
        return

    def worker(action, data):
        output = subprocess.check_output(
            [sys.executable, str(Path(__file__).resolve()), "--kubeconfig", args.kubeconfig,
             "--namespace", args.namespace, "--worker", action],
            input=json.dumps(data), text=True, timeout=90,
        )
        return json.loads(output)

    public_id = "acceptance-" + uuid4().hex
    evidence = {"namespace": args.namespace, "publicId": public_id, "workers": "independent processes"}
    try:
        first = worker("create", {"id": public_id})
        assert worker("get", {"id": public_id}) == first
        winner = worker("update", {**first, "name": "winner"})
        assert winner["version"]["uid"] == first["version"]["uid"]
        assert winner["version"]["revision"] != first["version"]["revision"]
        assert worker("update", {**first, "name": "stale"}) is None
        assert worker("delete", first) is False
        assert worker("get", {"id": public_id}) == winner
        assert worker("delete", winner) is True
        assert worker("get", {"id": public_id}) is None
        replacement = worker("create", {"id": public_id})
        assert replacement["version"]["uid"] != first["version"]["uid"]
        assert worker("update", {**first, "name": "stale ABA"}) is None
        assert worker("delete", first) is False
        assert worker("get", {"id": public_id}) == replacement
        evidence.update(first=first["version"], winner=winner["version"], replacement=replacement["version"],
                        staleUpdateRejected=True, staleDeleteRejected=True, abaRejected=True)
        assert public_id in {item.id for item in repo.list(SnapshotListQuery(page_size=10000)).items}

        # Exercise actual server-side validation, bypassing our codec intentionally.
        base = repo._body(repo.get(public_id))
        rejected = {}
        for corruption in ("unknown", "type", "enum", "required", "timestamp"):
            body = json.loads(json.dumps(base))
            body["metadata"]["name"] += "-" + corruption
            if corruption == "unknown":
                body["spec"]["unknownField"] = "must not be pruned into success"
            elif corruption == "type":
                body["spec"]["restoreConfig"]["resources"] = {"cpu": "2000", "memory": 4096}
            elif corruption == "enum":
                body["spec"]["status"]["state"] = "Unrecognized"
            elif corruption == "required":
                del body["spec"]["id"]
            else:
                body["spec"]["createdAt"] = "invalid-date"
            try:
                repo._api.create(body)
            except ApiException as exc:
                assert exc.status in (400, 422), (corruption, exc.status)
                rejected[corruption] = exc.status
            else:
                # Leave no untracked probe if a server unexpectedly accepts it.
                obj = repo._api.get(body["metadata"]["name"])
                repo._api.delete(obj["metadata"]["name"], obj["metadata"]["uid"], obj["metadata"]["resourceVersion"])
                raise AssertionError(f"API accepted invalid {corruption} metadata")
        evidence["schemaRejected"] = rejected
    finally:
        current = repo.get(public_id)
        if current is not None:
            assert repo.delete(public_id, expected_version=current.metadata_version)
        evidence["recordsCleaned"] = repo.get(public_id) is None
    print(json.dumps(evidence, indent=2))


if __name__ == "__main__":
    main()
