import asyncio
import copy
import time

import pytest

from clients.services.wakuext import ActivityCenterNotificationType
from clients.signals import SignalType
from resources.constants import user_mnemonic_12
from steps import async_messenger


def _installation_ids(backend):
    return {item.get("id") for item in backend.wakuext_service.get_our_installations() if item.get("id")}


def _own_installation_id(backend):
    installations = backend.wakuext_service.get_our_installations() or []
    enabled = [item.get("id") for item in installations if item.get("id") and item.get("enabled")]
    ids = enabled or [item.get("id") for item in installations if item.get("id")]
    assert ids, f"backend has no installation id: {installations}"
    return ids[0]


def _installation_notifications(backend, installation_id):
    notifications = backend.wakuext_service.get_activity_center_notifications(
        activity_types=[ActivityCenterNotificationType.NOTIFICATION_TYPE_NEW_INSTALLATION_RECEIVED]
    )
    items = (notifications or {}).get("notifications") or []
    return [item for item in items if item.get("installationId") == installation_id and not item.get("deleted")]


async def _restore_second_device(primary, secondary):
    mnemonic = primary.backend.settings_service.get_settings().get("mnemonic") or primary.backend.mnemonic
    assert mnemonic, "primary profile mnemonic is missing"
    user = copy.deepcopy(user_mnemonic_12)
    user.passphrase = mnemonic
    user.password = primary.backend.password

    await asyncio.to_thread(secondary.backend.restore_account_and_login, user=user)
    await secondary.wait_for_login(timeout=120.0)
    await asyncio.to_thread(secondary.backend.wakuext_service.start_messenger)
    await asyncio.to_thread(secondary.backend.wallet_service.start_wallet)
    await asyncio.to_thread(secondary.backend.wait_for_online, timeout=60)


@pytest.mark.rpc
@pytest.mark.asyncio
class TestPairingRetry:
    async def test_pair_request_reaches_peer_that_comes_online_later(self, async_backend_new_profile, async_backend_factory):
        bob, bob_second_device = await asyncio.gather(
            async_backend_new_profile("bob"),
            async_backend_factory("bob_second_device"),
        )
        bob_second_device.backend.init_status_backend()
        await asyncio.to_thread(bob.backend.wait_for_online, timeout=60)

        bob_id = _own_installation_id(bob)
        await _restore_second_device(bob, bob_second_device)

        second_ids = _installation_ids(bob_second_device)
        peer_ids = second_ids - {bob_id}
        assert peer_ids, f"restored installation missing: bob={bob_id} second={second_ids}"
        peer_id = next(iter(peer_ids))
        assert not _installation_notifications(bob, peer_id), "pairing notification was already present before the pair request"

        bob.backend.container_pause()
        try:
            bob_second_device.wakuext_service.enable_installation_and_pair(bob_id)
            await asyncio.sleep(5)
        finally:
            bob.backend.container_unpause()
        await asyncio.to_thread(bob.backend.wait_for_online, timeout=60)

        deadline = time.time() + 90
        received = []
        while time.time() < deadline:
            received = _installation_notifications(bob, peer_id)
            if received:
                break
            await asyncio.sleep(1)
        assert received, "pairing request did not reach the original device after it came back online"

        bob.wakuext_service.enable_installation_and_sync(peer_id)

        alice = await async_backend_new_profile("alice")
        await async_messenger.make_contacts(alice, bob)
        text = "pairing-retry-sync"
        bob.wakuext_service.send_one_to_one_message(alice.public_key, text)
        await bob_second_device.wait_for_signal(SignalType.MESSAGES_NEW, pattern=text, timeout=90)
