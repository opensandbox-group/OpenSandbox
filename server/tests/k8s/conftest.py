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

# Import fixtures directly to avoid using pytest_plugins
import pytest
from tests.k8s.fixtures.k8s_fixtures import *  # noqa: F401, F403


@pytest.fixture(autouse=True)
def stub_workload_informer(monkeypatch):
    """Keep unit tests on mocked API calls instead of starting informer threads."""

    class _FakeInformer:
        def __init__(self, *args, **kwargs):
            pass

        def start(self):
            return None

        def stop(self):
            return None

        def get_if_synced(self, name):
            return None

        def get_immutable_if_synced(self, name):
            return None

        def list_if_synced(self):
            return None

        @property
        def write_sequence(self):
            return 0

        def invalidate(self):
            return None

        def track_write(self, response, *, start_sequence=None):
            return None

        def track_delete(self, name, response):
            return None

        def track_external_write(
            self,
            name,
            *,
            expected_uid=None,
            confirm=None,
            pre_delete_resource_version=None,
            preserves_immutable=False,
        ):
            return None

        def observe_live_get(self, name, obj, read_write_sequence):
            return None

        def observe_live_list(self, items, read_write_sequence, *, complete=False):
            return None

    monkeypatch.setattr(
        "opensandbox_server.services.k8s.client.WorkloadInformer", _FakeInformer
    )
