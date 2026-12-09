"""Periodic community SDS sync confirms delivery once, including after a hash fetch."""

import time
from uuid import uuid4

import pytest

from clients.api import ApiResponseError
from clients.logos_delivery import LogosDeliveryClient
from clients.signals import SignalType
from steps import messenger

SDS_TIMEOUT = 60
RECOVERY_TIMEOUT = 90
HOLD_SEC = 3

SDS_ENV = {
    "STATUS_DISABLE_AUTO_HISTORIC_MESSAGES": "1",
    "STATUS_SDS_TEST_HOOKS": "1",
}


def _backend(factory, name, **extra):
    return factory(name, extra_env={**SDS_ENV, **extra})


def _send(node, chat_id, text):
    return messenger.get_message_id(node.wakuext_service.send_chat_message(chat_id, text))


def _wait(node, signal, message_id):
    with node.expect_signal(signal, pattern=message_id, timeout=SDS_TIMEOUT, start="beginning"):
        pass


def _delivered_count(node, message_id):
    count = 0
    for signal in node.received_signals[SignalType.MESSAGE_DELIVERED]:
        event = signal.get("event") or {}
        if isinstance(event, dict) and event.get("messageID") == message_id:
            count += 1
    return count


def _chat_ids(node, chat_id):
    page = node.wakuext_service.chat_messages(chat_id, limit=100)
    return [message.get("id") for message in page.get("messages") or []]


def _norm_hash(value):
    value = str(value or "").lower()
    return value[2:] if value.startswith("0x") else value


def _store_hashes(store, content_topics):
    return [_norm_hash(item.get("messageHash")) for item in store.get_messages(content_topics=content_topics) if item.get("messageHash")]


def _dependency_hashes(state):
    return [_norm_hash(raw) for dep in state.get("missingDependencies") or [] for raw in dep.get("envelopeHashes") or [] if raw]


def _covers(deps, wanted):
    return all(any(item in dep or dep in item for dep in deps) for item in wanted)


def _hold(predicate, description):
    deadline = time.monotonic() + HOLD_SEC
    while time.monotonic() < deadline:
        assert predicate(), description
        time.sleep(0.2)


def _poll(timeout, read):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        ok, last = read()
        if ok:
            return last
        time.sleep(0.5)
    raise AssertionError(last)


def _tick(node, community_id) -> dict:
    deadline = time.monotonic() + SDS_TIMEOUT
    last = None
    while time.monotonic() < deadline:
        try:
            ticks = node.wakuext_service.tick_community_sds_sync() or []
        except ApiResponseError as exc:
            last = str(exc)
            if "produced no sync" not in last:
                raise
            time.sleep(0.5)
            continue
        for item in ticks:
            if isinstance(item, dict) and item.get("communityId") == community_id:
                return item
        last = ticks
        time.sleep(0.5)
    raise AssertionError(f"SDS tick produced no sync for {community_id}: {last}")


def _open(factory, **bob_env):
    alice = _backend(factory, "alice")
    bob = _backend(factory, "bob", **bob_env)
    community_id = messenger.create_community(alice)
    chat_id = messenger.join_community(member=bob, admin=alice, community_id=community_id)
    return alice, bob, community_id, chat_id


def _new_store_hashes(store, topics, before, count):
    def read():
        fresh = [item for item in _store_hashes(store, topics) if item not in before]
        return len(fresh) >= count, fresh

    return _poll(SDS_TIMEOUT, read)


def _gap_unrecovered(alice, bob, chat_id, m2, m3, m4):
    ids = _chat_ids(bob, chat_id)
    state = bob.wakuext_service.sds_test_state()
    return (
        m2 not in ids
        and m3 not in ids
        and ids.count(m4) == 1
        and state["hashFetchCount"] == 0
        and state["historicSyncEnqueues"] == 0
        and _delivered_count(alice, m2) == 0
        and _delivered_count(alice, m3) == 0
    )


