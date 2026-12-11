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

package com.alibaba.opensandbox.sandbox

import com.alibaba.opensandbox.sandbox.domain.models.execd.EXECD_ACCESS_TOKEN_HEADER
import okhttp3.Call
import okhttp3.Interceptor
import okhttp3.Response
import java.util.Collections
import java.util.WeakHashMap

/**
 * Keeps protected OpenSandbox credential headers off cross-origin redirect hops.
 *
 * OkHttp drops `Authorization` on a redirect that changes the origin but replays
 * every other header, and it rebuilds each hop from the application-level request,
 * so protected headers must be stripped again on every hop. A network interceptor
 * runs once per exchange, which is the only hook that also sees those redirect hops.
 *
 * Shared by [HttpClientProvider]'s clients and the SDK-owned lifecycle metrics
 * client so every outbound request path gets the same protection.
 */
internal class ProtectedHeadersRedirectInterceptor : Interceptor {
    private val crossOriginRedirectedCalls =
        Collections.synchronizedSet(Collections.newSetFromMap(WeakHashMap<Call, Boolean>()))

    override fun intercept(chain: Interceptor.Chain): Response {
        val request = chain.request()
        val call = chain.call()
        val origin = call.request().url
        val sameOrigin =
            origin.scheme == request.url.scheme &&
                origin.host == request.url.host &&
                origin.port == request.url.port
        if (sameOrigin && !crossOriginRedirectedCalls.contains(call)) {
            return chain.proceed(request)
        }
        // A return to the starting origin can also replay the original credentials.
        crossOriginRedirectedCalls.add(call)
        val builder = request.newBuilder()
        for (name in request.headers.names()) {
            if (isProtectedHeader(name)) {
                builder.removeHeader(name)
            }
        }
        return chain.proceed(builder.build())
    }

    private fun isProtectedHeader(name: String): Boolean {
        val lower = name.lowercase()
        return lower.startsWith("open-sandbox-") ||
            lower.startsWith("opensandbox-") ||
            name.equals(EXECD_ACCESS_TOKEN_HEADER, ignoreCase = true)
    }
}
