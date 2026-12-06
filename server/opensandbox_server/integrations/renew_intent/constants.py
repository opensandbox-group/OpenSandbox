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

# Drop intents whose observed_at is older than this (vs wall clock).
INTENT_MAX_AGE_SECONDS = 300

# BRPOP block timeout so workers periodically observe shutdown.
BRPOP_TIMEOUT_SECONDS = 5

# Server proxy renew: max sandbox_ids tracked (LRU); caps memory.
PROXY_RENEW_MAX_TRACKED_SANDBOXES = 8192

# Max unique sandbox_ids buffered in the pending coalescing queue; caps memory
# and applies backpressure to Redis BRPOP feeders while shedding proxy bursts.
RENEW_INTENT_MAX_PENDING_SANDBOXES = 8192

# Minimum seconds between warning logs when non-blocking proxy enqueue drops.
DROP_LOG_MIN_INTERVAL_SECONDS = 10.0
