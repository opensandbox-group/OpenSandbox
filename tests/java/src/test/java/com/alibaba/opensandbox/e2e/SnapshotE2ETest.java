/*
 * Copyright 2025 The OpenSandbox Authors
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

package com.alibaba.opensandbox.e2e;

import static org.junit.jupiter.api.Assertions.*;

import com.alibaba.opensandbox.sandbox.Sandbox;
import com.alibaba.opensandbox.sandbox.SandboxManager;
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxApiException;
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxException;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedSnapshotInfos;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotFilter;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotInfo;
import java.time.Duration;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.TimeUnit;
import org.junit.jupiter.api.DisplayName;
import org.junit.jupiter.api.Tag;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.Timeout;

/**
 * Thin Java/Kotlin SDK Snapshot model round-trip test. Full snapshot filesystem restore and filter
 * matrices run in tests/python/tests/test_snapshot_e2e.py.
 */
@Tag("e2e")
@DisplayName("Snapshot SDK Contract Test (Java SDK)")
public class SnapshotE2ETest extends BaseE2ETest {

    @Test
    @DisplayName("snapshot create, poll Ready, list, and delete SDK contract")
    @Timeout(value = 5, unit = TimeUnit.MINUTES)
    void testSnapshotCreateListAndDeleteContract() throws InterruptedException {
        SandboxManager manager =
                SandboxManager.builder().connectionConfig(sharedConnectionConfig).build();
        Sandbox source = null;
        String snapshotId = null;
        String tag = "snapshot-java-" + UUID.randomUUID().toString().substring(0, 8);

        try {
            source =
                    Sandbox.builder()
                            .connectionConfig(sharedConnectionConfig)
                            .image(getSandboxImage())
                            .timeout(Duration.ofMinutes(4))
                            .readyTimeout(Duration.ofSeconds(60))
                            .metadata(Map.of("tag", tag))
                            .build();
            assertTrue(source.isHealthy());

            SnapshotInfo accepted = source.createSnapshot(tag + "-snap");
            snapshotId = accepted.getId();
            assertEquals(source.getId(), accepted.getSandboxId());
            assertEquals("full", accepted.getMode());

            SnapshotInfo ready = waitForSnapshotReady(manager, snapshotId, Duration.ofMinutes(3));
            assertEquals("Ready", ready.getStatus().getState());

            PagedSnapshotInfos listed =
                    manager.listSnapshots(
                            SnapshotFilter.builder()
                                    .sandboxId(source.getId())
                                    .states("Ready")
                                    .page(1)
                                    .pageSize(20)
                                    .build());
            assertEquals(1, listed.getSnapshotInfos().size());
            assertEquals(snapshotId, listed.getSnapshotInfos().get(0).getId());

            manager.deleteSnapshot(snapshotId);
            waitForSnapshotDeleted(manager, snapshotId, Duration.ofMinutes(2));
            snapshotId = null;
        } finally {
            if (source != null) {
                try {
                    source.kill();
                } catch (Exception ignored) {
                }
                source.close();
            }
            if (snapshotId != null) {
                try {
                    manager.deleteSnapshot(snapshotId);
                } catch (SandboxException ignored) {
                }
            }
            manager.close();
        }
    }

    private static SnapshotInfo waitForSnapshotReady(
            SandboxManager manager, String snapshotId, Duration timeout)
            throws InterruptedException {
        long deadline = System.nanoTime() + timeout.toNanos();
        while (System.nanoTime() < deadline) {
            SnapshotInfo current = manager.getSnapshot(snapshotId);
            if ("Ready".equals(current.getStatus().getState())) {
                return current;
            }
            if ("Failed".equals(current.getStatus().getState())) {
                fail("snapshot failed: " + current.getStatus().getMessage());
            }
            Thread.sleep(1000);
        }
        fail("snapshot did not become Ready within " + timeout);
        throw new IllegalStateException("unreachable");
    }

    private static void waitForSnapshotDeleted(
            SandboxManager manager, String snapshotId, Duration timeout)
            throws InterruptedException {
        long deadline = System.nanoTime() + timeout.toNanos();
        while (System.nanoTime() < deadline) {
            try {
                manager.getSnapshot(snapshotId);
            } catch (SandboxApiException ex) {
                if (Integer.valueOf(404).equals(ex.getStatusCode())) {
                    return;
                }
                throw ex;
            }
            Thread.sleep(1000);
        }
        fail("snapshot was not deleted within " + timeout);
    }
}
