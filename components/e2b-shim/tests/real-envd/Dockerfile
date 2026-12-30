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

FROM python:3.12.16-slim-bookworm@sha256:632b142d1919e68b62ff253ce73cec78dc0ea7ae7809f096f50e36311ac3d0b2
COPY requirements.txt /fixture/
RUN python -m pip install --no-cache-dir --only-binary=:all: --require-hashes -r /fixture/requirements.txt \
    && python -m pip check \
    && useradd --create-home user && chmod 700 /home/user
COPY envd loop.test check.py /fixture/
RUN chmod 0555 /fixture/envd /fixture/loop.test
ENTRYPOINT ["/fixture/loop.test", "-test.v", "-test.timeout=90s", "-real-envd"]
