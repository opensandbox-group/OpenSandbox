# Copyright 2026 The OpenSandbox Authors
# SPDX-License-Identifier: Apache-2.0

"""Incremental dispatch complexity and deterministic publication boundaries."""

import random
import threading
import types
import unittest
from contextlib import contextmanager
from dataclasses import FrozenInstanceError
from unittest.mock import patch

import test_subject_revision as f
from subject_admission import SubjectAdmissionRuntime, SubjectRegistry

s = f.subject
SOURCES = ("192.0.2.1", "2001:db8::1", "::ffff:192.0.2.1")


class AccessMap(dict):
    """Count point accesses and every visited element, including full copies."""

    visits = 0

    def get(self, *args):
        self.visits += 1
        return super().get(*args)

    def __getitem__(self, key):
        self.visits += 1
        return super().__getitem__(key)

    def __setitem__(self, key, value):
        self.visits += 1
        return super().__setitem__(key, value)

    def __delitem__(self, key):
        self.visits += 1
        return super().__delitem__(key)

    def __contains__(self, key):
        self.visits += 1
        return super().__contains__(key)

    def __iter__(self):
        for key in super().__iter__():
            self.visits += 1
            yield key

    def keys(self):
        return iter(self)

    def values(self):
        for value in super().values():
            self.visits += 1
            yield value

    def items(self):
        for item in super().items():
            self.visits += 1
            yield item


