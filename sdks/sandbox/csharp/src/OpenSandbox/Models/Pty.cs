// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

using System.Net.WebSockets;
using System.Text;
using System.Text.Json.Serialization;

namespace OpenSandbox.Models;

/// <summary>
/// Wire constants for the OpenSandbox execd interactive PTY protocol.
/// </summary>
public static class PtyConstants
{
    /// <summary>
    /// WebSocket subprotocol negotiated on <c>GET /pty/{sessionId}/ws</c>.
    /// </summary>
    public const string WebSocketProtocol = "opensandbox-pty";

    /// <summary>
    /// Browser subprotocol prefix carrying an unpadded base64url <c>X-EXECD-ACCESS-TOKEN</c>.
    /// </summary>
    public const string WebSocketTokenPrefix = "base64url.bearer.execd.opensandbox.";

    /// <summary>
    /// RFC 6455 application close code sent when another holder takes over a session (<c>TAKEN_OVER</c>).
    /// </summary>
    public const int CloseCodeTakenOver = 4001;

    internal const byte BinStdin = 0x00;
    internal const byte BinStdout = 0x01;
    internal const byte BinStderr = 0x02;
    internal const byte BinReplay = 0x03;
}

/// <summary>
/// Options for creating a new interactive PTY or pipe shell session (<c>POST /pty</c>).
/// </summary>
public sealed class CreatePtySessionOptions
{
    /// <summary>
    /// Gets or sets the initial working directory for the shell process.
    /// </summary>
    [JsonPropertyName("cwd")]
    public string? Cwd { get; set; }

    /// <summary>
    /// Gets or sets an optional shell command executed via <c>-c</c>.
    /// </summary>
    [JsonPropertyName("command")]
    public string? Command { get; set; }
}

/// <summary>
/// Created PTY session handle returned by <c>POST /pty</c>.
/// </summary>
public sealed class PtySession
{
    /// <summary>
    /// Gets the unique PTY session identifier.
    /// </summary>
    [JsonPropertyName("session_id")]
    public required string SessionId { get; init; }
}

/// <summary>
/// Running state and replay offset of an existing PTY session (<c>GET /pty/{sessionId}</c>).
/// </summary>
public sealed class PtySessionStatus
{
    /// <summary>
    /// Gets the unique PTY session identifier.
    /// </summary>
    [JsonPropertyName("session_id")]
    public required string SessionId { get; init; }

    /// <summary>
    /// Gets a value indicating whether the shell process is currently alive.
    /// </summary>
    [JsonPropertyName("running")]
    public required bool Running { get; init; }

    /// <summary>
    /// Gets the next byte offset in the replay stream for reconnecting with <c>Since</c>.
    /// </summary>
    [JsonPropertyName("output_offset")]
    public required long OutputOffset { get; init; }
}

/// <summary>
/// Role of a WebSocket client attached to a PTY session.
/// </summary>
public enum PtySessionRole
{
    /// <summary>
    /// Exclusive read/write holder of the session.
    /// </summary>
    Holder,

    /// <summary>
    /// Concurrent read-only viewer consuming the replay stream.
    /// </summary>
    Viewer
}

/// <summary>
/// Binary output channel of a <see cref="PtyOutputFrame"/>.
/// </summary>
public enum PtyOutputChannel
{
    /// <summary>
    /// Live standard output (<c>0x01</c>).
    /// </summary>
    Stdout,

    /// <summary>
    /// Live standard error in pipe mode (<c>0x02</c>).
    /// </summary>
    Stderr,

    /// <summary>
    /// Replay snapshot or viewer delta with 8-byte big-endian offset (<c>0x03</c>).
    /// </summary>
    Replay
}

/// <summary>
/// Options for connecting to <c>GET /pty/{sessionId}/ws</c>.
/// </summary>
public sealed class PtyConnectOptions
{
    /// <summary>
    /// Gets or sets a value indicating whether to launch/attach in PTY mode (<c>true</c>, default) or pipe mode (<c>false</c> -&gt; <c>pty=0</c>).
    /// </summary>
    public bool Pty { get; set; } = true;

