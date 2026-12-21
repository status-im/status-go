"""A profile can keep a one-to-one chat with itself through the wakuext RPC."""

import asyncio
import os
import tempfile
import time
from urllib.parse import parse_qs, urlparse
from uuid import uuid4

import pytest
import requests

from clients.api import ApiResponseError
from clients.signals import SignalType
from resources.enums import MessageContentType
from steps import async_messenger, messenger, multidevice


def _is_text(text):
    return lambda message: message.get("text") == text


def _is_text_in_chat(text, chat_id):
    return lambda message: message.get("text") == text and message.get("localChatId") == chat_id


async def _wait_for_message(device, message_id, expectation, is_expected, *, timeout=120):
    """Poll *device* for the message until ``is_expected(message)`` holds; the failure says what was awaited and what was last seen."""
    deadline = time.monotonic() + timeout
    last_seen = "no lookup answered yet"
    while time.monotonic() < deadline:
        try:
            message = device.wakuext_service.message_by_message_id(message_id)
        except ApiResponseError as error:
            last_seen = f"message not found yet ({error})"
        else:
            last_seen = {key: message.get(key) for key in ("text", "localChatId", "outgoingStatus", "seen", "deleted")}
            if is_expected(message):
                return message
        await asyncio.sleep(1)
    raise AssertionError(f"Device {device.backend.name!r} never showed message {message_id} as: {expectation}. Last seen: {last_seen}")


async def _poll(read, accept, what, *, timeout=120):
    """Call *read* until *accept* holds for its value and return that value; the failure names the last value."""
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        last = read()
        if accept(last):
            return last
        await asyncio.sleep(1)
    raise AssertionError(f"{what} (last seen: {last!r})")


async def _hold(read, expected, what, *, seconds=20):
    """Fail if *read* gives anything but *expected* during *seconds*."""
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        value = read()
        assert value == expected, f"{what} (seen: {value!r})"
        await asyncio.sleep(1)


def _outgoing_status(device, message_id):
    return device.wakuext_service.message_by_message_id(message_id).get("outgoingStatus")


def _unread_counters(device, chat_id):
    """(unread messages, unread mentions) of one chat as *device* reports them."""
    chat = device.wakuext_service.chat(chat_id) or {}
    return chat.get("unviewedMessagesCount"), chat.get("unviewedMentionsCount")


def _has_identity_images(signal):
    return bool((signal.event or {}).get("identityImages"))


def _get_over_media_server(backend, url):
    with tempfile.NamedTemporaryFile(mode="w", suffix=".crt", delete=False) as cert_file:
        cert_file.write(backend.image_server_tls_cert())
        cert_path = cert_file.name
    try:
        return requests.get(url, timeout=10, verify=cert_path)
    finally:
        os.unlink(cert_path)


def _open_self_chat(node):
    created = node.wakuext_service.create_one_to_one_chat(node.public_key, "")
    assert any(chat.get("id") == node.public_key for chat in (created or {}).get("chats") or []), f"Self chat was not created: {created}"


def _send_note(node, text):
    response = node.wakuext_service.send_chat_message(node.public_key, text)
    return messenger.get_message_by_content_type(response, content_type=MessageContentType.TEXT_PLAIN.value)[0]


async def _add_paired_device(primary, bare_device_factory, name):
    """Pair a new device of the same profile with *primary*, log it in and wait until it has peers."""
    device = await bare_device_factory(name)
    device.backend.init_status_backend()
    await multidevice.pair_second_device(primary, device)
    await multidevice.login_paired_device(device, primary.backend.key_uid, primary.backend.password)
    assert device.backend.public_key == primary.public_key, f"Device {name} logged in as another profile: {device.backend.public_key}"
    await asyncio.to_thread(device.backend.wait_for_online, timeout=60)
    return device


async def _paired_devices(new_profile, bare_device_factory):
    primary = await new_profile("primary")
    secondary = await _add_paired_device(primary, bare_device_factory, "secondary")
    return primary, secondary


@pytest.mark.rpc
@pytest.mark.asyncio
@pytest.mark.spec("SC-SELF-16")
async def test_self_chat_message_is_stored(async_backend_new_profile):
    backend = await async_backend_new_profile("self-chat")

    created = backend.wakuext_service.create_one_to_one_chat(backend.public_key, "")
    chats = (created or {}).get("chats") or []
    assert any(chat.get("id") == backend.public_key for chat in chats), created

    text = f"note_{uuid4()}"
    sent = backend.wakuext_service.send_chat_message(backend.public_key, text)
    sent_messages = [message for message in (sent or {}).get("messages") or [] if message.get("text") == text]
    assert len(sent_messages) == 1
    message_id = sent_messages[0].get("id")
    assert message_id

    saved = backend.wakuext_service.chat_messages(backend.public_key).get("messages") or []
    match = next((message for message in saved if message.get("id") == message_id), None)
    assert match is not None
    assert match.get("text") == text
    # With no paired device there is nobody to acknowledge the note, so it shows Sent.
    messenger.assert_outgoing_status(backend, message_id, "sent")


