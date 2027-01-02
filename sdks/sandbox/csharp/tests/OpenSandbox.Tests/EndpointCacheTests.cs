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

using OpenSandbox.Core;
using OpenSandbox.Models;
using Xunit;

namespace OpenSandbox.Tests;

public class EndpointCacheTests
{
    private static Endpoint Ep(string addr) => new() { EndpointAddress = addr, Headers = new Dictionary<string, string>() };

    [Fact]
    public void Get_ReturnsNull_OnMiss()
    {
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        Assert.Null(cache.Get(key));
    }

    [Fact]
    public void Get_ReturnsEndpoint_AfterPut()
    {
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        cache.Put(key, Ep("localhost:8080"));
        Assert.Equal("localhost:8080", cache.Get(key)?.EndpointAddress);
    }

    [Fact]
    public void Invalidate_RemovesAllEntriesForSandbox()
    {
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        cache.Put(new EndpointCacheKey("sb-1", 8080, false), Ep("a"));
        cache.Put(new EndpointCacheKey("sb-1", 18080, false), Ep("b"));
        cache.Put(new EndpointCacheKey("sb-2", 8080, false), Ep("c"));

        cache.Invalidate("sb-1");

        Assert.Null(cache.Get(new EndpointCacheKey("sb-1", 8080, false)));
        Assert.Null(cache.Get(new EndpointCacheKey("sb-1", 18080, false)));
        Assert.NotNull(cache.Get(new EndpointCacheKey("sb-2", 8080, false)));
    }

    [Fact]
    public async Task GetOrFetchAsync_DeduplicatesConcurrentRequests()
    {
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        var fetchCount = 0;

        async Task<Endpoint> Fetcher()
        {
            Interlocked.Increment(ref fetchCount);
            await Task.Delay(50);
            return Ep("result");
        }

        var tasks = Enumerable.Range(0, 5)
            .Select(_ => cache.GetOrFetchAsync(key, Fetcher))
            .ToArray();

        var results = await Task.WhenAll(tasks);

        Assert.Equal(1, fetchCount);
        Assert.All(results, r => Assert.Equal("result", r.EndpointAddress));
    }

    [Fact]
    public async Task GetOrFetchAsync_ReturnsCachedValue_WithoutCallingFetcher()
    {
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        cache.Put(key, Ep("cached"));
        var called = false;

        var result = await cache.GetOrFetchAsync(key, () =>
        {
            called = true;
            return Task.FromResult(Ep("fetched"));
        });

        Assert.Equal("cached", result.EndpointAddress);
        Assert.False(called);
    }

    [Fact]
    public async Task GetOrFetchAsync_DoesNotCache_OnError()
    {
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);

        await Assert.ThrowsAsync<InvalidOperationException>(() =>
            cache.GetOrFetchAsync(key, () => throw new InvalidOperationException("network error")));

