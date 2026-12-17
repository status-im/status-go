import json
import time
import uuid

import pytest

from clients.gorush_stub import GorushStub
from clients.push_notification_server import PushNotificationServer
from clients.services.wakuext import PushNotificationRegistrationTokenType
from steps import messenger
from utils import keys

APN_TOPIC = "im.status.ethereum"
DEFAULT_PUSH_MESSAGE = "New message in Messenger"
CONTACT_REQUEST_PUSH_MESSAGE = "Someone sent you a contact request"

# The default server of /static/configs/pushfleetconfig.json, and a server that replaces it.
OLD_SERVER_PUBLIC_KEY = (
    "04b67a6ce39b7515b0f531e24afc849290bf6f98de2197c876363bc15ad92a21213fe5c7e0ac25c37920f5a23d92ca268af34ecc8b7c2a0357ea9a10fcd835a44d"
)
NEW_SERVER_IDENTITY = "6c560f3a38395a25b72dd44c05c323dfd1effdebb4dfacd860d49a935c1e8f97"
NEW_SERVER_PUBLIC_KEY = (
    "046e90d8a61677ce8931db161f3068225be28da815b6a5a25ec6c6d0edf4d56b8617148966d3871ba8e59c8d0c9db7f375d516f28524adefe5d233b80fa16cf682"
)


@pytest.fixture
def gorush_stub():
    """
    Fixture that provides a GorushStub instance

    The instance is automatically closed after the test
    """
    gorush = GorushStub(address="0.0.0.0", port=0)  # Use port 0 to get a random available port
    yield gorush
    gorush.close()


@pytest.fixture
def push_notification_server(gorush_stub):
    """
    Fixture that provides a PushNotificationServer connected to a GorushStub

    The PushNotificationServer is automatically stopped after the test
    """
    server = PushNotificationServer(gorush_port=gorush_stub.server.server_port)
    yield server, gorush_stub
    server.shutdown()


def wait_for_registered_servers(backend, expected_keys, timeout=90):
    """Waits until the backend's push notification servers are exactly expected_keys, all registered."""
    expected = {key.lower().removeprefix("0x") for key in expected_keys}
    servers = []
    deadline = time.time() + timeout
    while time.time() < deadline:
        servers = backend.wakuext_service.rpc_request("getPushNotificationsServers") or []
        keys = {server["publicKey"].lower().removeprefix("0x") for server in servers}
        if keys == expected and all(server.get("registered") for server in servers):
            return
        time.sleep(2)
    raise AssertionError(f"Expected registered servers {sorted(expected)}, got {servers}")


def expect_push_notification(gorush, sender, receiver, expected_message=DEFAULT_PUSH_MESSAGE):
    requests = gorush.wait_for_requests()
    assert len(requests) == 1, "Expected 1 push notification to be received"

    push = requests[0]
    assert len(push["tokens"]) == 1 and push["tokens"][0] == receiver.device_id, "Expected only Bob device_id in push notification tokens"
    assert push["platform"] == receiver.device_platform.value
    assert push["message"] == expected_message
    assert push["data"]["publicKey"] == keys.shake256(bytes.fromhex(receiver.compressed_public_key()[2:]))
    assert push["data"]["chatId"] == keys.shake256(sender.public_key.encode("utf-8"))


@pytest.mark.rpc
class TestPushNotificationServer:

    @pytest.fixture()
    def sender(self, backend_new_profile):
        """Backend for Alice (push notification sender/receiver)."""
        return backend_new_profile("alice")

    @pytest.fixture()
    def receiver(self, backend_new_profile):
        """Backend for Bob (push notification sender/receiver)."""
        return backend_new_profile("bob")

    def test_push_notification_delivery(self, push_notification_server, sender, receiver):
        server, gorush = push_notification_server

        # Register devices
        sender.device_platform = PushNotificationRegistrationTokenType.APN_TOKEN
        sender.wakuext_service.register_for_push_notifications(sender.device_id, APN_TOPIC, sender.device_platform)

        receiver.device_platform = PushNotificationRegistrationTokenType.FIREBASE_TOKEN
        receiver.wakuext_service.register_for_push_notifications(receiver.device_id, APN_TOPIC, receiver.device_platform)

        # There is currently no way to reliably check if the devices have been registered, so we just wait a few seconds
        time.sleep(10)

        # Make contacts, this should force delivery of a push notification
        messenger.make_contacts(sender, receiver)
        expect_push_notification(gorush, sender, receiver, CONTACT_REQUEST_PUSH_MESSAGE)

        # Send a message from Alice to Bob
        sender.wakuext_service.send_one_to_one_message(receiver.public_key, f"Message {uuid.uuid4()}")
        expect_push_notification(gorush, sender, receiver)

        # Send a message from Bob to Alice
        receiver.wakuext_service.send_one_to_one_message(sender.public_key, f"Message {uuid.uuid4()}")
        expect_push_notification(gorush, receiver, sender)

    def test_update_moves_to_new_default_servers(self, push_notification_server, sender, receiver, tmp_path):
        old_server, gorush = push_notification_server
        new_server = PushNotificationServer(gorush_port=gorush.server.server_port, identity=NEW_SERVER_IDENTITY)
        try:
            receiver.device_platform = PushNotificationRegistrationTokenType.FIREBASE_TOKEN
            receiver.wakuext_service.register_for_push_notifications(receiver.device_id, APN_TOPIC, receiver.device_platform)
            wait_for_registered_servers(receiver, [OLD_SERVER_PUBLIC_KEY])

            # The update: the app now ships only the new server.
            push_fleet = tmp_path / "pushfleetconfig-update.json"
            push_fleet.write_text(json.dumps([NEW_SERVER_PUBLIC_KEY]))
            receiver.import_data(str(push_fleet), receiver.data_dir)
            push_fleet_in_container = f"{receiver.data_dir}/{push_fleet.name}"

            key_uid, password = receiver.key_uid, receiver.password
            receiver.logout()
            receiver.init_status_backend(push_fleets_config=push_fleet_in_container)
            receiver.login(key_uid, password)
            receiver.wait_for_login()
            receiver.wakuext_service.start_messenger()

            # The app registers again on every login.
            receiver.wakuext_service.register_for_push_notifications(receiver.device_id, APN_TOPIC, receiver.device_platform)
            wait_for_registered_servers(receiver, [NEW_SERVER_PUBLIC_KEY])
            assert "unregistering client" in old_server.logs(), "Expected the old server to get an unregister message"

            # With the old server gone, notifications still arrive through the new one.
            old_server.shutdown()
            messenger.make_contacts(sender, receiver)
            expect_push_notification(gorush, sender, receiver, CONTACT_REQUEST_PUSH_MESSAGE)
        finally:
            new_server.shutdown()
