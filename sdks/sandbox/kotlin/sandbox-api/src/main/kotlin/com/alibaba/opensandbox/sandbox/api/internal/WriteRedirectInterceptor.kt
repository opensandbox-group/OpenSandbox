/*
 * Copyright 2027 The OpenSandbox Authors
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

package com.alibaba.opensandbox.sandbox.api.internal

import okhttp3.Call
import okhttp3.Interceptor
import okhttp3.OkHttpClient
import okhttp3.Response

/** Network interceptor shared by the generated clients and the SDK's handwritten OkHttp paths. */
object WriteRedirectInterceptor : Interceptor {
    override fun intercept(chain: Interceptor.Chain): Response {
        val request = chain.request()
        val response = chain.proceed(request)
        if (!wouldChangeToGet(request.method, response.code)) return response

        // Removing Location before OkHttp chooses the next hop leaves the original
        // status and body available to the caller, even after an earlier 307/308.
        return response.newBuilder().removeHeader("Location").build()
    }

    // OkHttp 4.12 preserves PROPFIND but rewrites even a bodyless DELETE to GET.
    internal fun wouldChangeToGet(
        method: String,
        status: Int,
    ): Boolean = status in 300..303 && method != "GET" && method != "HEAD" && method != "PROPFIND"

    internal fun isInstalled(client: Call.Factory): Boolean = client is OkHttpClient && this in client.networkInterceptors

    internal fun protect(client: Call.Factory): Call.Factory {
        // Rebuilding an OkHttpClient subclass would bypass its newCall override.
        if (client !is OkHttpClient || client.javaClass != OkHttpClient::class.java) return client
        if (!client.followRedirects || isInstalled(client)) return client
        return client.newBuilder().addNetworkInterceptor(this).build()
    }
}
