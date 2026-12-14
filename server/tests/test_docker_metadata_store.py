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

import threading
from datetime import datetime, timezone
from pathlib import Path

import pytest

from opensandbox_server.services.docker.metadata import (
    DockerMetadataStore,
    _extract_user_labels,
    _is_user_label,
)


class TestIsUserLabel:
    def test_user_labels_return_true(self):
        assert _is_user_label("team")
        assert _is_user_label("app.kubernetes.io/name")
        assert _is_user_label("example.com/label")

    def test_opensandbox_prefix_returns_false(self):
        assert not _is_user_label("opensandbox.io/id")
        assert not _is_user_label("opensandbox.io/expires-at")

    def test_oci_labels_return_false(self):
        assert not _is_user_label("org.opencontainers.image.created")
        assert not _is_user_label("org.opencontainers.image.version")

    def test_docker_labels_return_false(self):
        assert not _is_user_label("com.docker.some-label")
        assert not _is_user_label("desktop.docker.other")


class TestExtractUserLabels:
    def test_filters_non_user_labels(self):
        labels = {
            "team": "infra",
            "opensandbox.io/id": "sbx-001",
            "org.opencontainers.image.created": "2026-01-01",
            "com.docker.foo": "bar",
        }
        result = _extract_user_labels(labels)
        assert result == {"team": "infra"}

    def test_empty_returns_empty(self):
        assert _extract_user_labels({}) == {}

    def test_keeps_only_recorded_metadata_keys(self):
        labels = {
            "team": "infra",
            "maintainer": "from the image",
            "opensandbox.io/metadata-keys": '["team"]',
        }
        assert _extract_user_labels(labels) == {"team": "infra"}

    def test_recorded_empty_metadata(self):
        labels = {"maintainer": "from the image", "opensandbox.io/metadata-keys": "[]"}
        assert _extract_user_labels(labels) == {}

    def test_malformed_metadata_keys_fall_back_to_user_labels(self):
        labels = {"team": "infra", "opensandbox.io/metadata-keys": "not json"}
        assert _extract_user_labels(labels) == {"team": "infra"}


