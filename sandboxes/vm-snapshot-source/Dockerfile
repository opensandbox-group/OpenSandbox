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