class IncrementalTest(unittest.TestCase):
    def setUp(self):
        self.owner = f.make_owner(max_subjects=3, retained_payload_budget=12288,
                                  tls_capacity=4, process_tls_capacity=8, static_passthrough=())
        self.addCleanup(self.owner.close)
        self.sequence = 0

    def command(self, operation, target=f.A, sources=SOURCES):
        self.sequence += 1
        kwargs = {"sourceAddresses": list(sources)} if operation == "register" else {}
        return self.owner.lifecycle(operation, f.command(self.sequence, target, **kwargs))["result"]

    def install(self, target=f.A, epoch=1, host="api.example.com"):
        item = f.snapshot(target, epoch, host)
        self.owner.prepare(target, item.revision, item.payload)
        self.owner.commit(target, item.revision)
        return item

    def assert_views(self, target, snapshot):
        views = [self.owner.lookup_source(address) for address in SOURCES]
        if target is None:
            self.assertEqual(views, [None] * len(SOURCES))
        else:
            self.assertTrue(all(view is not None and view.target == target and view.snapshot == snapshot for view in views))
            self.assertTrue(all(view is views[0] for view in views))
        return views[0]

    def start(self, operation):
        errors = []

        def run():
            try:
                operation()
            except BaseException as error:
                errors.append(error)

        thread = threading.Thread(target=run)
        thread.start()
        return thread, errors

    def finish(self, thread, errors):
        thread.join(5)
        self.assertFalse(thread.is_alive())
        self.assertEqual(errors, [])

    def test_commit_registry_fence_and_deadline_precede_atomic_address_publication(self):
        self.command("register")
        old = self.install()
        previous = self.assert_views(f.A, old)
        registry = previous.registry
        token = self.owner.admit_tls(SOURCES[0], "api.example.com", destination_port=443).token
        self.addCleanup(registry.release, token)
        inflight = registry.acquire_request(token)
        self.addCleanup(registry.finish_request, inflight.handle)
        item = f.snapshot(f.A, 2, None)
        self.owner.prepare(f.A, item.revision, item.payload)
        entered, release = threading.Event(), threading.Event()
        publish = registry.publish_dispatch

        def blocked(snapshot, view):
            publish(snapshot, view)
            entered.set()
            if not release.wait(5):
                raise AssertionError("registry publication barrier timed out")

        with patch.object(registry, "publish_dispatch", side_effect=blocked):
            thread, errors = self.start(lambda: self.owner.commit(f.A, item.revision))
            try:
                self.assertTrue(entered.wait(5))
                self.assertIs(self.assert_views(f.A, old), previous)
                self.assertEqual(registry.acquire_request(token).reason, "connection_fenced")
                state = registry.drain_state(token)
                self.assertTrue(state.fenced)
                self.assertIsNotNone(state.deadline)
            finally:
                release.set()
                self.finish(thread, errors)
        current = self.assert_views(f.A, item)
        self.assertIsNot(current, previous)
        self.assertEqual(previous.snapshot, old)
        with self.assertRaises(FrozenInstanceError):
            previous.snapshot = item

    def test_one_cell_assignment_switches_all_addresses_before_receipt(self):
        self.command("register")
        old = self.install()
        previous = self.assert_views(f.A, old)
        entry = self.owner._entries[f.A.subject_key]
        item = f.snapshot(f.A, 2)
        self.owner.prepare(f.A, item.revision, item.payload)
        entered, release = threading.Event(), threading.Event()
        assign = type(entry.publication).__setattr__

        def observed(unit, name, value):
            assign(unit, name, value)
            if unit is entry.publication and name == "dispatch":
                entered.set()
                if not release.wait(5):
                    raise AssertionError("cell assignment barrier timed out")

        with patch.object(type(entry.publication), "__setattr__", observed):
            thread, errors = self.start(lambda: self.owner.commit(f.A, item.revision))
            try:
                self.assertTrue(entered.wait(5))
                self.assert_views(f.A, item)
                self.assertEqual(previous.snapshot, old)
            finally:
                release.set()
                self.finish(thread, errors)

    def test_register_is_deny_first_even_during_partial_address_insertion(self):
        entered, release = threading.Event(), threading.Event()

        class PausedMap(dict):
            def __setitem__(mapping, address, unit):
                super().__setitem__(address, unit)
                if len(mapping) == 1:
                    entered.set()
                    if not release.wait(5):
                        raise AssertionError("address insertion barrier timed out")

        self.owner._source_index = PausedMap()
        thread, errors = self.start(lambda: self.command("register"))
        try:
            self.assertTrue(entered.wait(5))
            self.assert_views(None, None)
        finally:
            release.set()
            self.finish(thread, errors)
        self.assert_views(f.A, None)
        self.assertEqual(self.owner.admit_tls(SOURCES[0], "api.example.com", destination_port=443).reason,
                         "snapshot_missing")
        self.assertEqual(self.command("register")["outcome"], "already_registered")
        self.assertEqual(self.command("register", f.B)["outcome"], "subject_conflict")

    def test_unload_revokes_all_addresses_before_slow_failing_close(self):
        self.command("register")
        old = self.install()
        previous = self.assert_views(f.A, old)
        entry = self.owner._entries[f.A.subject_key]
        entered, release = threading.Event(), threading.Event()

        def close():
            entered.set()
            if not release.wait(5):
                raise AssertionError("receiver close barrier timed out")
            raise RuntimeError("fixture close failure")

        with patch.object(entry.receiver, "close", side_effect=close):
            thread, errors = self.start(lambda: self.command("unload"))
            try:
                self.assertTrue(entered.wait(5))
                self.assert_views(None, None)
                self.assertIsNone(entry.publication.dispatch)
            finally:
                release.set()
                self.finish(thread, errors)
        self.assertEqual(previous.snapshot, old)
        self.command("register", f.B)
        self.assert_views(f.B, None)
        self.assertIsNot(self.owner._entries[f.B.subject_key].publication, entry.publication)
        # An old entry's late publication cannot touch a replacement's unit.
        entry.snapshot = old
        self.owner._publish_entry(entry)
        self.assert_views(f.B, None)
        self.owner._revoke_entry(entry)
        self.assert_views(f.B, None)

    def test_suspend_and_receiver_failure_revoke_before_transport_close(self):
        for operation in ("suspend", "failure"):
            with self.subTest(operation=operation):
                self.command("register")
                self.install()
                entry = self.owner._entries[f.A.subject_key]
                runtime = SubjectAdmissionRuntime(self.owner)
                self.owner._teardown = runtime
                entered, release = threading.Event(), threading.Event()

                def close(ticket):
                    self.assertTrue(all(self.owner.lookup_source(a).snapshot is None for a in SOURCES))
                    entered.set()
                    if not release.wait(5):
                        raise AssertionError("transport close barrier timed out")
                    raise RuntimeError("fixture teardown failure")

                def execute():
                    if operation == "suspend":
                        self.command("suspend")
                    else:
                        with self.assertRaises(s.SubjectError) as error:
                            self.owner.readback(f.A)
                        self.assertEqual(error.exception.outcome, "subject_failed")

                with patch.object(runtime, "teardown", side_effect=close), patch.object(
                        entry.receiver, "readback", side_effect=RuntimeError("fixture receiver failure")):
                    thread, errors = self.start(execute)
                    try:
                        self.assertTrue(entered.wait(5))
                        self.assert_views(f.A, None)
                    finally:
                        release.set()
                        self.finish(thread, errors)
                self.owner._teardown = None
                self.command("unload")

    def test_partial_publication_and_registry_errors_clear_every_route(self):
        for failure in ("address", "registry"):
            with self.subTest(failure=failure):
                owner = f.make_owner(tls_capacity=2, process_tls_capacity=4, static_passthrough=())
                self.addCleanup(owner.close)
                owner.lifecycle("register", f.command(1, f.B, sourceAddresses=["192.0.2.9"]))

                class BrokenMap(dict):
                    def __setitem__(mapping, address, unit):
                        super().__setitem__(address, unit)
                        raise RuntimeError("fixture publication failure")

                if failure == "address":
                    owner._source_index = BrokenMap(owner._source_index)
                with patch.object(SubjectRegistry, "publish_dispatch", **(
                        {"side_effect": RuntimeError("fixture registry failure")} if failure == "registry"
                        else {"autospec": True, "side_effect": SubjectRegistry.publish_dispatch})):
                    with self.assertRaises(s.SubjectError) as error:
                        owner.lifecycle("register", f.command(2, sourceAddresses=list(SOURCES)))
                self.assertEqual(error.exception.outcome, "internal_error")
                self.assertTrue(owner._terminal)
                for address in (*SOURCES, "192.0.2.9"):
                    self.assertIsNone(owner.lookup_source(address))

    def test_reader_holding_a_cell_sees_terminal_and_close_revocation(self):
        for ending in ("terminal", "close"):
            with self.subTest(ending=ending):
                owner = f.make_owner(tls_capacity=2, process_tls_capacity=4, static_passthrough=())
                self.addCleanup(owner.close)
                owner.lifecycle("register", f.command(1, sourceAddresses=list(SOURCES)))
                fetched, release, views = threading.Event(), threading.Event(), []

                class PausedMap(dict):
                    def get(mapping, *args):
                        cell = super().get(*args)
                        fetched.set()
                        if not release.wait(5):
                            raise AssertionError("reader was not released")
                        return cell

                owner._source_index = PausedMap(owner._source_index)
                thread, errors = self.start(lambda: views.append(owner.lookup_source(SOURCES[0])))
                try:
                    self.assertTrue(fetched.wait(5))
                    if ending == "close":
                        owner.close()
                    else:
                        with patch.object(owner, "_publish_entry", side_effect=RuntimeError("fixture")):
                            with self.assertRaises(s.SubjectError):
                                owner.lifecycle("register", f.command(2, f.B, sourceAddresses=["192.0.2.9"]))
                        self.assertTrue(owner._terminal)
                finally:
                    release.set()
                    self.finish(thread, errors)
                self.assertEqual(views, [None])

    def test_fixed_seed_concurrent_churn_preserves_subject_and_generation(self):
        self.command("register")
        self.command("register", f.B, ("192.0.2.9",))
        self.install(f.B)
        stable = self.owner.lookup_source("192.0.2.9")
        rng = random.Random(23005)
        start, phase = threading.Barrier(2), threading.Barrier(2)
        target, epoch = f.A, 0
        expected = [target, None]
        errors = []

        def reader():
            try:
                for _ in range(100):
                    start.wait(5)
                    # Two reads may straddle a commit. Only compare a bracket
                    # whose immutable view stayed the same on the first source.
                    for _ in range(40):
                        first = self.owner.lookup_source(SOURCES[0])
                        middle = [self.owner.lookup_source(a) for a in SOURCES[1:]]
                        last = self.owner.lookup_source(SOURCES[0])
                        if first is not None:
                            self.assertEqual(first.target.subject_key, f.A.subject_key)
                            if first.snapshot is not None:
                                self.assertEqual(first.snapshot.revision.subject_generation,
                                                 first.target.subject_generation)
                        if first is last:
                            self.assertTrue(all(view is first for view in middle))
                        self.assertIs(self.owner.lookup_source("192.0.2.9"), stable)
                    phase.wait(5)
                    self.assert_views(*expected)
                    phase.wait(5)
            except BaseException as error:
                errors.append(error)
                start.abort()
                phase.abort()

        thread = threading.Thread(target=reader)
        thread.start()
        try:
            for step in range(100):
                start.wait(5)
                action = rng.choice(("commit", "suspend", "reuse"))
                if action == "commit":
                    epoch += 1
                    expected[:] = target, self.install(target, epoch)
                elif action == "suspend":
                    self.command("suspend", target)
                    expected[:] = target, None
                else:
                    self.command("unload", target)
                    target = s.Target(f.A.subject_key, f"generation-{step}")
                    self.command("register", target)
                    epoch = 0
                    expected[:] = target, None
                phase.wait(5)
                phase.wait(5)
        except BaseException:
            start.abort()
            phase.abort()
            raise
        finally:
            thread.join(5)
        self.assertFalse(thread.is_alive())
        self.assertEqual(errors, [])