class TestDockerMetadataStore:

    @staticmethod
    def _make_store(tmp_path: Path):
        return DockerMetadataStore(root=tmp_path / "metadata")

    def test_get_no_overrides_returns_user_labels(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {
            "team": "infra",
            "opensandbox.io/id": "sbx-001",
            "org.opencontainers.image.created": "2026-01-01",
        }
        result = store.get("sbx-001", labels)
        assert result == {"team": "infra"}

    def test_get_no_user_labels_returns_none(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        result = store.get("sbx-001", {"opensandbox.io/id": "sbx-001"})
        assert result is None

    def test_patch_adds_keys(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {"team": "infra"}
        store.patch("sbx-001", labels, {"project": "new"})
        result = store.get("sbx-001", labels)
        assert result == {"team": "infra", "project": "new"}

    def test_patch_deletes_keys(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {"team": "infra", "project": "old"}
        store.patch("sbx-001", labels, {"project": None})
        result = store.get("sbx-001", labels)
        assert result == {"team": "infra"}

    def test_patch_replaces_keys(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {"team": "old-team"}
        store.patch("sbx-001", labels, {"team": "new-team"})
        result = store.get("sbx-001", labels)
        assert result == {"team": "new-team"}

    def test_patch_persists_across_instances(self, tmp_path: Path):
        root = tmp_path / "metadata"
        store1 = DockerMetadataStore(root=root)
        store1.patch("sbx-001", {"hello": "world"}, {"team": "platform"})

        store2 = DockerMetadataStore(root=root)
        result = store2.get("sbx-001", {"hello": "world"})
        assert result == {"hello": "world", "team": "platform"}

    def test_patch_empty_noop(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {"team": "infra"}
        store.patch("sbx-001", labels, {})
        result = store.get("sbx-001", labels)
        assert result == {"team": "infra"}

    def test_patch_from_empty_labels(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels: dict = {}
        store.patch("sbx-001", labels, {"new": "value"})
        result = store.get("sbx-001", labels)
        assert result == {"new": "value"}

    def test_patch_delete_nonexistent_silent(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {"team": "infra"}
        store.patch("sbx-001", labels, {"nonexistent": None})
        result = store.get("sbx-001", labels)
        assert result == {"team": "infra"}

    def test_patch_mixed_add_and_delete(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {"team": "infra", "env": "staging", "old": "remove"}
        store.patch("sbx-001", labels, {"team": "platform", "env": None, "project": "new"})
        result = store.get("sbx-001", labels)
        assert result == {"team": "platform", "old": "remove", "project": "new"}

    def test_patch_after_delete_does_not_restore_deleted_key(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {"team": "infra", "env": "dev"}
        store.patch("sbx-001", labels, {"env": None})
        store.patch("sbx-001", labels, {"owner": "alice"})
        result = store.get("sbx-001", labels)
        assert result == {"team": "infra", "owner": "alice"}

    def test_patch_after_deleting_all_keys_does_not_restore_labels(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {"team": "infra", "env": "dev"}
        store.patch("sbx-001", labels, {"team": None, "env": None})
        assert store.get("sbx-001", labels) is None

        store.patch("sbx-001", labels, {"owner": "alice"})
        result = store.get("sbx-001", labels)
        assert result == {"owner": "alice"}

    def test_patch_non_object_override_falls_back_to_labels(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {"team": "infra"}
        override = tmp_path / "metadata" / "sbx-001.json"
        override.parent.mkdir(parents=True)
        override.write_text("[]")

        store.patch("sbx-001", labels, {"owner": "alice"})
        result = store.get("sbx-001", labels)
        assert result == {"team": "infra", "owner": "alice"}

    def test_patch_ignores_system_labels(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {
            "hello": "world",
            "opensandbox.io/id": "sbx-001",
            "org.opencontainers.image.version": "26.04",
        }
        store.patch("sbx-001", labels, {"team": "platform"})
        result = store.get("sbx-001", labels)
        assert result == {"hello": "world", "team": "platform"}

    def test_delete_removes_file(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        labels = {"team": "infra"}
        store.patch("sbx-001", labels, {"project": "new"})

        f = tmp_path / "metadata" / "sbx-001.json"
        assert f.exists()

        store.delete("sbx-001")
        assert not f.exists()
        # Falls back to container labels
        result = store.get("sbx-001", labels)
        assert result == {"team": "infra"}

    def test_delete_nonexistent_silent(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        store.delete("nonexistent")

    def test_set_get_expiration_override(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        expires_at = datetime(2030, 1, 1, tzinfo=timezone.utc)

        store.set_expiration("sbx-001", expires_at)

        assert store.get_expiration("sbx-001") == expires_at.isoformat()
        assert store.is_manual_cleanup("sbx-001") is False

    def test_set_expiration_none_persists_manual_cleanup_override(self, tmp_path: Path):
        root = tmp_path / "metadata"
        store1 = DockerMetadataStore(root=root)
        store1.set_expiration("sbx-001", datetime(2030, 1, 1, tzinfo=timezone.utc))
        store1.set_expiration("sbx-001", None)

        store2 = DockerMetadataStore(root=root)
        assert store2.is_manual_cleanup("sbx-001") is True
        assert store2.get_expiration("sbx-001") is None

        store2.delete("sbx-001")
        assert store2.is_manual_cleanup("sbx-001") is False

    def test_delete_removes_expiration_override_file(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        expires_at = datetime(2030, 1, 1, tzinfo=timezone.utc)
        store.set_expiration("sbx-001", expires_at)

        expiration_file = tmp_path / "metadata" / "_expiration" / "sbx-001.json"
        assert expiration_file.exists()

        store.delete("sbx-001")

        assert not expiration_file.exists()
        assert store.get_expiration("sbx-001") is None

    def test_transition_is_state_associated_and_separate_from_user_metadata(self, tmp_path: Path):
        store = self._make_store(tmp_path)
        transitioned_at = datetime(2030, 1, 1, tzinfo=timezone.utc)
        store.set_transition("sbx-001", "Paused", transitioned_at)
        store.patch("sbx-001", {}, {"state": "user-value"})

        reconstructed = self._make_store(tmp_path)
        assert reconstructed.get_transition_time("sbx-001", "Paused") == transitioned_at.isoformat()
        assert reconstructed.get_transition_time("sbx-001", "Running") is None
        assert reconstructed.get("sbx-001", {}) == {"state": "user-value"}
        reconstructed.delete("sbx-001")
        assert reconstructed.get_transition_time("sbx-001", "Paused") is None

    def test_tmp_file_not_read_on_reload(self, tmp_path: Path):
        """Tmp files written during atomic save must not be picked up by get()."""
        root = tmp_path / "metadata"
        store1 = DockerMetadataStore(root=root)
        store1.patch("sbx-001", {"hello": "world"}, {"team": "platform"})

        tmp_file = root / "sbx-001.tmp"
        tmp_file.write_text('{"bad": "data"}')

        store2 = DockerMetadataStore(root=root)
        result = store2.get("sbx-001", {"hello": "world"})
        assert result == {"hello": "world", "team": "platform"}

    def test_failed_rename_leaves_no_temporary_file(
        self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
    ):
        """A write whose rename fails must raise and leave no temporary file behind."""
        root = tmp_path / "metadata"
        store = DockerMetadataStore(root=root)
        store.patch("sbx-001", {}, {"team": "platform"})

        def failing_replace(self: Path, target: Path) -> Path:
            raise PermissionError(f"{self} -> {target}")

        monkeypatch.setattr(Path, "replace", failing_replace)
        with pytest.raises(PermissionError):
            store.patch("sbx-001", {}, {"owner": "alice"})

        assert [p.name for p in root.iterdir()] == ["sbx-001.json"]
        assert store.get("sbx-001", {}) == {"team": "platform"}

    def test_concurrent_patches_of_distinct_keys_keep_every_key(self, tmp_path: Path):
        """Concurrent patches of one sandbox must neither fail nor drop each other's keys."""
        store = self._make_store(tmp_path)
        labels = {"team": "infra"}
        writers, rounds = 8, 40
        barrier = threading.Barrier(writers)
        errors: list[Exception] = []

        def run(writer: int) -> None:
            for round_no in range(rounds):
                barrier.wait()
                try:
                    store.patch("sbx-001", labels, {f"w{writer}-r{round_no}": "x"})
                except Exception as exc:
                    errors.append(exc)

        threads = [threading.Thread(target=run, args=(writer,)) for writer in range(writers)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()

        assert errors == []
        result = store.get("sbx-001", labels) or {}
        expected = {f"w{writer}-r{round_no}" for writer in range(writers) for round_no in range(rounds)}
        assert expected - set(result) == set()
