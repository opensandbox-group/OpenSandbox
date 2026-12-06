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
using System.Runtime.CompilerServices;
using System.Text;
using System.Text.Json;
using OpenSandbox.Core;
using OpenSandbox.Models;

namespace OpenSandbox.Services;

/// <summary>
/// Service for managing interactive PTY and pipe shell sessions inside a sandbox.
/// </summary>
public interface IExecdPty
{
    /// <summary>
    /// Allocates a new interactive PTY session (<c>POST /pty</c>).
    /// </summary>
    Task<PtySession> CreateAsync(
        CreatePtySessionOptions? options = null,
        CancellationToken cancellationToken = default);

    /// <summary>
    /// Retrieves the running status and replay byte offset of an interactive PTY session (<c>GET /pty/{sessionId}</c>).
    /// </summary>
    Task<PtySessionStatus> GetStatusAsync(
        string sessionId,
        CancellationToken cancellationToken = default);

    /// <summary>
    /// Terminates and deletes an interactive PTY session (<c>DELETE /pty/{sessionId}</c>).
    /// </summary>
    Task DeleteAsync(
        string sessionId,
        CancellationToken cancellationToken = default);

    /// <summary>
    /// Connects to an interactive PTY session over WebSocket (<c>GET /pty/{sessionId}/ws</c>).
    /// </summary>
    Task<PtyConnection> ConnectAsync(
        string sessionId,
        PtyConnectOptions? options = null,
        CancellationToken cancellationToken = default);
}

/// <summary>
/// Interactive WebSocket connection to an execd PTY or pipe shell session.
/// </summary>
public sealed class PtyConnection : IAsyncDisposable, IDisposable
{
    private const int ReceiveChunkSize = 16 * 1024;

    private readonly WebSocket _webSocket;
    private readonly SemaphoreSlim _writeLock = new(1, 1);
    private readonly SemaphoreSlim _readLock = new(1, 1);
    private bool _disposed;
    private int? _closeCode;
    private string? _closeReason;

    internal PtyConnection(WebSocket webSocket)
    {
        _webSocket = webSocket ?? throw new ArgumentNullException(nameof(webSocket));
    }

    /// <summary>
    /// Gets the WebSocket close code received from the server, if closed.
    /// </summary>
    public int? CloseCode => _closeCode ?? (_webSocket.CloseStatus.HasValue ? (int)_webSocket.CloseStatus.Value : null);

    /// <summary>
    /// Gets the WebSocket close reason received from the server, if closed.
    /// </summary>
    public string? CloseReason => _closeReason ?? _webSocket.CloseStatusDescription;

    /// <summary>
    /// Gets a value indicating whether the connection was evicted by another holder (<c>4001 TAKEN_OVER</c>).
    /// </summary>
    public bool IsTakenOver => CloseCode == PtyConstants.CloseCodeTakenOver;

    /// <summary>
    /// Sends raw stdin bytes (<c>0x00</c> + payload) to the PTY session.
    /// </summary>
    public Task SendStdinAsync(byte[] data, CancellationToken cancellationToken = default)
    {
        if (data is null)
        {
            throw new InvalidArgumentException("data cannot be null.");
        }

        var frame = new byte[1 + data.Length];
        frame[0] = PtyConstants.BinStdin;
        Buffer.BlockCopy(data, 0, frame, 1, data.Length);
        return SendRawAsync(frame, WebSocketMessageType.Binary, cancellationToken);
    }

    /// <summary>
    /// Sends UTF-8 text as a binary stdin frame (<c>0x00</c> + UTF-8 bytes).
    /// </summary>
    public Task SendStdinAsync(string text, CancellationToken cancellationToken = default)
    {
        if (text is null)
        {
            throw new InvalidArgumentException("text cannot be null.");
        }

        return SendStdinAsync(Encoding.UTF8.GetBytes(text), cancellationToken);
    }

