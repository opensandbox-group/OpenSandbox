# Copyright 2025 The OpenSandbox Authors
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
from unittest.mock import MagicMock, patch

import pytest
from kubernetes.client import ApiClient, ApiException, CoreV1Api

from opensandbox_server.config import KubernetesRuntimeConfig
from opensandbox_server.services.k8s.client import K8sClient
from opensandbox_server.services.k8s.informer import WorkloadInformer

class TestK8sClient:
    
    def test_init_with_kubeconfig_loads_successfully(self, k8s_runtime_config):
        with patch('kubernetes.config.load_kube_config') as mock_load:
            client = K8sClient(k8s_runtime_config)

            assert client.config == k8s_runtime_config
            mock_load.assert_called_once_with(
                config_file=k8s_runtime_config.kubeconfig_path
            )

    def test_init_with_incluster_config_loads_successfully(self):
        config = KubernetesRuntimeConfig(
            kubeconfig_path=None,
            namespace="test-ns"
        )

        with patch('kubernetes.config.load_incluster_config') as mock_load:
            client = K8sClient(config)

            assert client.config == config
            mock_load.assert_called_once()

    def test_insecure_skip_tls_verify_disables_certificate_validation(self):
        runtime_config = KubernetesRuntimeConfig(
            kubeconfig_path=None,
            insecure_skip_tls_verify=True,
        )
        default_cfg = MagicMock()

        with patch('kubernetes.config.load_incluster_config'), \
             patch('kubernetes.client.Configuration.get_default_copy', return_value=default_cfg), \
             patch('kubernetes.client.Configuration.set_default') as mock_set_default:
            K8sClient(runtime_config)

            assert default_cfg.verify_ssl is False
            mock_set_default.assert_called_once_with(default_cfg)

    def test_init_with_invalid_kubeconfig_raises_exception(self):
        config = KubernetesRuntimeConfig(
            kubeconfig_path="/invalid/path",
            namespace="test-ns"
        )

        with patch('kubernetes.config.load_kube_config') as mock_load:
            mock_load.side_effect = Exception("Config file not found")

            with pytest.raises(Exception) as exc_info:
                K8sClient(config)

            assert "Failed to load Kubernetes configuration" in str(exc_info.value)

    def test_get_core_v1_api_returns_singleton(self, k8s_runtime_config):
        with patch('kubernetes.config.load_kube_config'), \
             patch('kubernetes.client.CoreV1Api') as mock_api_class:

            mock_api_instance = MagicMock()
            mock_api_class.return_value = mock_api_instance

            client = K8sClient(k8s_runtime_config)

            api1 = client.get_core_v1_api()
            api2 = client.get_core_v1_api()

            assert api1 is api2
            assert mock_api_class.call_count == 1

    def test_get_custom_objects_api_returns_singleton(self, k8s_runtime_config):
        with patch('kubernetes.config.load_kube_config'), \
             patch('kubernetes.client.CustomObjectsApi') as mock_api_class:

            mock_api_instance = MagicMock()
            mock_api_class.return_value = mock_api_instance

            client = K8sClient(k8s_runtime_config)

            api1 = client.get_custom_objects_api()
            api2 = client.get_custom_objects_api()

            assert api1 is api2
            assert mock_api_class.call_count == 1
    
    def test_get_core_v1_api_creates_on_first_call(self, k8s_runtime_config):
        with patch('kubernetes.config.load_kube_config'), \
             patch('kubernetes.client.CoreV1Api') as mock_api_class:

            client = K8sClient(k8s_runtime_config)

            assert mock_api_class.call_count == 0
            client.get_core_v1_api()
            assert mock_api_class.call_count == 1

    def test_no_rate_limiters_when_qps_is_zero(self, k8s_runtime_config):
        with patch('kubernetes.config.load_kube_config'):
            client = K8sClient(k8s_runtime_config)
            assert client._read_limiter is None
            assert client._write_limiter is None

    def test_read_limiter_created_when_read_qps_set(self):
        config = KubernetesRuntimeConfig(read_qps=10.0, read_burst=20)
        with patch('kubernetes.config.load_incluster_config'):
            client = K8sClient(config)
            assert client._read_limiter is not None
            assert client._write_limiter is None

    def test_write_limiter_created_when_write_qps_set(self):
        config = KubernetesRuntimeConfig(write_qps=5.0, write_burst=10)
        with patch('kubernetes.config.load_incluster_config'):
            client = K8sClient(config)
            assert client._read_limiter is None
            assert client._write_limiter is not None

    def _make_client(self, k8s_runtime_config):
        """Return a K8sClient with mocked kubeconfig and raw API handles."""
        with patch('kubernetes.config.load_kube_config'):
            c = K8sClient(k8s_runtime_config)
        c._custom_objects_api = MagicMock()
        c._core_v1_api = MagicMock()
        c._node_v1_api = MagicMock()
        return c

    def _attach_informer(self, c, informer):
        c._informers[("g", "v1", "foos", "ns")] = informer
        c.config = MagicMock(
            informer_resync_seconds=300,
            informer_watch_timeout_seconds=60,
            read_qps=0.0,
            write_qps=0.0,
        )
        return informer

    def _attach_real_informer(self, c, items, cursor="cursor"):
        informer = WorkloadInformer(
            list_fn=MagicMock(
                return_value={"metadata": {"resourceVersion": cursor}, "items": items}
            ),
            enable_watch=False,
        )
        assert informer._full_resync() is True
        return self._attach_informer(c, informer)

    def test_create_custom_object_delegates_to_api(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        body = {"metadata": {"name": "foo"}}
        c.create_custom_object("g", "v1", "ns", "foos", body)
        c._custom_objects_api.create_namespaced_custom_object.assert_called_once_with(
            group="g", version="v1", namespace="ns", plural="foos", body=body
        )

    def test_create_custom_object_tracks_write_in_informer(self, k8s_runtime_config):
        """A successful create hands its response to the informer, not the cache."""
        c = self._make_client(k8s_runtime_config)
        created = {"metadata": {"name": "foo-1", "resourceVersion": "11"}}
        c._custom_objects_api.create_namespaced_custom_object.return_value = created
        fake_informer = self._attach_informer(c, MagicMock())
        fake_informer.write_sequence = 7
        result = c.create_custom_object("g", "v1", "ns", "foos", {"metadata": {"name": "foo-1"}})
        assert result == created
        fake_informer.track_write.assert_called_once_with(created, start_sequence=7)
        fake_informer.invalidate.assert_not_called()

    def test_patch_custom_object_tracks_write_in_informer(self, k8s_runtime_config):
        """A successful patch hands its response to the informer, not the cache."""
        c = self._make_client(k8s_runtime_config)
        patched = {"metadata": {"name": "foo-1", "resourceVersion": "12"}}
        c._custom_objects_api.patch_namespaced_custom_object.return_value = patched
        fake_informer = self._attach_informer(c, MagicMock())
        result = c.patch_custom_object("g", "v1", "ns", "foos", "foo-1", {"spec": {"x": 1}})
        assert result == patched
        fake_informer.track_write.assert_called_once_with(patched)
        fake_informer.invalidate.assert_not_called()

    @pytest.mark.parametrize(
        "response",
        [
            {"metadata": {"name": "foo-1", "resourceVersion": "13"}},
            {"kind": "Status", "status": "Success"},
            None,
        ],
    )
    def test_delete_custom_object_tracks_delete_for_any_response(
        self, k8s_runtime_config, response
    ):
        """Every successful delete response is handed to the informer."""
        c = self._make_client(k8s_runtime_config)
        c._custom_objects_api.delete_namespaced_custom_object.return_value = response
        fake_informer = self._attach_informer(c, MagicMock())
        c.delete_custom_object("g", "v1", "ns", "foos", "foo-1")
        fake_informer.track_delete.assert_called_once_with("foo-1", response)
        fake_informer.invalidate.assert_not_called()

    def test_write_paths_skip_cache_when_no_informer(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._custom_objects_api.create_namespaced_custom_object.return_value = {"metadata": {"name": "x"}}
        c._custom_objects_api.patch_namespaced_custom_object.return_value = {"metadata": {"name": "x"}}
        c.config = MagicMock(read_qps=0.0, write_qps=0.0)
        c.create_custom_object("g", "v1", "ns", "foos", {"metadata": {"name": "x"}})
        c.patch_custom_object("g", "v1", "ns", "foos", "x", {})
        c.delete_custom_object("g", "v1", "ns", "foos", "x")
        assert c._informers == {}

    @pytest.mark.parametrize("operation", ["create", "patch", "delete"])
    def test_failed_write_does_not_touch_informer(self, k8s_runtime_config, operation):
        c = self._make_client(k8s_runtime_config)
        fake_informer = self._attach_informer(c, MagicMock())
        api_method = getattr(
            c._custom_objects_api,
            {
                "create": "create_namespaced_custom_object",
                "patch": "patch_namespaced_custom_object",
                "delete": "delete_namespaced_custom_object",
            }[operation],
        )
        api_method.side_effect = ApiException(status=500)

        with pytest.raises(ApiException):
            if operation == "create":
                c.create_custom_object("g", "v1", "ns", "foos", {})
            elif operation == "patch":
                c.patch_custom_object("g", "v1", "ns", "foos", "foo", {})
            else:
                c.delete_custom_object("g", "v1", "ns", "foos", "foo")

        fake_informer.invalidate.assert_not_called()
        fake_informer.track_write.assert_not_called()
        fake_informer.track_delete.assert_not_called()

    def test_get_custom_object_returns_none_on_404(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._custom_objects_api.get_namespaced_custom_object.side_effect = ApiException(status=404)
        result = c.get_custom_object("g", "v1", "ns", "foos", "foo-1")
        assert result is None

    def test_get_custom_object_returns_object(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        obj = {"metadata": {"name": "foo-1"}}
        c._custom_objects_api.get_namespaced_custom_object.return_value = obj
        result = c.get_custom_object("g", "v1", "ns", "foos", "foo-1")
        assert result == obj

    def test_get_custom_object_without_cache_reads_api(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        self._attach_real_informer(
            c, [{"metadata": {"name": "foo-1", "resourceVersion": "1"}}]
        )
        live = {"metadata": {"name": "foo-1", "resourceVersion": "2"}}
        c._custom_objects_api.get_namespaced_custom_object.return_value = live

        assert c.get_custom_object("g", "v1", "ns", "foos", "foo-1")["metadata"][
            "resourceVersion"
        ] == "1"
        assert c.get_custom_object("g", "v1", "ns", "foos", "foo-1", use_cache=False) == live

    def test_late_patch_and_get_responses_cannot_revive_watch_deleted_object(
        self, k8s_runtime_config
    ):
        """Direct responses never overwrite LIST/WATCH-owned object state or cursor."""
        c = self._make_client(k8s_runtime_config)
        informer = self._attach_real_informer(
            c,
            [{"metadata": {"name": "foo", "resourceVersion": "rv:12"}}],
            cursor="rv:list",
        )
        informer._handle_event(
            {
                "type": "DELETED",
                "object": {"metadata": {"name": "foo", "resourceVersion": "rv:deleted"}},
            }
        )
        stale = {"metadata": {"name": "foo", "resourceVersion": "rv:11"}}
        c._custom_objects_api.patch_namespaced_custom_object.return_value = stale

        assert c.patch_custom_object("g", "v1", "ns", "foos", "foo", {}) == stale
        assert "foo" not in informer._cache
        assert informer._resource_version == "rv:deleted"
        assert informer.list_if_synced() is None

        generation = informer._invalidation_generation
        c._custom_objects_api.get_namespaced_custom_object.return_value = stale
        assert c.get_custom_object("g", "v1", "ns", "foos", "foo") == stale
        assert "foo" not in informer._cache
        assert informer._resource_version == "rv:deleted"
        assert informer._invalidation_generation == generation

    @pytest.mark.parametrize("operation", ["create", "patch", "foreground_delete"])
    def test_write_bypasses_cache_only_for_written_object_until_watch_confirms(
        self, k8s_runtime_config, operation
    ):
        """Reads of the written object and lists go live until WATCH shows the write.

        Untouched objects keep being served from the cache throughout.
        """
        c = self._make_client(k8s_runtime_config)
        old = {"metadata": {"name": "foo", "resourceVersion": "old"}}
        other = {"metadata": {"name": "other", "resourceVersion": "other-1"}}
        informer = self._attach_real_informer(c, [old, other])
        name = "bar" if operation == "create" else "foo"
        live = {"metadata": {"name": name, "resourceVersion": "live"}}
        if operation == "foreground_delete":
            live["metadata"].update(
                deletionTimestamp="2026-10-09T07:00:00Z",
                finalizers=["foregroundDeletion"],
            )
        api = MagicMock()
        c._custom_objects_api = api
        api.create_namespaced_custom_object.return_value = live
        api.patch_namespaced_custom_object.return_value = live
        api.delete_namespaced_custom_object.return_value = live
        api.get_namespaced_custom_object.return_value = live
        api.list_namespaced_custom_object.return_value = {"items": [live, other]}

        if operation == "create":
            c.create_custom_object("g", "v1", "ns", "foos", {"metadata": {"name": "bar"}})
        elif operation == "patch":
            c.patch_custom_object("g", "v1", "ns", "foos", "foo", {"spec": {"x": 1}})
        else:
            c.delete_custom_object("g", "v1", "ns", "foos", "foo", propagation_policy="Foreground")

        assert c.get_custom_object("g", "v1", "ns", "foos", name) is live
        assert c.list_custom_objects("g", "v1", "ns", "foos") == [live, other]
        assert c.get_custom_object("g", "v1", "ns", "foos", "other") is other
        api.get_namespaced_custom_object.assert_called_once()
        api.list_namespaced_custom_object.assert_called_once()
        assert informer._cache["foo"] is old
        assert informer._invalidation_generation == 0

        watched = {"metadata": dict(live["metadata"])}
        informer._handle_event(
            {"type": "ADDED" if operation == "create" else "MODIFIED", "object": watched}
        )

        assert c.get_custom_object("g", "v1", "ns", "foos", name) is watched
        assert watched in c.list_custom_objects("g", "v1", "ns", "foos")
        api.get_namespaced_custom_object.assert_called_once()
        api.list_namespaced_custom_object.assert_called_once()

    @pytest.mark.parametrize("with_uid", [True, False])
    @pytest.mark.parametrize("delete_last", [True, False])
    def test_repeated_recreation_waits_for_last_delete(
        self, k8s_runtime_config, with_uid, delete_last
    ):
        c = self._make_client(k8s_runtime_config)
        api = c._custom_objects_api
        args = ("g", "v1", "ns", "foos")
        versions = [
            {"metadata": {"name": "foo", "uid": uid, "resourceVersion": f"create-{uid}"}}
            for uid in ("first", "second", "third", "last")
        ]
        informer = self._attach_real_informer(c, [versions[0]])
        for index, obj in enumerate(versions):
            if index:
                api.create_namespaced_custom_object.return_value = obj
                c.create_custom_object(*args, {"metadata": {"name": "foo"}})
            if delete_last or obj is not versions[-1]:
                details = {"name": "foo"}
                if with_uid:
                    details["uid"] = obj["metadata"]["uid"]
                api.delete_namespaced_custom_object.return_value = {
                    "kind": "Status",
                    "status": "Success",
                    "details": details,
                }
                c.delete_custom_object(*args, "foo")

        for old, new in zip(versions, versions[1:]):
            deleted = {**old["metadata"], "resourceVersion": "delete-" + old["metadata"]["uid"]}
            informer._handle_event({"type": "DELETED", "object": {"metadata": deleted}})
            assert informer.list_if_synced() is None
            informer._handle_event({"type": "ADDED", "object": new})
            if delete_last or new is not versions[-1]:
                assert informer.get_if_synced("foo") is None
                assert informer.list_if_synced() is None
        if delete_last:
            deleted = {**versions[-1]["metadata"], "resourceVersion": "delete-last"}
            informer._handle_event({"type": "DELETED", "object": {"metadata": deleted}})
            assert c.list_custom_objects(*args) == []
        else:
            assert c.get_custom_object(*args, "foo") is versions[-1]
            assert c.list_custom_objects(*args) == [versions[-1]]
        api.get_namespaced_custom_object.assert_not_called()
        api.list_namespaced_custom_object.assert_not_called()

    @pytest.mark.parametrize("reply_after_event", [True, False])
    def test_create_reply_after_anonymous_delete_cannot_publish_deleted_object(
        self, k8s_runtime_config, reply_after_event
    ):
        c = self._make_client(k8s_runtime_config)
        api = c._custom_objects_api
        args = ("g", "v1", "ns", "foos")
        old = {"metadata": {"name": "foo", "uid": "old", "resourceVersion": "a"}}
        new = {"metadata": {"name": "foo", "uid": "new", "resourceVersion": "c"}}
        informer = self._attach_real_informer(c, [old])
        removed = {"type": "DELETED", "object": {"metadata": {**old["metadata"], "resourceVersion": "b"}}}
        api.delete_namespaced_custom_object.return_value = {"kind": "Status", "status": "Success"}

        def delayed_create(**kwargs):
            # The server has persisted new. Its deletion completes before the
            # create response reaches this client.
            c.delete_custom_object(*args, "foo")
            if reply_after_event:
                informer._handle_event(removed)
            return new

        api.create_namespaced_custom_object.side_effect = delayed_create
        c.create_custom_object(*args, {"metadata": {"name": "foo"}})
        if not reply_after_event:
            informer._handle_event(removed)
        informer._handle_event({"type": "ADDED", "object": new})
        api.get_namespaced_custom_object.side_effect = ApiException(status=404)
        api.list_namespaced_custom_object.return_value = {"items": []}
        assert c.get_custom_object(*args, "foo") is None
        assert c.list_custom_objects(*args) == []
        api.get_namespaced_custom_object.assert_called_once()
        api.list_namespaced_custom_object.assert_called_once()

    def test_delete_then_late_patch_response_waits_for_watch(self, k8s_runtime_config):
        """A delayed patch response after delete cannot become cache state."""
        c = self._make_client(k8s_runtime_config)
        old = {"metadata": {"name": "foo", "resourceVersion": "rv:10"}}
        informer = self._attach_real_informer(c, [old])
        patch_started = threading.Event()
        release_patch = threading.Event()
        stale_patch = {"metadata": {"name": "foo", "resourceVersion": "rv:11"}}

        def delayed_patch(**_kwargs):
            patch_started.set()
            assert release_patch.wait(timeout=2)
            return stale_patch

        c._custom_objects_api.patch_namespaced_custom_object.side_effect = delayed_patch
        c._custom_objects_api.delete_namespaced_custom_object.return_value = {
            "kind": "Status",
            "status": "Success",
        }
        patch_result = []
        thread = threading.Thread(
            target=lambda: patch_result.append(
                c.patch_custom_object("g", "v1", "ns", "foos", "foo", {})
            )
        )

        thread.start()
        assert patch_started.wait(timeout=2)
        c.delete_custom_object("g", "v1", "ns", "foos", "foo")
        release_patch.set()
        thread.join(timeout=2)

        assert not thread.is_alive()
        assert patch_result == [stale_patch]
        assert informer._cache["foo"] is old
        assert informer._resource_version == "cursor"
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None

        informer._handle_event({"type": "MODIFIED", "object": stale_patch})
        assert informer.list_if_synced() is None
        informer._handle_event(
            {"type": "DELETED", "object": {"metadata": {"name": "foo", "resourceVersion": "rv:12"}}}
        )
        assert informer.list_if_synced() == []
        assert informer._invalidation_generation == 0

    def test_external_write_bypasses_only_target_and_live_get_promotes_to_watch_rv(
        self, k8s_runtime_config
    ):
        c = self._make_client(k8s_runtime_config)
        old = {"metadata": {"name": "foo", "resourceVersion": "rv:1"}}
        other = {"metadata": {"name": "other", "resourceVersion": "rv:other"}}
        informer = self._attach_real_informer(c, [old, other])
        live = {"metadata": {"name": "foo", "resourceVersion": "rv:2"}}
        c._custom_objects_api.get_namespaced_custom_object.return_value = live

        c.track_custom_object_external_write("g", "v1", "foos", "ns", "foo")

        # Other objects remain cached; foo goes live and promotes the external write to rv:2.
        assert c.get_custom_object("g", "v1", "ns", "foos", "other") is other
        c._custom_objects_api.get_namespaced_custom_object.assert_not_called()
        assert c.get_custom_object("g", "v1", "ns", "foos", "foo") is live
        c._custom_objects_api.get_namespaced_custom_object.assert_called_once()
        assert informer._cache["foo"] is old
        assert informer._invalidation_generation == 0

        # Once WATCH delivers rv:2, foo returns to cache hits.
        watched = {"metadata": {"name": "foo", "resourceVersion": "rv:2"}}
        informer._handle_event({"type": "MODIFIED", "object": watched})
        assert c.get_custom_object("g", "v1", "ns", "foos", "foo") is watched
        c._custom_objects_api.get_namespaced_custom_object.assert_called_once()

    def test_live_list_promotes_pending_external_writes(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        other = {"metadata": {"name": "other", "resourceVersion": "rv:other"}}
        informer = self._attach_real_informer(c, [other])
        added = {"metadata": {"name": "foo", "resourceVersion": "rv:2"}}
        informer._handle_event({"type": "ADDED", "object": added})

        c.track_custom_object_external_write("g", "v1", "foos", "ns", "foo")
        c._custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": [added, other]
        }

        assert c.list_custom_objects("g", "v1", "ns", "foos") == [added, other]
        c._custom_objects_api.list_namespaced_custom_object.assert_called_once()
        # rv:2 was already observed by WATCH, so subsequent reads/lists hit cache.
        assert c.get_custom_object("g", "v1", "ns", "foos", "foo") is added
        assert len(c.list_custom_objects("g", "v1", "ns", "foos")) == 2
        c._custom_objects_api.list_namespaced_custom_object.assert_called_once()

    def test_track_custom_object_helpers_skip_when_no_informer(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c.track_custom_object_write("g", "v1", "foos", "ns", {"metadata": {"name": "x", "resourceVersion": "1"}})
        c.track_custom_object_delete("g", "v1", "foos", "ns", "x")
        c.track_custom_object_external_write("g", "v1", "foos", "ns", "x")
        assert c._informers == {}

    def test_stopped_informer_is_not_restarted_for_read(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        informer = WorkloadInformer(list_fn=MagicMock(), enable_watch=False)
        informer.stop()
        self._attach_informer(c, informer)
        live = {"metadata": {"name": "foo"}}
        c._custom_objects_api.get_namespaced_custom_object.return_value = live

        assert c.get_custom_object("g", "v1", "ns", "foos", "foo") is live
        assert informer._thread is None

    def test_get_custom_object_reraises_non_404(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._custom_objects_api.get_namespaced_custom_object.side_effect = ApiException(status=500)
        with pytest.raises(ApiException):
            c.get_custom_object("g", "v1", "ns", "foos", "foo-1")

    def test_get_custom_object_returns_cached_when_synced(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        cached_obj = {"metadata": {"name": "foo-1"}}
        fake_informer = self._attach_informer(c, MagicMock())
        fake_informer.get_if_synced.return_value = cached_obj

        result = c.get_custom_object("g", "v1", "ns", "foos", "foo-1")

        assert result is cached_obj
        c._custom_objects_api.get_namespaced_custom_object.assert_not_called()

    def test_get_custom_object_falls_back_to_api_without_synced_cache(
        self, k8s_runtime_config
    ):
        c = self._make_client(k8s_runtime_config)
        obj = {"metadata": {"name": "foo-1"}}
        c._custom_objects_api.get_namespaced_custom_object.return_value = obj
        result = c.get_custom_object("g", "v1", "ns", "foos", "foo-1")
        assert result == obj
        c._custom_objects_api.get_namespaced_custom_object.assert_called_once()

    def test_list_custom_objects_returns_items(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": [{"metadata": {"name": "a"}}, {"metadata": {"name": "b"}}]
        }
        result = c.list_custom_objects("g", "v1", "ns", "foos")
        assert len(result) == 2

    def test_list_falls_back_to_api_when_cache_unsynced(self, k8s_runtime_config):
        """Selector terms are parsed in memory; an unsynced cache falls back to the API."""
        c = self._make_client(k8s_runtime_config)
        c._custom_objects_api.list_namespaced_custom_object.return_value = {"items": []}

        assert c.list_custom_objects("g", "v1", "ns", "foos", "team=infra") == []
        c._custom_objects_api.list_namespaced_custom_object.assert_called_once()

    def test_list_custom_objects_returns_empty_on_404(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._custom_objects_api.list_namespaced_custom_object.side_effect = ApiException(status=404)
        result = c.list_custom_objects("g", "v1", "ns", "foos")
        assert result == []

    def test_list_custom_objects_reraises_non_404(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._custom_objects_api.list_namespaced_custom_object.side_effect = ApiException(status=500)
        with pytest.raises(ApiException):
            c.list_custom_objects("g", "v1", "ns", "foos")

    def _attach_synced_informer(self, c, items):
        fake_informer = MagicMock()
        fake_informer.list_if_synced.return_value = list(items)
        return self._attach_informer(c, fake_informer)

    def test_list_custom_objects_returns_cached_when_synced(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        items = [
            {"metadata": {"name": "a", "labels": {"opensandbox.io/id": "a"}}},
            {"metadata": {"name": "b", "labels": {"opensandbox.io/id": "b"}}},
        ]
        self._attach_synced_informer(c, items)
        result = c.list_custom_objects("g", "v1", "ns", "foos")
        assert result == items
        c._custom_objects_api.list_namespaced_custom_object.assert_not_called()

    def test_list_custom_objects_filters_cached_by_label_existence(
        self, k8s_runtime_config
    ):
        c = self._make_client(k8s_runtime_config)
        items = [
            {"metadata": {"name": "with-id", "labels": {"opensandbox.io/id": "x"}}},
            {"metadata": {"name": "no-id", "labels": {"other": "y"}}},
        ]
        self._attach_synced_informer(c, items)
        result = c.list_custom_objects(
            "g", "v1", "ns", "foos", label_selector="opensandbox.io/id"
        )
        assert [obj["metadata"]["name"] for obj in result] == ["with-id"]
        c._custom_objects_api.list_namespaced_custom_object.assert_not_called()

    def test_list_custom_objects_filters_cached_by_equality(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        items = [
            {"metadata": {"name": "alpha", "labels": {"team": "infra"}}},
            {"metadata": {"name": "beta", "labels": {"team": "data"}}},
        ]
        self._attach_synced_informer(c, items)
        result = c.list_custom_objects(
            "g", "v1", "ns", "foos", label_selector="team=infra"
        )
        assert [obj["metadata"]["name"] for obj in result] == ["alpha"]
        c._custom_objects_api.list_namespaced_custom_object.assert_not_called()

    def test_list_custom_objects_falls_back_when_informer_unsynced(
        self, k8s_runtime_config
    ):
        c = self._make_client(k8s_runtime_config)
        fake_informer = self._attach_informer(c, MagicMock())
        fake_informer.list_if_synced.return_value = None
        c._custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": [{"metadata": {"name": "z"}}]
        }
        result = c.list_custom_objects("g", "v1", "ns", "foos")
        assert [obj["metadata"]["name"] for obj in result] == ["z"]
        fake_informer.list_if_synced.assert_called_once_with()
        c._custom_objects_api.list_namespaced_custom_object.assert_called_once()

    def test_list_custom_objects_falls_back_on_unsupported_selector(
        self, k8s_runtime_config
    ):
        """Set-based selectors (in/notin) bypass the cache parser and hit the API."""
        c = self._make_client(k8s_runtime_config)
        self._attach_synced_informer(c, [{"metadata": {"name": "x"}}])
        c._custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": [{"metadata": {"name": "from-api"}}]
        }
        result = c.list_custom_objects(
            "g", "v1", "ns", "foos", label_selector="env in (prod, staging)"
        )
        assert [obj["metadata"]["name"] for obj in result] == ["from-api"]
        c._custom_objects_api.list_namespaced_custom_object.assert_called_once()

    @pytest.mark.parametrize("propagation_policy", [None, "Foreground"])
    def test_delete_custom_object_delegates_to_api(
        self, k8s_runtime_config, propagation_policy
    ):
        c = self._make_client(k8s_runtime_config)
        c.delete_custom_object(
            "g", "v1", "ns", "foos", "foo-1",
            grace_period_seconds=0, propagation_policy=propagation_policy,
        )
        c._custom_objects_api.delete_namespaced_custom_object.assert_called_once_with(
            group="g", version="v1", namespace="ns", plural="foos",
            name="foo-1", grace_period_seconds=0, propagation_policy=propagation_policy,
        )

    def test_patch_custom_object_delegates_to_api(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        body = {"spec": {"replicas": 2}}
        c.patch_custom_object("g", "v1", "ns", "foos", "foo-1", body)
        c._custom_objects_api.patch_namespaced_custom_object.assert_called_once_with(
            group="g", version="v1", namespace="ns", plural="foos",
            name="foo-1", body=body
        )

    def test_delete_pvc_sends_uid_precondition(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c.delete_pvc("ns", "pvc-a", uid="uid-1")
        kwargs = c._core_v1_api.delete_namespaced_persistent_volume_claim.call_args.kwargs
        assert kwargs["name"] == "pvc-a"
        assert kwargs["body"].preconditions.uid == "uid-1"

    def test_delete_pvc_reports_whether_claim_was_deleted(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        assert c.delete_pvc("ns", "pvc-a") is True
        c._core_v1_api.delete_namespaced_persistent_volume_claim.side_effect = ApiException(status=404)
        assert c.delete_pvc("ns", "pvc-a") is False

    def test_delete_pvc_without_uid_sends_no_precondition(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c.delete_pvc("ns", "pvc-a")
        c._core_v1_api.delete_namespaced_persistent_volume_claim.assert_called_once_with(
            name="pvc-a", namespace="ns"
        )

    def test_patch_pvc_uses_supported_strategic_merge_request(
        self, k8s_runtime_config
    ):
        """patch_pvc sends a strategic-merge request accepted by ApiClient."""
        c = self._make_client(k8s_runtime_config)
        api_client = ApiClient()
        c._core_v1_api = CoreV1Api(api_client)
        body = {"metadata": {"ownerReferences": [{"name": "x"}]}}
        try:
            with patch.object(
                api_client, "call_api", return_value="patched"
            ) as mock_call_api:
                result = c.patch_pvc("ns", "pvc-a", body)

            assert result == "patched"
            mock_call_api.assert_called_once()
            args, kwargs = mock_call_api.call_args
            assert args == (
                "/api/v1/namespaces/{namespace}/persistentvolumeclaims/{name}",
                "PATCH",
            )
            assert kwargs["path_params"] == {"namespace": "ns", "name": "pvc-a"}
            assert kwargs["header_params"]["Content-Type"] == (
                "application/strategic-merge-patch+json"
            )
            assert kwargs["body"] == body
            assert kwargs["auth_settings"] == ["BearerToken"]
            assert kwargs["_return_http_data_only"] is True
        finally:
            api_client.close()

    def test_create_secret_delegates_to_api(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        body = {"metadata": {"name": "my-secret"}}
        c.create_secret("ns", body)
        c._core_v1_api.create_namespaced_secret.assert_called_once_with(
            namespace="ns", body=body
        )

    def test_list_pods_returns_items(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        mock_pod = MagicMock()
        c._core_v1_api.list_namespaced_pod.return_value = MagicMock(items=[mock_pod])
        result = c.list_pods("ns", label_selector="app=foo")
        assert result == [mock_pod]
        c._core_v1_api.list_namespaced_pod.assert_called_once_with(
            namespace="ns", label_selector="app=foo"
        )

    def test_list_pods_reraises_exceptions(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._core_v1_api.list_namespaced_pod.side_effect = Exception("network error")
        with pytest.raises(Exception, match="network error"):
            c.list_pods("ns")

    def test_bounded_pod_list_skips_retries_and_rate_limit_wait(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._read_limiter = MagicMock()
        api = c.get_core_v1_api(retry=False)
        assert api.api_client.configuration.retries == 0
        with patch.object(api, "list_namespaced_pod") as read:
            c.list_pods("ns", "app=foo", limit=3, request_timeout=(0.5, 1.0))
            c._read_limiter.try_acquire.return_value = False
            with pytest.raises(TimeoutError):
                c.list_pods("ns", "app=foo", limit=3, request_timeout=(0.5, 1.0))
        read.assert_called_once_with(
            namespace="ns", label_selector="app=foo", limit=3, _request_timeout=(0.5, 1.0)
        )
        c._read_limiter.acquire.assert_not_called()

    def test_read_pod_returns_pod_and_maps_not_found_to_none(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        pod = MagicMock()
        c._core_v1_api.read_namespaced_pod.return_value = pod

        assert c.read_pod("ns", "sandbox-0") is pod
        c._core_v1_api.read_namespaced_pod.assert_called_once_with(
            namespace="ns",
            name="sandbox-0",
        )

        c._core_v1_api.read_namespaced_pod.side_effect = ApiException(status=404)
        assert c.read_pod("ns", "missing") is None

    def test_read_runtime_class_delegates_to_api(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._node_v1_api.read_runtime_class.return_value = MagicMock(metadata=MagicMock(name="gvisor"))
        result = c.read_runtime_class("gvisor")
        c._node_v1_api.read_runtime_class.assert_called_once_with("gvisor")
        assert result is not None

    def test_write_limiter_called_on_create(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        mock_limiter = MagicMock()
        c._write_limiter = mock_limiter
        c.create_custom_object("g", "v1", "ns", "foos", {})
        mock_limiter.acquire.assert_called_once()

    def test_write_limiter_called_on_delete(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        mock_limiter = MagicMock()
        c._write_limiter = mock_limiter
        c.delete_custom_object("g", "v1", "ns", "foos", "foo-1")
        mock_limiter.acquire.assert_called_once()

    def test_write_limiter_called_on_patch(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        mock_limiter = MagicMock()
        c._write_limiter = mock_limiter
        c.patch_custom_object("g", "v1", "ns", "foos", "foo-1", {})
        mock_limiter.acquire.assert_called_once()

    def test_write_limiter_called_on_create_secret(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        mock_limiter = MagicMock()
        c._write_limiter = mock_limiter
        c.create_secret("ns", {})
        mock_limiter.acquire.assert_called_once()

    def test_read_limiter_called_on_get(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._custom_objects_api.get_namespaced_custom_object.return_value = {}
        mock_limiter = MagicMock()
        c._read_limiter = mock_limiter
        c.get_custom_object("g", "v1", "ns", "foos", "foo-1")
        mock_limiter.acquire.assert_called_once()

    def test_read_limiter_called_on_list(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._custom_objects_api.list_namespaced_custom_object.return_value = {"items": []}
        mock_limiter = MagicMock()
        c._read_limiter = mock_limiter
        c.list_custom_objects("g", "v1", "ns", "foos")
        mock_limiter.acquire.assert_called_once()

    def test_read_limiter_called_on_list_pods(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        c._core_v1_api.list_namespaced_pod.return_value = MagicMock(items=[])
        mock_limiter = MagicMock()
        c._read_limiter = mock_limiter
        c.list_pods("ns")
        mock_limiter.acquire.assert_called_once()

    def test_read_limiter_called_on_read_pod(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        mock_limiter = MagicMock()
        c._read_limiter = mock_limiter
        c.read_pod("ns", "sandbox-0")
        mock_limiter.acquire.assert_called_once()

    def test_read_limiter_called_on_read_runtime_class(self, k8s_runtime_config):
        c = self._make_client(k8s_runtime_config)
        mock_limiter = MagicMock()
        c._read_limiter = mock_limiter
        c.read_runtime_class("gvisor")
        mock_limiter.acquire.assert_called_once()


@pytest.mark.parametrize("provider_kind", ["batchsandbox", "agent-sandbox"])
def test_provider_subscriptions_share_watch_and_respect_namespaces(k8s_runtime_config, provider_kind):
    from opensandbox_server.services.k8s.agent_sandbox_provider import AgentSandboxProvider
    from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

    with patch("kubernetes.config.load_kube_config"), patch(
        "opensandbox_server.services.k8s.client.WorkloadInformer", WorkloadInformer
    ), patch.object(WorkloadInformer, "start") as start:
        client = K8sClient(k8s_runtime_config)
        provider = (BatchSandboxProvider if provider_kind == "batchsandbox" else AgentSandboxProvider)(client)
        sandbox_id = "123-test"
        names = [sandbox_id, "sandbox-123-test"]
        first, second, other_namespace = MagicMock(), MagicMock(), MagicMock()
        remove_first = provider.subscribe_workload(sandbox_id, "ns-a", first)
        remove_second = provider.subscribe_workload(sandbox_id, "ns-a", second)
        remove_other = provider.subscribe_workload(sandbox_id, "ns-b", other_namespace)
        assert start.call_count == 2  # One watch per namespace, not per request.
        informer = client._lookup_informer(provider.group, provider.version, provider.plural, "ns-a")
        assert informer is not None
        for name in names:
            informer._handle_event({
                "type": "MODIFIED",
                "object": {"metadata": {"name": name, "resourceVersion": "2"}},
            })
        first.assert_called_with("MODIFIED", {"metadata": {"name": names[-1], "resourceVersion": "2"}})
        assert first.call_count == 2
        assert second.call_count == 2
        other_namespace.assert_not_called()
        assert remove_first is not None and remove_second is not None and remove_other is not None
        remove_first()
        remove_second()
        remove_other()
        assert informer._subscribers == {}
        client.stop_informers()


def test_subscribe_returns_none_if_informer_cannot_start(k8s_runtime_config):
    with patch("kubernetes.config.load_kube_config"), patch(
        "opensandbox_server.services.k8s.client.WorkloadInformer", WorkloadInformer
    ), patch.object(
        WorkloadInformer, "start", side_effect=RuntimeError("cannot start")
    ):
        client = K8sClient(k8s_runtime_config)
        assert client.subscribe_custom_objects("group", "v1", "ns", "items", ["name"], MagicMock()) is None
        assert client._informers == {}


def test_informer_thread_name_includes_api_group(k8s_runtime_config):
    """Same-plural resources in different API groups get distinguishable informers."""
    with patch("kubernetes.config.load_kube_config"), patch(
        "opensandbox_server.services.k8s.client.WorkloadInformer", WorkloadInformer
    ), patch.object(WorkloadInformer, "start"):
        client = K8sClient(k8s_runtime_config)
        handler = MagicMock()
        fsb = client.watch_custom_objects("sandbox.fast.io", "v1alpha1", "ns", "sandboxsnapshots", handler)
        pod = client.watch_custom_objects("sandbox.opensandbox.io", "v1alpha1", "ns", "sandboxsnapshots", handler)

    assert fsb is not None and pod is not None
    assert fsb._thread_name == "workload-informer-sandboxsnapshots.sandbox.fast.io-ns"
    assert pod._thread_name == "workload-informer-sandboxsnapshots.sandbox.opensandbox.io-ns"