        Assert.Equal(0, cache.Count);
    }

    [Fact]
    public void LruEviction_WhenAtCapacity()
    {
        var cache = new EndpointCache(maxSize: 3, ttlSeconds: 60);
        cache.Put(new EndpointCacheKey("sb-0", 8080, false), Ep("h0"));
        cache.Put(new EndpointCacheKey("sb-1", 8080, false), Ep("h1"));
        cache.Put(new EndpointCacheKey("sb-2", 8080, false), Ep("h2"));

        // Access sb-0 to make it recently used
        cache.Get(new EndpointCacheKey("sb-0", 8080, false));
        // Insert 4th — sb-1 should be evicted
        cache.Put(new EndpointCacheKey("sb-3", 8080, false), Ep("h3"));

        Assert.Null(cache.Get(new EndpointCacheKey("sb-1", 8080, false)));
        Assert.NotNull(cache.Get(new EndpointCacheKey("sb-0", 8080, false)));
    }

    [Fact]
    public async Task GetOrFetchAsync_RemovesEntry_WhenAllWaitersCancelBeforeFault()
    {
        // Regression: the old finally-based removal left the entry behind
        // when all waiters cancelled; a later caller then got the cached
        // fault instead of a fresh fetch.
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        var release = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
        var fetchCount = 0;

        async Task<Endpoint> Fetcher()
        {
            Interlocked.Increment(ref fetchCount);
            await release.Task;
            throw new InvalidOperationException("boom");
        }

        using var cts = new CancellationTokenSource();
        var waiter = cache.GetOrFetchAsync(key, Fetcher, cts.Token);
        await cts.CancelAsync();
        await Assert.ThrowsAnyAsync<OperationCanceledException>(() => waiter);

        // The fetch faults with every waiter gone; the entry must be dropped.
        release.TrySetResult(true);
        await Task.Yield();
        await Task.Delay(50);

        // A cached fault would surface "boom" here instead of refetching.
        var result = await cache.GetOrFetchAsync(
            key,
            () => { Interlocked.Increment(ref fetchCount); return Task.FromResult(Ep("fresh")); });
        Assert.Equal(2, fetchCount);
        Assert.Equal("fresh", result.EndpointAddress);
    }

    [Fact]
    public async Task GetOrFetchAsync_RemovesSettledEntry_EvenWithoutWaiters()
    {
        // Regression: a settled entry used to linger in the inflight map
        // when its only waiter cancelled, so a later cache-miss caller was
        // served the stale endpoint instead of triggering a fresh fetch.
        var cache = new EndpointCache(maxSize: 1, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        var other = new EndpointCacheKey("sb-2", 8080, false);
        var fetchCount = 0;
        var release = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);

        async Task<Endpoint> Fetcher()
        {
            Interlocked.Increment(ref fetchCount);
            // Gate the fetch so it is still in flight when the waiter cancels.
            await release.Task;
            return Ep("first");
        }

        using (var cts = new CancellationTokenSource())
        {
            var waiter = cache.GetOrFetchAsync(key, Fetcher, cts.Token);
            await cts.CancelAsync();
            await Assert.ThrowsAnyAsync<OperationCanceledException>(() => waiter);
            // The fetch settles with every waiter gone.
            release.TrySetResult(true);
        }

        await Task.Delay(50);
        // Evict the cached endpoint so the next lookup is a cache miss; a
        // lingering inflight entry would serve "first" without refetching.
        cache.Put(other, Ep("other"));

        var result = await cache.GetOrFetchAsync(
            key,
            () => { Interlocked.Increment(ref fetchCount); return Task.FromResult(Ep("second")); });
        Assert.Equal(2, fetchCount);
        Assert.Equal("second", result.EndpointAddress);
    }

    [Fact]
    public async Task GetOrFetchAsync_StaleSettledRemoval_DoesNotEvictNewerFetch()
    {
        // Invalidate() during a fetch installs a new generation; the stale
        // removal must only delete its own entry.
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        var firstRelease = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
        var fetchCount = 0;

        Task<Endpoint> Fetcher()
        {
            var n = Interlocked.Increment(ref fetchCount);
            return n == 1
                ? firstRelease.Task.ContinueWith(_ => Ep("stale"))
                : Task.FromResult(Ep("fresh"));
        }

        var stale = cache.GetOrFetchAsync(key, Fetcher);
        cache.Invalidate("sb-1");
        var fresh = cache.GetOrFetchAsync(key, Fetcher);

        firstRelease.TrySetResult(true);
        await stale;

        // Served from the fresh fetch's cache entry; a third fetch here
        // would mean the stale removal evicted it.
        var third = await cache.GetOrFetchAsync(key, Fetcher);
        Assert.Equal(2, fetchCount);
        Assert.Equal("fresh", third.EndpointAddress);
    }

    [Fact]
    public async Task GetOrFetchAsync_CachesResult_WhenAnotherSandboxIsInvalidatedMidFetch()
    {
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        var release = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
        var fetchCount = 0;

        async Task<Endpoint> Fetcher()
        {
            Interlocked.Increment(ref fetchCount);
            await release.Task;
            return Ep("a");
        }

        var pending = cache.GetOrFetchAsync(key, Fetcher);
        // sb-2 has nothing cached or in flight; sb-1's fetch must be unaffected.
        cache.Invalidate("sb-2");
        release.TrySetResult(true);
        await pending;

        Assert.Equal("a", cache.Get(key)?.EndpointAddress);
        var again = await cache.GetOrFetchAsync(key, Fetcher);
        Assert.Equal("a", again.EndpointAddress);
        Assert.Equal(1, fetchCount);
    }

    [Fact]
    public async Task GetOrFetchAsync_DoesNotCache_WhenOwnSandboxIsInvalidatedMidFetch()
    {
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        var release = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);

        async Task<Endpoint> Fetcher()
        {
            await release.Task;
            return Ep("stale");
        }

        var pending = cache.GetOrFetchAsync(key, Fetcher);
        cache.Invalidate("sb-1");
        release.TrySetResult(true);

        // The caller that started before the invalidation still gets its result...
        Assert.Equal("stale", (await pending).EndpointAddress);
        // ...but it must not repopulate the cache.
        Assert.Null(cache.Get(key));
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void PutAndGet_IsolateCachedEndpointFromCallerMutations(bool replace)
    {
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        if (replace)
        {
            cache.Put(key, Ep("old"));
        }

        var originalHeaders = new Dictionary<string, string> { ["X-Route"] = "original" };
        var original = new Endpoint
        {
            EndpointAddress = "host:8080",
            Headers = originalHeaders,
            Origin = "origin-a",
            EgressRouting = EgressRouting.ControlPlane
        };
        cache.Put(key, original);

        // Mutate caller's input after Put (both properties and underlying dictionary).
        original.EndpointAddress = "caller:8080";
        originalHeaders["X-Route"] = "caller";
        original.Origin = "caller-origin";

        for (var i = 0; i < 2; i++)
        {
            var result = cache.Get(key);
            Assert.NotNull(result);
            Assert.NotSame(original, result);
            Assert.Equal("host:8080", result!.EndpointAddress);
            Assert.Equal("original", result.Headers["X-Route"]);
            Assert.Equal("origin-a", result.Origin);
            Assert.Equal(EgressRouting.ControlPlane, result.EgressRouting);

            // Mutate returned endpoint and backing dictionary.
            result.EndpointAddress = "mutated:8080";
            result.Origin = "mutated-origin";
            ((IDictionary<string, string>)result.Headers).Clear();
            result.Headers = new Dictionary<string, string> { ["X-Route"] = "replaced" };
        }
    }

    [Fact]
    public async Task GetOrFetchAsync_IsolatesCacheHitAndConcurrentWaiters()
    {
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        var release = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
        var fetchedHeaders = new Dictionary<string, string> { ["X-Token"] = "secret" };
        var fetched = new Endpoint
        {
            EndpointAddress = "result:8080",
            Headers = fetchedHeaders,
            Origin = "origin-1",
            EgressRouting = EgressRouting.ControlPlane
        };
        var fetchCount = 0;

        async Task<Endpoint> Fetcher()
        {
            Interlocked.Increment(ref fetchCount);
            await release.Task;
            return fetched;
        }

        var tasks = Enumerable.Range(0, 5)
            .Select(_ => cache.GetOrFetchAsync(key, Fetcher))
            .ToArray();

        release.TrySetResult(true);
        var results = await Task.WhenAll(tasks);

        // Even if the fetcher retains and mutates its object, waiters and cache stay intact.
        fetched.EndpointAddress = "fetcher-mutated:8080";
        fetchedHeaders["X-Token"] = "fetcher-mutated";
        fetched.Origin = "fetcher-mutated";

        Assert.Equal(1, fetchCount);
        for (var i = 0; i < results.Length; i++)
        {
            var r = results[i];
            Assert.NotSame(fetched, r);
            Assert.Equal("result:8080", r.EndpointAddress);
            Assert.Equal("secret", r.Headers["X-Token"]);
            Assert.Equal("origin-1", r.Origin);
            Assert.Equal(EgressRouting.ControlPlane, r.EgressRouting);

            // Mutate this waiter's result; subsequent waiters in this loop must not observe it.
            r.EndpointAddress = $"waiter-{i}:8080";
            ((IDictionary<string, string>)r.Headers)["X-Token"] = $"waiter-{i}";
            r.Origin = $"waiter-{i}";
        }

        // Subsequent cache-hit lookup via GetOrFetchAsync must still see the clean entry.
        var cached = await cache.GetOrFetchAsync(key, Fetcher);
        Assert.Equal(1, fetchCount);
        Assert.Equal("result:8080", cached.EndpointAddress);
        Assert.Equal("secret", cached.Headers["X-Token"]);
        Assert.Equal("origin-1", cached.Origin);
        Assert.Equal(EgressRouting.ControlPlane, cached.EgressRouting);

        // Mutating the cache-hit result must not poison the next cache hit.
        cached.EndpointAddress = "hit-mutated:8080";
        ((IDictionary<string, string>)cached.Headers).Clear();
        cached.Origin = "hit-mutated";

        var cachedAgain = await cache.GetOrFetchAsync(key, Fetcher);
        Assert.Equal("result:8080", cachedAgain.EndpointAddress);
        Assert.Equal("secret", cachedAgain.Headers["X-Token"]);
        Assert.Equal("origin-1", cachedAgain.Origin);
    }

    [Fact]
    public async Task GetOrFetchAsync_IsolatesConcurrentWaiters_WhenInvalidatedMidFetch()
    {
        var cache = new EndpointCache(maxSize: 10, ttlSeconds: 60);
        var key = new EndpointCacheKey("sb-1", 8080, false);
        var release = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);

        async Task<Endpoint> Fetcher()
        {
            await release.Task;
            return new Endpoint
            {
                EndpointAddress = "stale:8080",
                Headers = new Dictionary<string, string> { ["X-Token"] = "v1" },
                Origin = "origin-v1"
            };
        }

        var t1 = cache.GetOrFetchAsync(key, Fetcher);
        var t2 = cache.GetOrFetchAsync(key, Fetcher);
        cache.Invalidate("sb-1");
        release.TrySetResult(true);

        var r1 = await t1;
        var r2 = await t2;
        Assert.NotSame(r1, r2);
        r1.EndpointAddress = "changed";
        ((IDictionary<string, string>)r1.Headers)["X-Token"] = "changed";

        Assert.Equal("stale:8080", r2.EndpointAddress);
        Assert.Equal("v1", r2.Headers["X-Token"]);
        Assert.Null(cache.Get(key));
    }
}