    /// <summary>
    /// Resizes the remote PTY terminal window.
    /// </summary>
    public Task ResizeAsync(int cols, int rows, CancellationToken cancellationToken = default)
    {
        if (cols <= 0 || cols > 65535)
        {
            throw new InvalidArgumentException("cols must be between 1 and 65535.");
        }

        if (rows <= 0 || rows > 65535)
        {
            throw new InvalidArgumentException("rows must be between 1 and 65535.");
        }

        var json = JsonSerializer.SerializeToUtf8Bytes(new
        {
            type = "resize",
            cols,
            rows
        });
        return SendRawAsync(json, WebSocketMessageType.Text, cancellationToken);
    }

    /// <summary>
    /// Sends a named signal (such as <c>SIGINT</c>, <c>SIGTERM</c>, <c>SIGKILL</c>, <c>SIGQUIT</c>, <c>SIGHUP</c>) to the remote process group.
    /// </summary>
    public Task SendSignalAsync(string signal, CancellationToken cancellationToken = default)
    {
        if (string.IsNullOrWhiteSpace(signal))
        {
            throw new InvalidArgumentException("signal cannot be empty.");
        }

        var json = JsonSerializer.SerializeToUtf8Bytes(new
        {
            type = "signal",
            signal = signal.Trim()
        });
        return SendRawAsync(json, WebSocketMessageType.Text, cancellationToken);
    }

    /// <summary>
    /// Sends an application-level JSON <c>ping</c> control frame.
    /// </summary>
    public Task PingAsync(CancellationToken cancellationToken = default)
    {
        var json = JsonSerializer.SerializeToUtf8Bytes(new { type = "ping" });
        return SendRawAsync(json, WebSocketMessageType.Text, cancellationToken);
    }

    /// <summary>
    /// Reads and decodes the next <see cref="PtyFrame"/>, or returns <c>null</c> once the WebSocket closes.
    /// </summary>
    public async Task<PtyFrame?> ReadFrameAsync(CancellationToken cancellationToken = default)
    {
        ThrowIfDisposed();
        await _readLock.WaitAsync(cancellationToken).ConfigureAwait(false);
        try
        {
            if (_webSocket.State is WebSocketState.Closed or WebSocketState.CloseReceived)
            {
                CaptureCloseStatus();
                return null;
            }

            var buffer = new byte[ReceiveChunkSize];
            WebSocketReceiveResult first;
            try
            {
                first = await _webSocket.ReceiveAsync(new ArraySegment<byte>(buffer), cancellationToken).ConfigureAwait(false);
            }
            catch (OperationCanceledException)
            {
                throw;
            }
            catch (Exception ex) when (ex is not SandboxException)
            {
                CaptureCloseStatus();
                throw new SandboxInternalException($"PTY WebSocket receive failed: {ex.Message}", ex);
            }

            if (first.MessageType == WebSocketMessageType.Close)
            {
                _closeCode = first.CloseStatus.HasValue ? (int)first.CloseStatus.Value : null;
                _closeReason = first.CloseStatusDescription;
                await BestEffortAcknowledgeCloseAsync().ConfigureAwait(false);
                return null;
            }

            byte[] payload;
            if (first.EndOfMessage)
            {
                payload = new byte[first.Count];
                Buffer.BlockCopy(buffer, 0, payload, 0, first.Count);
            }
            else
            {
                using var ms = new MemoryStream();
                ms.Write(buffer, 0, first.Count);
                while (true)
                {
                    WebSocketReceiveResult next;
                    try
                    {
                        next = await _webSocket.ReceiveAsync(new ArraySegment<byte>(buffer), cancellationToken).ConfigureAwait(false);
                    }
                    catch (OperationCanceledException)
                    {
                        throw;
                    }
                    catch (Exception ex) when (ex is not SandboxException)
                    {
                        CaptureCloseStatus();
                        throw new SandboxInternalException($"PTY WebSocket receive failed: {ex.Message}", ex);
                    }

                    if (next.MessageType == WebSocketMessageType.Close)
                    {
                        _closeCode = next.CloseStatus.HasValue ? (int)next.CloseStatus.Value : null;
                        _closeReason = next.CloseStatusDescription;
                        await BestEffortAcknowledgeCloseAsync().ConfigureAwait(false);
                        return null;
                    }

                    ms.Write(buffer, 0, next.Count);
                    if (next.EndOfMessage)
                    {
                        break;
                    }
                }

                payload = ms.ToArray();
            }

            return first.MessageType == WebSocketMessageType.Binary
                ? DecodeBinaryFrame(payload)
                : DecodeTextFrame(payload);
        }
        finally
        {
            _readLock.Release();
        }
    }

