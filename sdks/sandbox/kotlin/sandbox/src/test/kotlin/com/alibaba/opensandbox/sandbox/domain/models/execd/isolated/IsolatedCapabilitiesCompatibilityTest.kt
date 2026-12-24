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

package com.alibaba.opensandbox.sandbox.domain.models.execd.isolated

import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertSame
import org.junit.jupiter.api.Test

class IsolatedCapabilitiesCompatibilityTest {
    @Test
    fun `net availability flags follow the pre-existing properties`() {
        val hardening = HardeningStatus(initMode = "pid1")

        // The seventh positional argument is still hardening, and so is the seventh component.
        val (_, _, _, _, _, _, seventh, setprivNetAvailable, usernsNetAvailable) =
            IsolatedCapabilities(true, "bwrap", "1.0", null, true, true, hardening, true, false)

        assertSame(hardening, seventh)
        assertEquals(true, setprivNetAvailable)
        assertEquals(false, usernsNetAvailable)
    }
}
