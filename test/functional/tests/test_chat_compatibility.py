import time
from uuid import uuid4

import pytest
from requests.exceptions import Timeout as RequestTimeout

from clients.signals import SignalType
from steps import messenger
from utils.config import Config


# vut mode, peer mode. The peer mode applies to both the peer and the third backend.
CLIENT_MODES = [(False, False), (False, True), (True, False), (True, True)]


def _mode(is_light: bool) -> str:
    return "light" if is_light else "full"


def _peer_label(image: str) -> str:
    return image.split(":")[-1].removeprefix("statusgo-peer-") or "peer"


def _wait_for_community_discovery(member, community_id):
    # A nonblocking fetch returns the local snapshot if it exists, or starts a Store fetch.
    deadline = time.monotonic() + 60
    while (remaining := deadline - time.monotonic()) > 0:
        try:
            community = messenger.fetch_community(member, community_id, wait_for_response=False, try_database=True, timeout=min(5, remaining))
        except RequestTimeout:
            community = None
        if community and community.get("id") == community_id:
            return
        time.sleep(1)
    raise TimeoutError(f"Build under test did not discover community {community_id} through Store before joining")


def _wait_for_live_chat(sender, receiver, chat_id):
    # Each probe is a new message so a previously received signal cannot satisfy it.
    deadline = time.monotonic() + 45
    while (remaining := deadline - time.monotonic()) > 0:
        probe = f"subscription-probe-{uuid4()}"
        try:
            with receiver.expect_signal(SignalType.MESSAGES_NEW, pattern=probe, timeout=min(5, remaining)):
                sender.wakuext_service.send_chat_message(chat_id, probe)
            return
        except TimeoutError:
            continue
    raise TimeoutError(f"Build under test did not receive a live readiness probe for chat {chat_id} after joining")


def pytest_generate_tests(metafunc):
    """Expand each test into one case per peer backend, per waku mode pair.

    Peer backends are the released images the test runner resolved, plus the build
    under test itself ("self"). The image and the two modes are parametrized in a
    single call so that one id can name both sides of the pairing; separate
    parametrize calls would leave pytest to join their ids with a "-".
    """
    if "peer_image" not in metafunc.fixturenames:
        return

    peer_images = list(Config.peer_docker_images or [])
    if Config.docker_image and Config.docker_image not in peer_images:
        peer_images.append(Config.docker_image)

    cases = []
    for image in peer_images:
        peer = "self" if image == Config.docker_image else _peer_label(image)
        for vut_light, peer_light in CLIENT_MODES:
            case_id = f"self-{_mode(vut_light)}__{peer}-{_mode(peer_light)}"
            cases.append(pytest.param(image, vut_light, peer_light, id=case_id))

    metafunc.parametrize(("peer_image", "vut_light", "peer_light"), cases)


