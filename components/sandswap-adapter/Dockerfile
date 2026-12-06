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

FROM golang:1.26.11 AS builder

WORKDIR /build

ARG VERSION=dev
ARG GIT_COMMIT=unknown
ARG BUILD_TIME=unknown
ARG GOFLAGS=
ARG LDFLAGS=
# Optional module proxy for restricted build networks; empty keeps Go's
# environment (proxy.golang.org) untouched.
ARG GOPROXY=
ENV GOPROXY=${GOPROXY}

# Prepare local modules to satisfy the replace directive.
COPY components/internal/go.mod components/internal/go.sum ./components/internal/
COPY components/sandswap-adapter/go.mod components/sandswap-adapter/go.sum ./components/sandswap-adapter/

RUN cd components/internal && go mod download
RUN cd components/sandswap-adapter && go mod download

# Copy sources.
COPY components/internal ./components/internal
COPY components/sandswap-adapter/. ./components/sandswap-adapter

WORKDIR /build/components/sandswap-adapter

RUN CGO_ENABLED=0 go build ${GOFLAGS} -trimpath -buildvcs=false \
    -ldflags "${LDFLAGS} -buildid= -B none \
              -X 'github.com/alibaba/opensandbox/internal/version.Version=${VERSION}' \
              -X 'github.com/alibaba/opensandbox/internal/version.BuildTime=${BUILD_TIME}' \
              -X 'github.com/alibaba/opensandbox/internal/version.GitCommit=${GIT_COMMIT}'" \
    -o /build/sandswap-adapter .

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /build/sandswap-adapter /sandswap-adapter

ENTRYPOINT ["/sandswap-adapter"]
