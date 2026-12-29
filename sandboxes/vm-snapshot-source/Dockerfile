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

# Copyright 2026 Alibaba Group Holding Ltd.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may obtain a copy at http://www.apache.org/licenses/LICENSE-2.0

# Both inputs must be chosen explicitly and recorded by digest in the BOM.
ARG EXECD_IMAGE
ARG BASE_IMAGE
FROM ${EXECD_IMAGE} AS execd-assets
FROM ${BASE_IMAGE}

USER 0
COPY --from=execd-assets /execd /opt/opensandbox/execd
COPY --from=execd-assets /bootstrap.sh /opt/opensandbox/bootstrap.sh
COPY --from=execd-assets /opensandbox-supervisor /opt/opensandbox/opensandbox-supervisor
RUN test -x /bin/sh && test -x /usr/bin/tail && \
    chmod 0755 /opt/opensandbox/execd /opt/opensandbox/bootstrap.sh /opt/opensandbox/opensandbox-supervisor

ENTRYPOINT ["/opt/opensandbox/bootstrap.sh"]
CMD ["tail", "-f", "/dev/null"]
