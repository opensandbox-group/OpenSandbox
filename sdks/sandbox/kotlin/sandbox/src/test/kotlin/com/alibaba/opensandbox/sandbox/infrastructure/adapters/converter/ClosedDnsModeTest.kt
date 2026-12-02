/*
 * Copyright 2026 The OpenSandbox Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter

import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkPolicy
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toApiNetworkPolicy
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toDomainEgressNetworkPolicy
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toDomainNetworkPolicy
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Test
import com.alibaba.opensandbox.sandbox.api.models.NetworkPolicy as ApiNetworkPolicy
import com.alibaba.opensandbox.sandbox.api.models.egress.NetworkPolicy as ApiEgressNetworkPolicy

class ClosedDnsModeTest {
    @Test
    fun `closed DNS mode roundtrips through lifecycle and egress models`() {
        val policy = NetworkPolicy.builder().dnsMode(NetworkPolicy.DnsMode.CLOSED).build()
        val lifecycle = policy.toApiNetworkPolicy()

        assertEquals(ApiNetworkPolicy.DnsMode.closed, lifecycle.dnsMode)
        assertEquals(NetworkPolicy.DnsMode.CLOSED, lifecycle.toDomainNetworkPolicy().dnsMode)
        val egress = ApiEgressNetworkPolicy(dnsMode = ApiEgressNetworkPolicy.DnsMode.closed)
        assertEquals(NetworkPolicy.DnsMode.CLOSED, egress.toDomainEgressNetworkPolicy().dnsMode)
    }
}
