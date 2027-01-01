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

package com.alibaba.opensandbox.e2e;

import static org.junit.jupiter.api.Assertions.*;

import com.alibaba.opensandbox.sandbox.Sandbox;
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxApiException;
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.Execution;
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.EntryInfo;
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.WriteEntry;
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.CreateIsolatedSessionRequest;
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedBackgroundRun;
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedCapabilities;
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedRunLogs;
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedRunRequest;
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedRunStatus;
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedSessionSummary;
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedWorkspaceSpec;
import com.alibaba.opensandbox.sandbox.domain.services.IsolationSession;
import java.time.Duration;
import java.util.List;
import java.util.Map;
import java.util.stream.Collectors;
import org.junit.jupiter.api.*;

/**
 * Thin Java/Kotlin SDK transport and serialization contract tests for /v1/isolated/*. Exhaustive
 * bwrap namespace/overlay/bind kernel matrices run in tests/python.
 */
@TestInstance(TestInstance.Lifecycle.PER_CLASS)
@TestMethodOrder(MethodOrderer.OrderAnnotation.class)
public class IsolatedSessionE2ETest extends BaseE2ETest {

    private Sandbox sandbox;

    private static String stdoutText(Execution exec) {
        return exec.getLogs().getStdout().stream()
                .map(m -> m.getText())
                .collect(Collectors.joining());
    }

    @BeforeAll
    void setup() {
        sandbox =
                Sandbox.builder()
                        .connectionConfig(sharedConnectionConfig)
                        .image(getSandboxImage())
                        .readyTimeout(Duration.ofMinutes(2))
                        .extensions(Map.of("bootstrap.execd.isolation", "enable"))
                        .build();

        IsolatedCapabilities caps = sandbox.isolation().capabilities();
        if (!caps.getAvailable()) {
            fail(
                    "Isolation NOT available: "
                            + (caps.getMessage() != null ? caps.getMessage() : "unknown reason"));
        }
    }

    @AfterAll
    void tearDown() {
        if (sandbox != null) {
            try {
                sandbox.kill();
            } catch (Exception ignored) {
            }
            sandbox.close();
        }
    }

    private IsolationSession createRwSession() {
        return sandbox.isolation()
                .create(
                        new CreateIsolatedSessionRequest(
                                new IsolatedWorkspaceSpec("/tmp", "rw"),
                                null,
                                "balanced",
                                null,
                                null,
                                null,
                                null,
                                null,
                                null,
                                null,
                                null));
    }

    @Test
    @Order(1)
    void testLifecycleAttachAndList() {
        IsolationSession created = createRwSession();
        String sessionId = created.getSessionId();
        assertNotNull(sessionId);
        assertEquals("active", created.get().getStatus());

        created.run("printf 'java-attached' > /tmp/java-iso-attach.txt");

        IsolationSession attached = sandbox.isolation().attach(sessionId);
        assertEquals(sessionId, attached.getSessionId());
        assertNotNull(attached.getInfo().getWorkspace());
        assertEquals("/tmp", attached.getInfo().getWorkspace().getPath());

        List<IsolatedSessionSummary> listed = sandbox.isolation().list();
        assertTrue(listed.stream().anyMatch(item -> sessionId.equals(item.getSessionId())));

        Execution readBack = attached.run("cat /tmp/java-iso-attach.txt");
        assertEquals("java-attached", stdoutText(readBack));

        attached.delete();

        assertThrows(
                SandboxApiException.class,
                () -> sandbox.isolation().attach("00000000-0000-0000-0000-000000000000"));
    }

    @Test
    @Order(2)
    void testForegroundRunAndBackgroundCursorLogs() throws InterruptedException {
        IsolationSession session = createRwSession();
        try {
            Execution fg =
                    session.run(
                            new IsolatedRunRequest(
                                    "printf 'java-fg-%s' \"$ISO_VAR\"",
                                    Map.of("ISO_VAR", "ok"), 30));
            assertEquals("java-fg-ok", stdoutText(fg));

            IsolatedBackgroundRun bg = session.runBackground("printf 'java-bg-ok\\n'", null);
            assertNotNull(bg.getRunId());
            long deadline = System.currentTimeMillis() + 20_000;
            IsolatedRunStatus status = null;
            while (System.currentTimeMillis() < deadline) {
                status = session.getRunStatus(bg.getRunId());
                if (!status.getRunning()) {
                    break;
                }
                Thread.sleep(150);
            }
            assertNotNull(status);
            assertFalse(status.getRunning());
            assertEquals(Integer.valueOf(0), status.getExitCode());

            IsolatedRunLogs logs = session.getRunLogs(bg.getRunId(), 0L);
            assertTrue(logs.getText().contains("java-bg-ok"));
            assertTrue(logs.getCursor() > 0);

            IsolatedRunLogs tail = session.getRunLogs(bg.getRunId(), logs.getCursor());
            assertEquals("", tail.getText());
            assertEquals(logs.getCursor(), tail.getCursor());
        } finally {
            session.delete();
        }
    }

    @Test
    @Order(3)
    void testFilesWriteReadBytesAndListDirectory() {
        IsolationSession session = createRwSession();
        try {
            String dir = "/tmp/java_iso_files_" + System.currentTimeMillis();
            String textPath = dir + "/hello.txt";
            String binPath = dir + "/raw.bin";
            byte[] rawBytes = new byte[] {0x00, 0x01, 0x02, (byte) 0xff};

            session.getFiles()
                    .createDirectories(List.of(WriteEntry.builder().path(dir).mode(755).build()));
            session.getFiles()
                    .write(
                            List.of(
                                    WriteEntry.builder()
                                            .path(textPath)
                                            .data("hello-java-iso")
                                            .mode(644)
                                            .build(),
                                    WriteEntry.builder()
                                            .path(binPath)
                                            .data(rawBytes)
                                            .mode(644)
                                            .build()));

            assertEquals("hello-java-iso", session.getFiles().readFile(textPath));
            assertArrayEquals(rawBytes, session.getFiles().readByteArray(binPath));

            List<EntryInfo> entries = session.getFiles().listDirectory(dir);
            assertEquals(2, entries.size());

            session.getFiles().deleteFiles(List.of(textPath, binPath));
        } finally {
            session.delete();
        }
    }
}
