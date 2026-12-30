"""Privacy Mode must keep Waku peers and 1:1 delivery (status-app#23897)."""

from uuid import uuid4

import pytest

from clients.signals import SignalType
from steps import messenger
from waku_params import parametrize_waku_light_client

PEER_WAIT_TIMEOUT = 60
THIRDPARTY_SETTING = "thirdparty_services_enabled"


def _relogin(backend):
    key_uid = backend.key_uid
    password = backend.password
    backend.logout()
    backend.login(key_uid, password)
    backend.wait_for_login()
    backend.wakuext_service.start_messenger()


def _assert_online_with_peers(backend):
    backend.wait_for_online(timeout=PEER_WAIT_TIMEOUT)
    peers = backend.wakuext_service.peers()
    assert len(peers) >= 1, f"expected at least one Waku peer, got {peers!r}"


@pytest.mark.rpc
@parametrize_waku_light_client
class TestPrivacyModePeers:
    def test_peers_after_disabling_thirdparty_services_and_relogin(self, backend_new_profile, waku_light_client):
        backend = backend_new_profile("privacy-toggle", waku_light_client=waku_light_client)
        _assert_online_with_peers(backend)

        backend.settings_service.save_setting(THIRDPARTY_SETTING, False)
        assert backend.settings_service.thirdparty_services_enabled() is False

        _relogin(backend)

        assert backend.settings_service.thirdparty_services_enabled() is False
        _assert_online_with_peers(backend)

    def test_peers_when_profile_created_with_thirdparty_services_off(self, backend_new_profile, waku_light_client):
        backend = backend_new_profile(
            "privacy-create",
            waku_light_client=waku_light_client,
            thirdparty_services_enabled=False,
        )
        assert backend.settings_service.thirdparty_services_enabled() is False
        _assert_online_with_peers(backend)

    def test_one_to_one_message_with_thirdparty_services_off(self, backend_new_profile, waku_light_client):
        sender = backend_new_profile(
            "privacy-sender",
            waku_light_client=waku_light_client,
            thirdparty_services_enabled=False,
        )
        receiver = backend_new_profile(
            "privacy-receiver",
            waku_light_client=waku_light_client,
            thirdparty_services_enabled=False,
        )
        _assert_online_with_peers(sender)
        _assert_online_with_peers(receiver)

        messenger.make_contacts(sender, receiver)
        message_text = f"privacy_1to1_{uuid4()}"
        with receiver.expect_signal(SignalType.MESSAGES_NEW, pattern=message_text, timeout=60):
            sender.wakuext_service.send_one_to_one_message(receiver.public_key, message_text)

    def test_peers_after_leaving_privacy_mode(self, backend_new_profile, waku_light_client):
        backend = backend_new_profile(
            "privacy-leave",
            waku_light_client=waku_light_client,
            thirdparty_services_enabled=False,
        )
        assert backend.settings_service.thirdparty_services_enabled() is False
        _assert_online_with_peers(backend)

        backend.settings_service.save_setting(THIRDPARTY_SETTING, True)
        _relogin(backend)

        assert backend.settings_service.thirdparty_services_enabled() is True
        _assert_online_with_peers(backend)