class ComplexityTest(unittest.TestCase):
    def test_counted_commit_reuses_prepared_selector_view(self):
        import bench_subject_revision as bench

        owner = bench.seed(1)
        self.addCleanup(owner.close)
        counts = bench.sample_operation(owner, "commit", bench.payload(1), epoch=2, count=True)
        self.assertEqual(counts["publish_dispatch_calls"], 1)
        entry = owner._entries[bench.target(0).subject_key]
        self.assertIs(entry.registry._view, entry.receiver.active_selector_view(entry.snapshot.revision))

    def test_subject_operations_have_constant_entry_and_publication_counts(self):
        for n in (1, 256, 2048, 4096):
            with self.subTest(subjects=n):
                owner = f.make_owner(max_subjects=n, retained_payload_budget=4096 * n,
                                     tls_capacity=1, process_tls_capacity=n, static_passthrough=())
                sequence = 0

                def command(operation, target, address=None):
                    nonlocal sequence
                    sequence += 1
                    kwargs = {} if address is None else {"sourceAddresses": [address]}
                    result = owner.lifecycle(operation, f.command(sequence, target, **kwargs))["result"]
                    return result["httpStatus"], result["outcome"]

                @contextmanager
                def counted(operation):
                    owner._entries.visits = owner._source_index.visits = 0
                    with patch.object(SubjectRegistry, "publish_dispatch", autospec=True,
                                      side_effect=SubjectRegistry.publish_dispatch) as publish:
                        yield
                    self.assertLessEqual(publish.call_count, 1, (n, operation))
                    self.assertLessEqual(owner._entries.visits, 8, (n, operation))
                    self.assertLessEqual(owner._source_index.visits, 4, (n, operation))

                try:
                    for i in range(1, n):
                        target = s.Target(f"s-{i}", f"g-{i}")
                        address = f"10.20.{i // 256}.{i % 256}"
                        self.assertEqual(command("register", target, address), (200, "registered"), i)
                    owner._entries = AccessMap(owner._entries)
                    owner._source_index = AccessMap(owner._source_index)

                    with counted("register"):
                        self.assertEqual(command("register", f.A, "192.0.2.1"), (200, "registered"))
                    item = f.snapshot()
                    owner.prepare(f.A, item.revision, item.payload)
                    with counted("commit"):
                        self.assertEqual(owner.commit(f.A, item.revision), item.revision)
                    self.assertEqual(owner.lookup_source("192.0.2.1").snapshot, item)

                    extra = s.Target("extra", "generation-extra")
                    address = "192.0.2.100"
                    exhausted = (503, "subject_capacity_exhausted")
                    self.assertEqual(command("register", extra, address), exhausted)
                    self.assertIsNone(owner.lookup_source(address))

                    with counted("suspend"):
                        self.assertEqual(command("suspend", f.A), (200, "suspended"))
                    self.assertEqual(command("register", extra, address), exhausted)
                    self.assertIsNone(owner.lookup_source(address))
                    with counted("unload"):
                        self.assertEqual(command("unload", f.A), (200, "unloaded"))
                    self.assertEqual(command("register", extra, address), (200, "registered"))
                    self.assertEqual(owner.lookup_source(address).target, extra)
                finally:
                    owner.close()

    def test_teardown_selection_never_visits_unrelated_clients_and_reclaims_indexes(self):
        owner = f.make_owner()
        self.addCleanup(owner.close)
        owner.lifecycle("register", f.command(1, sourceAddresses=["10.20.0.0"]))
        owner.lifecycle("register", f.command(2, f.B, sourceAddresses=["10.20.0.1"]))
        runtime = SubjectAdmissionRuntime(owner)
        clients = []
        for i in range(4096):
            client = types.SimpleNamespace(peername=(f"10.20.{i // 256}.{i % 256}", 1))
            runtime.client_connected(client)
            clients.append(client)
        runtime._clients = AccessMap(runtime._clients)
        address = "10.20.0.0"
        self.assertEqual(runtime.live_members((address,)), 1)
        ticket = runtime.fence(addresses=(address,))
        self.assertEqual([member.client for member in ticket.members], clients[:1])
        self.assertLessEqual(runtime._clients.visits, 2)
        runtime.release(ticket)
        ticket = runtime.fence(targets=(f.A,), addresses=(address,))
        self.assertEqual([member.client for member in ticket.members], clients[:1])
        self.assertLessEqual(runtime._clients.visits, 2)
        runtime.release(ticket)
        for client in clients:
            runtime.client_disconnected(client)
        self.assertEqual(runtime._clients, {})
        self.assertEqual(runtime._by_source, {})
        self.assertEqual(runtime._by_target, {})


if __name__ == "__main__":
    unittest.main()