@pytest.mark.rpc
@pytest.mark.asyncio
class TestSelfChatPairedDevices:
    """Notes to yourself, and the profile picture, on a profile paired with other devices."""

    @pytest.mark.spec("SC-SELF-07")
    async def test_self_message_and_edit_sync_to_paired_device(self, async_backend_new_profile, async_backend_factory):
        primary, secondary = await _paired_devices(async_backend_new_profile, async_backend_factory)
        _open_self_chat(primary)
        text = f"self_note_{uuid4()}"
        edited_text = f"edited_note_{uuid4()}"

        sent = _send_note(primary, text)
        await _wait_for_message(secondary, sent["id"], f"showing the original text {text!r}", _is_text(text))

        primary.wakuext_service.edit_message(sent["id"], edited_text)

        await _wait_for_message(secondary, sent["id"], f"showing the edited text {edited_text!r}", _is_text(edited_text))

    @pytest.mark.spec("SC-SELF-20")
    async def test_deleting_self_message_deletes_it_on_paired_device(self, async_backend_new_profile, async_backend_factory):
        primary, secondary = await _paired_devices(async_backend_new_profile, async_backend_factory)
        _open_self_chat(primary)
        text = f"self_note_{uuid4()}"
        sent = _send_note(primary, text)
        await _wait_for_message(secondary, sent["id"], f"saved with text {text!r} before the delete", _is_text(text))

        primary.wakuext_service.delete_message_and_send(sent["id"])

        await _wait_for_message(secondary, sent["id"], "marked as deleted", lambda message: message.get("deleted") is True)

    @pytest.mark.spec("SC-SELF-18")
    async def test_paired_device_saves_self_message_as_delivered_and_seen(self, async_backend_new_profile, async_backend_factory):
        primary, secondary = await _paired_devices(async_backend_new_profile, async_backend_factory)
        _open_self_chat(primary)
        text = f"self_note_{uuid4()}"

        sent = _send_note(primary, text)

        paired_copy = await _wait_for_message(secondary, sent["id"], f"saved with text {text!r}, ready to read its status", _is_text(text))
        assert paired_copy.get("outgoingStatus") == "delivered", f"The paired device saved the note as {paired_copy.get('outgoingStatus')!r}"
        assert paired_copy.get("seen") is True, f"The paired device saved the note as unseen: seen={paired_copy.get('seen')!r}"

    @pytest.mark.spec("SC-SELF-19")
    async def test_self_messages_have_distinct_ids_and_keep_them_on_paired_device(self, async_backend_new_profile, async_backend_factory):
        primary, secondary = await _paired_devices(async_backend_new_profile, async_backend_factory)
        _open_self_chat(primary)
        # The same text twice: the message ID hashes the payload, so only the clock tells these two apart.
        text = f"note_{uuid4()}"

        first = _send_note(primary, text)
        second = _send_note(primary, text)

        assert first["id"] != second["id"], f"Two notes got the same message ID {first['id']}"
        for note in (first, second):
            await _wait_for_message(secondary, note["id"], f"saved under the sender's ID with text {text!r}", _is_text(text))

    @pytest.mark.spec("SC-SELF-21")
    async def test_profile_picture_change_reaches_paired_device_with_local_url(self, async_backend_new_profile, async_backend_factory):
        primary, secondary = await _paired_devices(async_backend_new_profile, async_backend_factory)
        signals_before_first_picture = secondary.router.seq
        image_path = messenger.import_test_image(primary.backend)

        # A first picture, so that the paired device holds a picture the change has to replace.
        stored_first = primary.backend.multiaccounts_service.store_identity_image(primary.backend.key_uid, image_path, 0, 0, 200, 200)
        assert stored_first, "The first profile picture stored no pictures on the changing device"
        first_bytes = {}
        for first_image in stored_first:
            first_response = _get_over_media_server(primary.backend, first_image["localUrl"])
            assert (
                first_response.status_code == 200 and first_response.content
            ), f"The changing device served no first picture {first_image['type']!r}: {first_response.status_code}"
            first_bytes[first_image["type"]] = first_response.content
        await secondary.router.wait_for(SignalType.MESSAGES_NEW, predicate=_has_identity_images, after_seq=signals_before_first_picture, timeout=120)

        # The change: another part of the same image becomes the profile picture.
        signals_before_change = secondary.router.seq
        stored = primary.backend.multiaccounts_service.store_identity_image(primary.backend.key_uid, image_path, 0, 100, 100, 200)
        assert stored, "The profile picture change stored no pictures on the changing device"

        received = await secondary.router.wait_for(
            SignalType.MESSAGES_NEW, predicate=_has_identity_images, after_seq=signals_before_change, timeout=120
        )
        received_images = received.event["identityImages"]
        # The JSON of an identity image names the picture "type" and does not carry its bytes,
        # so the bytes are compared through each device's own media server.
        received_by_type = {image.get("type"): image for image in received_images}
        for sent_image in stored:
            picture = sent_image["type"]
            received = received_by_type.get(picture)
            assert received is not None, f"Picture {picture!r} did not arrive; arrived: {sorted(str(name) for name in received_by_type)}"
            assert (
                received.get("clock") == sent_image["clock"]
            ), f"Picture {picture!r} arrived with clock {received.get('clock')!r}, the changing device stored clock {sent_image['clock']!r}"
            sent_response = _get_over_media_server(primary.backend, sent_image["localUrl"])
            assert (
                sent_response.status_code == 200 and sent_response.content
            ), f"The changing device served no picture {picture!r}: {sent_response.status_code}"
            assert sent_response.content != first_bytes[picture], f"The change left the changing device's picture {picture!r} as it was"
            local_url = received.get("localUrl", "")
            url = urlparse(local_url)
            expected_query = {"keyUid": [primary.backend.key_uid], "imageName": [picture], "clock": [str(sent_image["clock"])]}
            assert (url.path, parse_qs(url.query)) == ("/accountImages", expected_query), f"Wrong local URL {local_url!r}"
            image_response = _get_over_media_server(secondary.backend, local_url)
            assert image_response.status_code == 200 and image_response.content, f"The local URL answered {image_response.status_code}, no picture"
            assert image_response.content == sent_response.content, f"Picture {picture!r} arrived with a different image than the one stored"

    @pytest.mark.spec("SC-SELF-10")
    async def test_self_message_makes_no_unread_count_or_activity_center_entry_on_paired_device(
        self, async_backend_new_profile, async_backend_factory
    ):
        (primary, secondary), other = await asyncio.gather(
            _paired_devices(async_backend_new_profile, async_backend_factory),
            async_backend_new_profile("other_user"),
        )
        _open_self_chat(primary)
        me = primary.public_key
        text = f"self_note_{uuid4()}"

        sent = _send_note(primary, text)
        await _wait_for_message(secondary, sent["id"], f"in the self chat with text {text!r}", _is_text_in_chat(text, me))

        # Control: the same lookup finds a notification that must exist, the other user's contact request.
        request_id = await async_messenger.send_contact_request_and_wait(other, secondary)
        notifications = await _poll(
            lambda: secondary.wakuext_service.get_activity_center_notifications().get("notifications") or [],
            lambda found: any(n.get("id") == request_id for n in found),
            "The paired device has no notification for the other user's contact request",
        )
        about_self_chat = [n for n in notifications if n.get("chatId") == me or (n.get("message") or {}).get("id") == sent["id"]]
        assert about_self_chat == [], f"The paired device has Activity Center entries for the self chat: {about_self_chat}"

        # Control: the same lookup reports unread counters above zero for the other user's chat.
        await _poll(
            lambda: _unread_counters(secondary, other.public_key),
            lambda counters: all(isinstance(count, int) and count > 0 for count in counters),
            "The paired device counts nothing unread in the other user's chat",
        )
        unviewed = _unread_counters(secondary, me)
        assert unviewed == (0, 0), f"The paired device counts {unviewed} unread messages and mentions in the self chat"

    @pytest.mark.spec("SC-SELF-17")
    async def test_self_message_shows_delivered_only_once_a_paired_device_can_acknowledge(self, async_backend_new_profile, async_backend_factory):
        primary = await async_backend_new_profile("primary")
        online = await _add_paired_device(primary, async_backend_factory, "online")
        offline = await _add_paired_device(primary, async_backend_factory, "offline")
        _open_self_chat(primary)
        text = f"self_note_{uuid4()}"
        # Both paired devices must be send targets, so that Delivered below follows one acknowledgement out of two.
        await _poll(
            lambda: [i for i in primary.wakuext_service.rpc_request("getOurInstallations") or [] if i.get("enabled")],
            lambda enabled: len(enabled) == 3,
            "The sending device does not list itself and both paired devices as enabled installations",
            timeout=60,
        )

        online.backend.container_pause()
        offline.backend.container_pause()
        online_paused = True
        try:
            sent = _send_note(primary, text)

            def delivered():
                return _outgoing_status(primary, sent["id"]) == "delivered"

            # 90 s outlasts the first resend (72 to 81 s), so a Delivered set on that resend is caught too.
            await _hold(delivered, False, "The sending device showed Delivered while no paired device could acknowledge", seconds=90)

            online.backend.container_unpause()
            online_paused = False

            await _wait_for_message(online, sent["id"], f"with text {text!r} after it came back online", _is_text(text), timeout=180)
            # Control for the hold above: the same read turns true once a paired device has the note.
            await _poll(delivered, bool, "The sending device did not show Delivered after one paired device got the note", timeout=60)
        finally:
            if online_paused:
                online.backend.container_unpause()
            offline.backend.container_unpause()