    /// <summary>
    /// Gets or sets an optional non-negative replay byte offset.
    /// </summary>
    public long? Since { get; set; }

    /// <summary>
    /// Gets or sets a value indicating whether to evict an active holder (<c>4001 TAKEN_OVER</c>) instead of failing with HTTP 409.
    /// </summary>
    public bool Takeover { get; set; }

    /// <summary>
    /// Gets or sets the connection role (<see cref="PtySessionRole.Holder"/> or <see cref="PtySessionRole.Viewer"/>).
    /// </summary>
    public PtySessionRole Mode { get; set; } = PtySessionRole.Holder;

    /// <summary>
    /// Gets or sets an optional timeout bounding the WebSocket opening handshake.
    /// </summary>
    public TimeSpan? ConnectTimeout { get; set; }
}

/// <summary>
/// Base type for frames decoded from a PTY WebSocket stream.
/// </summary>
public abstract class PtyFrame
{
    /// <summary>
    /// Gets the wire frame discriminator.
    /// </summary>
    public abstract string Type { get; }
}

/// <summary>
/// Initial <c>connected</c> control frame sent when a PTY WebSocket attaches.
/// </summary>
public sealed class PtyConnectedFrame : PtyFrame
{
    /// <inheritdoc />
    public override string Type => "connected";

    /// <summary>
    /// Gets the session identifier.
    /// </summary>
    public required string SessionId { get; init; }

    /// <summary>
    /// Gets the session mode (<c>pty</c> or <c>pipe</c>).
    /// </summary>
    public required string Mode { get; init; }

    /// <summary>
    /// Gets the client role (<c>holder</c> or <c>viewer</c>).
    /// </summary>
    public required string Role { get; init; }
}

/// <summary>
/// Binary <c>stdout</c>, <c>stderr</c>, or <c>replay</c> payload frame.
/// </summary>
public sealed class PtyOutputFrame : PtyFrame
{
    /// <inheritdoc />
    public override string Type => Channel switch
    {
        PtyOutputChannel.Stdout => "stdout",
        PtyOutputChannel.Stderr => "stderr",
        PtyOutputChannel.Replay => "replay",
        _ => "stdout"
    };

    /// <summary>
    /// Gets the output stream channel.
    /// </summary>
    public required PtyOutputChannel Channel { get; init; }

    /// <summary>
    /// Gets the raw output bytes.
    /// </summary>
    public required byte[] Data { get; init; }

    /// <summary>
    /// Gets the starting replay byte offset when <see cref="Channel"/> is <see cref="PtyOutputChannel.Replay"/>.
    /// </summary>
    public long? Offset { get; init; }

    /// <summary>
    /// Decodes <see cref="Data"/> as UTF-8 text.
    /// </summary>
    public string GetText() => Encoding.UTF8.GetString(Data);
}

/// <summary>
/// Control frame sent when the remote shell process exits.
/// </summary>
public sealed class PtyExitFrame : PtyFrame
{
    /// <inheritdoc />
    public override string Type => "exit";

    /// <summary>
    /// Gets the process exit code.
    /// </summary>
    public required int ExitCode { get; init; }
}

/// <summary>
/// Structured error control frame sent over a PTY WebSocket.
/// </summary>
public sealed class PtyErrorFrame : PtyFrame
{
    /// <inheritdoc />
    public override string Type => "error";

    /// <summary>
    /// Gets the server error code (e.g. <c>READ_ONLY</c>, <c>START_FAILED</c>).
    /// </summary>
    public required string Code { get; init; }

    /// <summary>
    /// Gets the human-readable error message.
    /// </summary>
    public required string Error { get; init; }
}

/// <summary>
/// Application-level <c>pong</c> frame answering a <c>ping</c> control frame.
/// </summary>
public sealed class PtyPongFrame : PtyFrame
{
    /// <inheritdoc />
    public override string Type => "pong";

    /// <summary>
    /// Gets the optional server timestamp.
    /// </summary>
    public long? Timestamp { get; init; }
}