@pytest.mark.compatibility
class TestChatCompatibility:
    """Cross-version chat smoke: vut (build under test) talks to peer (a released backend).

    The peer set always includes the build under test itself (the "self" id), so the
    mode matrix below is exercised same-version as well as cross-version. Nothing else
    in the suite pairs a full node with a light one: the rpc tests parametrize a single
    waku_light_client value across both sides.

    Each test runs in a full/light waku mode matrix: vut runs in the first mode,
    peer and third run in the second.
    """

    @pytest.fixture()
    def vut(self, backend_new_profile, vut_light):
        return backend_new_profile("vut", waku_light_client=vut_light)

    @pytest.fixture()
    def peer(self, backend_new_profile, peer_image, peer_light):
        return backend_new_profile("peer", image=peer_image, waku_light_client=peer_light)

    @pytest.fixture()
    def third(self, backend_new_profile, peer_image, peer_light):
        return backend_new_profile("third", image=peer_image, waku_light_client=peer_light)

    def test_one_to_one_compatibility(self, vut, peer):
        messenger.make_contacts(vut, peer)
        messenger.one_to_one_message(1, sender=vut, receiver=peer)
        messenger.one_to_one_message(1, sender=peer, receiver=vut)

    def test_group_chat_compatibility(self, vut, peer, third):
        messenger.make_contacts(vut, peer)
        messenger.make_contacts(vut, third)

        group_id = messenger.join_private_group(admin=vut, member=peer)
        messenger.private_group_message(2, group_id, sender=vut, receiver=peer)

        messenger.add_group_member(vut, group_id, third, observers=[peer, third])
        messenger.private_group_message(2, group_id, sender=vut, receiver=third)

        messenger.remove_group_member(vut, group_id, third, observers=[peer])
        messenger.private_group_message(2, group_id, sender=peer, receiver=vut)

        messenger.leave_group(peer, group_id, observers=[vut])

    def test_group_chat_delivery_acknowledgements(self, vut, peer):
        messenger.make_contacts(vut, peer)
        group_id = messenger.join_private_group(admin=vut, member=peer)

        # Exchange traffic first so each sender knows the recipient's bundle.
        messenger.private_group_message(1, group_id, sender=vut, receiver=peer)
        messenger.private_group_message(1, group_id, sender=peer, receiver=vut)

        for sender, receiver in ((vut, peer), (peer, vut)):
            text = f"private-group-ack-{uuid4()}"
            with receiver.expect_signal(SignalType.MESSAGES_NEW, pattern=text, timeout=60):
                response = sender.wakuext_service.send_group_chat_message(group_id, text)
                message_id = next(message["id"] for message in response["messages"] if message.get("text") == text)

            # The receiver can ACK before the message signal has been checked.
            with sender.expect_signal(SignalType.MESSAGE_DELIVERED, pattern=message_id, start="beginning", timeout=60):
                pass
            messenger.assert_outgoing_status(sender, message_id, "delivered")

    def test_community_compatibility(self, vut, peer, third):
        community_id = messenger.create_community(vut)

        # Exercise the spectated-then-joined path as a control alongside the
        # fresh-join regression.
        messenger.spectate_and_fetch_community(peer, community_id)
        chat_id = messenger.join_community(member=peer, admin=vut, community_id=community_id)
        messenger.community_messages(chat_id, 2, sender=vut, receiver=peer)

        messenger.spectate_and_fetch_community(third, community_id)
        messenger.join_community(member=third, admin=vut, community_id=community_id)
        messenger.community_messages(chat_id, 2, sender=vut, receiver=third)

        messenger.ban_community_member(vut, community_id, third)
        messenger.community_messages(chat_id, 2, sender=peer, receiver=vut)

        messenger.leave_the_community(peer, community_id)

    def test_fresh_community_join_receives_live_updates(self, vut, peer):
        # The Store request manager test controls the fetch/spectate overlap.
        # Here the current build joins without the pre-spectate workaround.
        community_id = messenger.create_community(peer)
        _wait_for_community_discovery(vut, community_id)
        chat_id = messenger.join_community(member=vut, admin=peer, community_id=community_id, prejoin_warmup=False)
        _wait_for_live_chat(peer, vut, chat_id)
        messenger.community_messages(chat_id, 1, sender=peer, receiver=vut)

        channel_name = f"joined_{uuid4()}"
        response = peer.wakuext_service.create_community_chat(
            community_id,
            {
                "identity": {
                    "display_name": channel_name,
                    "emoji": "😀",
                    "color": "#1f2c75",
                    "description": channel_name,
                },
                "viewersCanPostReactions": False,
                "hideIfPermissionsNotMet": False,
                "permissions": {"access": 1},
            },
        )
        new_chat_id = response["chats"][0]["id"]
        new_chat_local_id = new_chat_id.removeprefix(community_id)

        chats = {}
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            community = next(
                (c for c in messenger.communities_list(vut.wakuext_service.communities()) if c.get("id") == community_id),
                None,
            )
            chats = (community or {}).get("chats") or {}
            if new_chat_local_id in chats or any(chat.get("id") in {new_chat_id, new_chat_local_id} for chat in chats.values()):
                break
            time.sleep(1)
        else:
            raise AssertionError(
                f"Build under test did not receive new channel {new_chat_id} in community {community_id}; "
                f"received channel ids: {[chat.get('id', key) for key, chat in chats.items()]}"
            )