    /// <summary>
    /// Streams decoded <see cref="PtyFrame"/> instances until the WebSocket closes.
    /// </summary>
    public async IAsyncEnumerable<PtyFrame> ReadFramesAsync(
        [EnumeratorCancellation] CancellationToken cancellationToken = default)
    {
        while (true)
        {
            var frame = await ReadFrameAsync(cancellationToken).ConfigureAwait(false);
            if (frame is null)
            {
                yield break;
            }

            yield return frame;
        }
    }

    /// <summary>
    /// Initiates a clean WebSocket close handshake and releases the connection.
    /// </summary>
    public async Task CloseAsync(CancellationToken cancellationToken = default)
    {
        if (_disposed)
        {
            return;
        }

        await _writeLock.WaitAsync(cancellationToken).ConfigureAwait(false);
        try
        {
            if (_webSocket.State is WebSocketState.Open or WebSocketState.CloseReceived)
            {
                await _webSocket.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, string.Empty, cancellationToken).ConfigureAwait(false);
            }
        }
        catch (OperationCanceledException)
        {
            throw;
        }
        catch (Exception)
        {
            // Ignore close handshake errors when remote peer already closed.
        }
        finally
        {
            CaptureCloseStatus();
            _writeLock.Release();
        }
    }

    /// <inheritdoc />
    public async ValueTask DisposeAsync()
    {
        if (_disposed)
        {
            return;
        }

        try
        {
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(2));
            await CloseAsync(cts.Token).ConfigureAwait(false);
        }
        catch (Exception)
        {
            // Best-effort close on disposal.
        }

        Dispose();
    }

    /// <inheritdoc />
    public void Dispose()
    {
        if (_disposed)
        {
            return;
        }

        _disposed = true;
        CaptureCloseStatus();
        _webSocket.Dispose();
        _writeLock.Dispose();
        _readLock.Dispose();
    }

    private async Task SendRawAsync(
        byte[] payload,
        WebSocketMessageType messageType,
        CancellationToken cancellationToken)
    {
        ThrowIfDisposed();
        await _writeLock.WaitAsync(cancellationToken).ConfigureAwait(false);
        try
        {
            if (_webSocket.State != WebSocketState.Open)
            {
                throw new SandboxInternalException($"PTY WebSocket connection is not open (state={_webSocket.State}).");
            }

            await _webSocket.SendAsync(
                new ArraySegment<byte>(payload),
                messageType,
                endOfMessage: true,
                cancellationToken).ConfigureAwait(false);
        }
        catch (OperationCanceledException)
        {
            throw;
        }
        catch (Exception ex) when (ex is not SandboxException)
        {
            CaptureCloseStatus();
            throw new SandboxInternalException($"PTY WebSocket send failed: {ex.Message}", ex);
        }
        finally
        {
            _writeLock.Release();
        }
    }

    private async Task BestEffortAcknowledgeCloseAsync()
    {
        if (_disposed)
        {
            return;
        }

        await _writeLock.WaitAsync().ConfigureAwait(false);
        try
        {
            if (_webSocket.State == WebSocketState.CloseReceived)
            {
                using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(1));
                await _webSocket.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, string.Empty, cts.Token).ConfigureAwait(false);
            }
        }
        catch (Exception)
        {
            // Ignore close ack errors.
        }
        finally
        {
            _writeLock.Release();
        }
    }

    private void CaptureCloseStatus()
    {
        if (_closeCode is null && _webSocket.CloseStatus.HasValue)
        {
            _closeCode = (int)_webSocket.CloseStatus.Value;
            _closeReason = _webSocket.CloseStatusDescription;
        }
    }

    private void ThrowIfDisposed()
    {
        if (_disposed)
        {
            throw new ObjectDisposedException(nameof(PtyConnection));
        }
    }

    internal static PtyFrame DecodeBinaryFrame(byte[] raw)
    {
        if (raw.Length == 0)
        {
            throw new SandboxInternalException("Received empty binary PTY frame.");
        }

        switch (raw[0])
        {
            case PtyConstants.BinStdout:
            {
                var data = new byte[raw.Length - 1];
                Buffer.BlockCopy(raw, 1, data, 0, data.Length);
                return new PtyOutputFrame { Channel = PtyOutputChannel.Stdout, Data = data };
            }
            case PtyConstants.BinStderr:
            {
                var data = new byte[raw.Length - 1];
                Buffer.BlockCopy(raw, 1, data, 0, data.Length);
                return new PtyOutputFrame { Channel = PtyOutputChannel.Stderr, Data = data };
            }
            case PtyConstants.BinReplay:
            {
                if (raw.Length < 9)
                {
                    throw new SandboxInternalException($"Malformed PTY replay frame ({raw.Length} bytes).");
                }

                ulong offsetUnsigned =
                    ((ulong)raw[1] << 56) |
                    ((ulong)raw[2] << 48) |
                    ((ulong)raw[3] << 40) |
                    ((ulong)raw[4] << 32) |
                    ((ulong)raw[5] << 24) |
                    ((ulong)raw[6] << 16) |
                    ((ulong)raw[7] << 8) |
                    raw[8];
                var offset = unchecked((long)offsetUnsigned);
                var data = new byte[raw.Length - 9];
                Buffer.BlockCopy(raw, 9, data, 0, data.Length);
                return new PtyOutputFrame
                {
                    Channel = PtyOutputChannel.Replay,
                    Offset = offset,
                    Data = data
                };
            }
            default:
                throw new SandboxInternalException($"Unknown PTY binary frame prefix: 0x{raw[0]:X2}.");
        }
    }

    internal static PtyFrame DecodeTextFrame(byte[] raw)
    {
        JsonDocument doc;
        try
        {
            doc = JsonDocument.Parse(raw);
        }
        catch (JsonException ex)
        {
            throw new SandboxInternalException($"Malformed JSON PTY control frame: {ex.Message}", ex);
        }

        using (doc)
        {
            var root = doc.RootElement;
            if (root.ValueKind != JsonValueKind.Object)
            {
                throw new SandboxInternalException("Expected JSON object in PTY control frame.");
            }

            var type = root.TryGetProperty("type", out var typeProp) && typeProp.ValueKind == JsonValueKind.String
                ? typeProp.GetString()
                : null;

            return type switch
            {
                "connected" => new PtyConnectedFrame
                {
                    SessionId = GetOptionalString(root, "session_id") ?? string.Empty,
                    Mode = GetOptionalString(root, "mode") == "pipe" ? "pipe" : "pty",
                    Role = GetOptionalString(root, "role") == "viewer" ? "viewer" : "holder"
                },
                "exit" => new PtyExitFrame
                {
                    ExitCode = root.TryGetProperty("exit_code", out var ec) && ec.TryGetInt32(out var code) ? code : 0
                },
                "error" => new PtyErrorFrame
                {
                    Code = GetOptionalString(root, "code") ?? string.Empty,
                    Error = GetOptionalString(root, "error") ?? string.Empty
                },
                "pong" => new PtyPongFrame
                {
                    Timestamp = root.TryGetProperty("timestamp", out var ts) && ts.TryGetInt64(out var tsVal) ? tsVal : null
                },
                _ => throw new SandboxInternalException($"Unknown PTY JSON frame type: '{type}'.")
            };
        }
    }

    private static string? GetOptionalString(JsonElement obj, string name) =>
        obj.TryGetProperty(name, out var prop) && prop.ValueKind == JsonValueKind.String
            ? prop.GetString()
            : null;
}
