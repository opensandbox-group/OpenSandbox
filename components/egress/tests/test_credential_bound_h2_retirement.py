# Copyright 2026 The OpenSandbox Authors
# SPDX-License-Identifier: Apache-2.0

"""Socket-free unit checks for upstream retirement's lifecycle predicates."""

import sys
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock

from h2.connection import ConnectionState as H2ConnectionState
from mitmproxy.connection import ConnectionState
from mitmproxy.proxy.layers import http as layers
from mitmproxy.proxy.layers.http._http2 import Http2Client

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "mitmscripts"))
from credential_bound_h2 import BoundH2Server, UpstreamFailureH2Server


class UpstreamRetirementTests(unittest.TestCase):
    def test_bound_retirement_requires_established_connection_loss(self):
        server = object.__new__(BoundH2Server)
        server._active = {1: object()}
        conn = SimpleNamespace(state=ConnectionState.OPEN)
        protocol = object.__new__(Http2Client)
        protocol.conn = conn
        protocol.h2_conn = SimpleNamespace(
            state_machine=SimpleNamespace(state=H2ConnectionState.CLIENT_OPEN)
        )
        server._association = Mock(return_value=(conn, object(), protocol, "mapped", 1))

        self.assertFalse(server._upstream_connection_failed(1))
        protocol.h2_conn.state_machine.state = H2ConnectionState.CLOSED
        self.assertTrue(server._upstream_connection_failed(1))
        server._association.return_value = (conn, object(), protocol, "connecting", None)
        self.assertFalse(server._upstream_connection_failed(1))

    def test_stock_retirement_requires_same_stream_and_connection_loss(self):
        server = object.__new__(UpstreamFailureH2Server)
        client = object()
        server.conn = client
        conn = Mock(state=ConnectionState.OPEN)
        protocol = object.__new__(Http2Client)
        protocol.conn = conn
        protocol.context = SimpleNamespace(client=client)
        protocol.h2_conn = SimpleNamespace(
            state_machine=SimpleNamespace(state=H2ConnectionState.CLIENT_OPEN)
        )
        protocol.our_stream_id = {1: 3}
        protocol.their_stream_id = {3: 1}
        stream = object.__new__(layers.HttpStream)
        stream.context = protocol.context
        stream.flow = SimpleNamespace(server_conn=conn)
        server.http_layer = SimpleNamespace(
            streams={1: stream}, connections={conn: protocol}
        )

        self.assertFalse(server._upstream_connection_failed(1))
        conn.state = ConnectionState.CAN_WRITE
        self.assertTrue(server._upstream_connection_failed(1))
        protocol.their_stream_id.clear()
        self.assertFalse(server._upstream_connection_failed(1))

    def test_retirement_waits_for_downstream_output_and_keeps_original_bound(self):
        for cls in (BoundH2Server, UpstreamFailureH2Server):
            with self.subTest(adapter=cls.__name__):
                server = object.__new__(cls)
                server._upstream_retirement_bound = None
                server.h2_conn = SimpleNamespace(
                    highest_inbound_stream_id=3,
                    stream_buffers={},
                    stream_trailers={},
                )
                server.streams = {3: object()}
                server.is_open_for_us = Mock(return_value=True)

                self.assertFalse(server._upstream_retirement_ready())
                server._begin_upstream_retirement()
                self.assertFalse(server._upstream_retirement_ready())
                server.h2_conn.highest_inbound_stream_id = 5
                server._begin_upstream_retirement()
                self.assertEqual(server._upstream_retirement_bound, 3)

                server.is_open_for_us.return_value = False
                server.h2_conn.stream_buffers[3] = [object()]
                self.assertFalse(server._upstream_retirement_ready())
                server.h2_conn.stream_buffers.clear()
                server.h2_conn.stream_trailers[3] = object()
                self.assertFalse(server._upstream_retirement_ready())
                server.h2_conn.stream_trailers.clear()
                self.assertTrue(server._upstream_retirement_ready())


if __name__ == "__main__":
    unittest.main()