def _prepare_gap(alice, bob, chat_id, store):
    _wait(bob, SignalType.MESSAGES_NEW, _send(alice, chat_id, f"baseline-{uuid4()}"))
    topics = bob.wakuext_service.set_relay_drop_content_topics([chat_id])
    assert topics, "chat has no content topic to drop"
    before = set(_store_hashes(store, topics))
    m2 = _send(alice, chat_id, f"m2-{uuid4()}")
    m3 = _send(alice, chat_id, f"m3-{uuid4()}")
    _wait(alice, SignalType.ENVELOPE_SENT, m2)
    _wait(alice, SignalType.ENVELOPE_SENT, m3)
    gap = _new_store_hashes(store, topics, before, 2)
    _hold(
        lambda: m2 not in _chat_ids(bob, chat_id) and m3 not in _chat_ids(bob, chat_id),
        "Bob received the dropped envelopes over relay",
    )
    bob.wakuext_service.set_relay_drop_content_topics([])
    return m2, m3, gap


@pytest.mark.rpc
@pytest.mark.wakuext
@pytest.mark.sds
class TestCommunitySDSPeriodic:
    def test_periodic_sync_confirms_delivery_once(self, backend_new_profile):
        alice, bob, community_id, chat_id = _open(backend_new_profile)
        message_id = _send(alice, chat_id, f"m1-{uuid4()}")
        _wait(bob, SignalType.MESSAGES_NEW, message_id)
        _wait(alice, SignalType.ENVELOPE_SENT, message_id)
        messenger.assert_outgoing_status(alice, message_id, "sent")
        before_ids = _chat_ids(alice, chat_id)

        _hold(
            lambda: _delivered_count(alice, message_id) == 0,
            "periodic sync published a delivery before the tick",
        )

        tick = _tick(bob, community_id)
        assert tick["contentTopic"] == f"{community_id}-sds-sync-v1"
        assert _chat_ids(alice, chat_id) == before_ids
        assert _chat_ids(bob, chat_id) == before_ids

        _wait(alice, SignalType.MESSAGE_DELIVERED, message_id)
        assert _delivered_count(alice, message_id) == 1
        messenger.assert_outgoing_status(alice, message_id, "delivered")

        replayed = bob.wakuext_service.replay_last_community_sds_sync()
        assert replayed[0]["payloadHash"] == tick["payloadHash"]
        _hold(
            lambda: _delivered_count(alice, message_id) == 1,
            "replay duplicated delivery",
        )

    def test_live_message_recovers_missing_history(self, backend_new_profile):
        alice, bob, community_id, chat_id = _open(backend_new_profile)
        m2, m3, gap = _prepare_gap(alice, bob, chat_id, LogosDeliveryClient())
        m4 = _send(alice, chat_id, f"m4-{uuid4()}")
        _wait(bob, SignalType.MESSAGES_NEW, m4)
        ids = (m2, m3, m4)

        def read():
            state = bob.wakuext_service.sds_test_state()
            chat_ids = _chat_ids(bob, chat_id)
            recovered = all(chat_ids.count(message_id) == 1 for message_id in ids)
            quiet = all(_delivered_count(alice, message_id) == 0 for message_id in ids)
            ok = (
                recovered
                and quiet
                and _covers(_dependency_hashes(state), gap)
                and state["hashFetchCount"] >= 1
                and state["historicSyncEnqueues"] == 0
            )
            return ok, {"state": state, "ids": chat_ids}

        _poll(RECOVERY_TIMEOUT, read)
        _tick(bob, community_id)
        for message_id in ids:
            _wait(alice, SignalType.MESSAGE_DELIVERED, message_id)
            assert _delivered_count(alice, message_id) == 1

    def test_missing_history_stays_missing_without_hash_fetch(self, backend_new_profile):
        alice, bob, _, chat_id = _open(backend_new_profile, STATUS_DISABLE_SDS_HASH_FETCH="1")
        m2, m3, gap = _prepare_gap(alice, bob, chat_id, LogosDeliveryClient())
        m4 = _send(alice, chat_id, f"m4-{uuid4()}")
        _wait(bob, SignalType.MESSAGES_NEW, m4)

        def read():
            state = bob.wakuext_service.sds_test_state()
            return (
                _covers(_dependency_hashes(state), gap) and state["hashFetchCount"] == 0,
                state,
            )

        _poll(SDS_TIMEOUT, read)
        _hold(
            lambda: _gap_unrecovered(alice, bob, chat_id, m2, m3, m4),
            "hash fetch was disabled but the gap was recovered",
        )
