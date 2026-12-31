from enum import Enum
from uuid import uuid4

import pytest

from clients.api import ApiResponseError
from clients.services.wakuext import ActivityCenterNotificationType
from clients.signals import SignalType
from resources.enums import MessageContentType, MuteType
from steps import async_messenger, messenger
from waku_params import parametrize_waku_light_client, parametrize_waku_light_client_non_lc


THREAD_NAME_LIMIT = 50
THREAD_RENAME_LIMIT = 100
PERSONAL_SECTION_ID = "personal"
THREAD_EDIT_PERMISSION_ERROR = "only the thread creator or an admin can edit this thread"
THREAD_DELETE_PERMISSION_ERROR = "only the thread creator or an admin can delete this thread"


class ChatKind(str, Enum):
    ONE_TO_ONE = "one_to_one"
    PRIVATE_GROUP = "private_group"
    COMMUNITY = "community"


async def _open_shared_chat(sender, receiver, chat_kind: ChatKind) -> tuple[str, str, str]:
    if chat_kind == ChatKind.ONE_TO_ONE:
        return receiver.public_key, sender.public_key, ""

    if chat_kind == ChatKind.PRIVATE_GROUP:
        await async_messenger.make_contacts(sender, receiver)
        chat_id = await async_messenger.join_private_group(admin=sender, member=receiver)
        return chat_id, chat_id, ""

    if chat_kind == ChatKind.COMMUNITY:
        community_id = async_messenger.create_community(sender)
        chat_id = await async_messenger.join_community(member=receiver, admin=sender, community_id=community_id)
        return chat_id, chat_id, community_id

    raise AssertionError(f"unsupported chat kind {chat_kind}")


async def _seed_one_to_one(sender, receiver) -> tuple[str, str]:
    seed_text = f"seed-{uuid4()}"
    sender.wakuext_service.send_one_to_one_message(receiver.public_key, seed_text)
    await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=seed_text, timeout=60, check_buffer=True)
    return receiver.public_key, sender.public_key


def _message_by_text(response: dict, text: str) -> dict:
    for message in response.get("messages") or []:
        if message.get("text") == text:
            return message
    raise AssertionError(f"message {text!r} not found in {response.get('messages')}")


def _texts(response: dict) -> list[str]:
    return [message.get("text", "") for message in response.get("messages") or []]


def _assert_thread_page_has_root_album(page: dict, root_id: str, album_id: str, size: int):
    assert not _texts(page)
    roots = page.get("rootMessages") or []
    assert len(roots) == size
    assert roots[0]["id"] == root_id
    assert roots[0].get("startsThread") is True
    assert {message.get("albumId") for message in roots} == {album_id}


def _thread(response: dict, thread_id: str) -> dict:
    threads = (response or {}).get("threads") or []
    for thread in threads:
        if thread.get("threadId") == thread_id:
            return thread
    raise AssertionError(f"thread {thread_id} not found in {threads}")


def _notification_by_message_id(response: dict, message_id: str) -> dict:
    found = _find_notification(response, message_id)
    if found is None:
        raise AssertionError(f"notification for message {message_id} not found in {response}")
    return found


def _find_notification(response: dict, message_id: str) -> dict | None:
    for notification in (response or {}).get("notifications") or []:
        if (notification.get("message") or {}).get("id") == message_id:
            return notification
    return None


def _mention(public_key: str) -> str:
    return f"Hello @{public_key} {uuid4()}"


def _section_id(chat_kind: ChatKind, community_id: str) -> str:
    if chat_kind == ChatKind.COMMUNITY:
        return community_id
    return PERSONAL_SECTION_ID


def _section_counts(backend, section_id: str, *, include_threads: bool = True) -> tuple[int, int]:
    sections = (backend.wakuext_service.section_unread_counts(include_threads) or {}).get("sections") or []
    for section in sections:
        if section.get("sectionId") == section_id:
            return int(section.get("unviewedMessagesCount") or 0), int(section.get("unviewedMentionsCount") or 0)
    raise AssertionError(f"section {section_id!r} not found in {sections}")


def _personal_mentions(backend, *, include_threads: bool) -> int:
    return _section_counts(backend, PERSONAL_SECTION_ID, include_threads=include_threads)[1]


async def _wait_for_thread(backend, thread_id: str):
    await backend.wait_for_signal(
        SignalType.MESSAGES_NEW,
        predicate=lambda signal: any(thread.get("threadId") == thread_id for thread in (signal.event.get("threads") or [])),
        timeout=60,
        check_buffer=True,
    )


async def _wait_for_message(backend, message_id: str):
    await backend.wait_for_signal(
        SignalType.MESSAGES_NEW,
        predicate=lambda signal: any(message.get("id") == message_id for message in (signal.event.get("messages") or [])),
        timeout=60,
        check_buffer=True,
    )


async def _wait_for_thread_deleted(backend, thread_id: str):
    await backend.wait_for_signal(
        SignalType.MESSAGES_NEW,
        predicate=lambda signal: any(thread.get("threadId") == thread_id and thread.get("deleted") for thread in (signal.event.get("threads") or [])),
        timeout=60,
        check_buffer=True,
    )


def _assert_thread_deleted_preserves_parent(backend, chat_id: str, parent_id: str, parent_text: str, reply_id: str | None = None):
    assert _thread(backend.wakuext_service.chat_threads(chat_id), parent_id)["deleted"] is True
    parent = backend.wakuext_service.message_by_message_id(parent_id)
    assert parent["text"] == parent_text
    assert not parent.get("deleted", False)
    if reply_id is not None:
        assert backend.wakuext_service.message_by_message_id(reply_id)["deleted"] is True


def _activity_notifications(backend, activity_type: ActivityCenterNotificationType) -> dict:
    return backend.wakuext_service.get_activity_center_notifications(activity_types=[activity_type])


def _mention_ac(backend, message_id: str) -> dict:
    return _notification_by_message_id(
        _activity_notifications(backend, ActivityCenterNotificationType.NOTIFICATION_TYPE_MENTION),
        message_id,
    )


async def _post_thread_mention(sender, receiver, chat_id: str, parent_id: str, receiver_pubkey: str) -> tuple[str, str]:
    text = _mention(receiver_pubkey)
    message_id = _message_by_text(
        sender.wakuext_service.send_chat_message(chat_id, text, thread_id=parent_id),
        text,
    )["id"]
    await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=message_id, timeout=60, check_buffer=True)
    return text, message_id


@pytest.mark.rpc
@pytest.mark.asyncio
@parametrize_waku_light_client
class TestWakuextThreads:

    @pytest.fixture
    async def sender(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("sender", waku_light_client=waku_light_client)

    @pytest.fixture
    async def receiver(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("receiver", waku_light_client=waku_light_client)

    @pytest.mark.spec("SC-THRD-01")
    @pytest.mark.spec("SC-THRD-03")
    @pytest.mark.spec("SC-THRD-04")
    @pytest.mark.spec("SC-THRD-06")
    @pytest.mark.spec("SC-THRD-07")
    @pytest.mark.spec("SC-THRD-10")
    @pytest.mark.spec("SC-THRD-20")
    @pytest.mark.spec("SC-THRD-25")
    @pytest.mark.spec("SC-THRD-26")
    @pytest.mark.parametrize("chat_kind", list(ChatKind), ids=lambda kind: kind.value)
    async def test_thread_reply_does_not_unread_parent_chat(self, sender, receiver, chat_kind):
        sender_chat_id, receiver_chat_id, community_id = await _open_shared_chat(sender, receiver, chat_kind)
        parent_text = f"parent-{uuid4()}-" + ("x" * THREAD_NAME_LIMIT)
        reply_text = f"reply-{uuid4()}"
        edited_reply_text = f"edited-{uuid4()}"

        if chat_kind == ChatKind.ONE_TO_ONE:
            parent_response = sender.wakuext_service.send_one_to_one_message(receiver.public_key, parent_text)
        else:
            parent_response = sender.wakuext_service.send_chat_message(sender_chat_id, parent_text)
        parent_id = _message_by_text(parent_response, parent_text)["id"]

        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=parent_id, timeout=60, check_buffer=True)
        receiver.wakuext_service.mark_all_read(receiver_chat_id)
        assert receiver.wakuext_service.chat(receiver_chat_id).get("unviewedMessagesCount") == 0

        created = sender.wakuext_service.create_thread(sender_chat_id, parent_id)
        thread = _thread(created, parent_id)
        assert thread["name"] == parent_text[:THREAD_NAME_LIMIT]
        assert thread["parentMessageId"] == parent_id

        reply_response = sender.wakuext_service.send_chat_message(sender_chat_id, reply_text, thread_id=parent_id)
        reply = _message_by_text(reply_response, reply_text)
        reply_id = reply["id"]
        assert reply.get("threadId") == parent_id
        assert not reply.get("responseTo")

        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=reply_id, timeout=60, check_buffer=True)

        parent_chat = receiver.wakuext_service.chat(receiver_chat_id)
        assert parent_chat.get("unviewedMessagesCount") == 0
        received_thread = _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)
        assert received_thread["unviewedMessagesCount"] == 1
        assert received_thread["name"] == parent_text[:THREAD_NAME_LIMIT]

        assert reply_text not in _texts(receiver.wakuext_service.chat_messages(receiver_chat_id, limit=20))
        thread_messages = receiver.wakuext_service.chat_messages_in_thread(receiver_chat_id, parent_id, limit=20)
        assert reply_text in _texts(thread_messages)

        summary = _thread(
            receiver.wakuext_service.chat_thread_summaries_by_parent_message_ids(receiver_chat_id, [parent_id]),
            parent_id,
        )
        assert summary["messagesCount"] == 2
        assert summary["lastMessage"]["text"] == reply_text
        assert summary["participantsCount"] == 1
        assert summary["participantsPreviewIds"] == [sender.public_key]

        with pytest.raises(ApiResponseError, match="can't pin a message in a thread"):
            sender.wakuext_service.send_pin_message({"chat_id": sender_chat_id, "message_id": reply_id, "pinned": True})

        if chat_kind == ChatKind.COMMUNITY:
            marked = receiver.wakuext_service.mark_all_read_in_community(community_id)
        else:
            marked = receiver.wakuext_service.mark_thread_read(receiver_chat_id, parent_id)
        assert _thread(marked, parent_id)["unviewedMessagesCount"] == 0
        assert receiver.wakuext_service.chat(receiver_chat_id).get("unviewedMessagesCount") == 0
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["unviewedMessagesCount"] == 0

        sender.wakuext_service.edit_message(reply_id, edited_reply_text)
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=edited_reply_text, timeout=60, check_buffer=True)
        assert receiver.wakuext_service.message_by_message_id(reply_id).get("text") == edited_reply_text
        assert receiver.wakuext_service.message_by_message_id(reply_id).get("threadId") == parent_id

        with pytest.raises(ApiResponseError, match="already in a thread"):
            sender.wakuext_service.create_thread(sender_chat_id, reply_id)


async def _one_to_one_thread(sender, receiver, parent_text: str, reply_text: str) -> tuple[str, str, str, str]:
    sender_chat_id, receiver_chat_id, _ = await _open_shared_chat(sender, receiver, ChatKind.ONE_TO_ONE)
    parent_response = sender.wakuext_service.send_one_to_one_message(receiver.public_key, parent_text)
    parent_id = _message_by_text(parent_response, parent_text)["id"]
    await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=parent_id, timeout=60, check_buffer=True)
    sender.wakuext_service.create_thread(sender_chat_id, parent_id)
    reply_response = sender.wakuext_service.send_chat_message(sender_chat_id, reply_text, thread_id=parent_id)
    reply_id = _message_by_text(reply_response, reply_text)["id"]
    await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=reply_id, timeout=60, check_buffer=True)
    return sender_chat_id, receiver_chat_id, parent_id, reply_id


@pytest.mark.rpc
@pytest.mark.asyncio
@parametrize_waku_light_client_non_lc
class TestWakuextThreadExtras:

    @pytest.fixture
    async def sender(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("sender", waku_light_client=waku_light_client)

    @pytest.fixture
    async def receiver(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("receiver", waku_light_client=waku_light_client)

    @pytest.mark.spec("SC-THRD-02")
    @pytest.mark.spec("SC-THRD-40")
    async def test_start_thread_from_new_message(self, sender, receiver):
        sender_chat_id, receiver_chat_id = await _seed_one_to_one(sender, receiver)

        thread_name = f"Named-{uuid4()}"
        root_text = f"first-{uuid4()}\n  " + ("y" * THREAD_NAME_LIMIT)
        started = sender.wakuext_service.start_thread_from_new_message(sender_chat_id, root_text, thread_name)
        assert len(started.get("messages") or []) == 1
        root = _message_by_text(started, root_text)
        thread = _thread(started, root["id"])
        assert thread["name"] == thread_name
        assert thread["parentMessageId"] == root["id"]
        assert thread["messagesCount"] == 1
        assert not root.get("threadId")
        assert not root.get("responseTo")

        await _wait_for_message(receiver, root["id"])
        await _wait_for_thread(receiver, root["id"])
        chat_messages = receiver.wakuext_service.chat_messages(receiver_chat_id, limit=20).get("messages") or []
        received_root = next((message for message in chat_messages if message["id"] == root["id"]), None)
        assert received_root is not None, chat_messages
        assert received_root.get("startsThread") is True
        assert received_root["text"] == root_text
        assert not _texts(receiver.wakuext_service.chat_messages_in_thread(receiver_chat_id, root["id"], limit=20))
        received = _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), root["id"])
        assert received["name"] == thread_name

        reply_text = f"reply-{uuid4()}"
        reply = _message_by_text(sender.wakuext_service.send_chat_message(sender_chat_id, reply_text, thread_id=root["id"]), reply_text)
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=reply["id"], timeout=60, check_buffer=True)
        assert reply_text in _texts(receiver.wakuext_service.chat_messages_in_thread(receiver_chat_id, root["id"], limit=20))

    @pytest.mark.spec("SC-THRD-02")
    @pytest.mark.spec("SC-THRD-40")
    async def test_start_thread_keeps_full_text_when_name_omitted(self, sender, receiver):
        sender_chat_id, _ = await _seed_one_to_one(sender, receiver)

        root_text = f"full-{uuid4()}\n  " + ("x" * THREAD_NAME_LIMIT)
        started = sender.wakuext_service.start_thread_from_new_message(sender_chat_id, root_text, "")
        assert len(started.get("messages") or []) == 1
        root = _message_by_text(started, root_text)
        assert root["text"] == root_text
        thread = _thread(started, root["id"])
        assert thread["name"] == " ".join(root_text.split())[:THREAD_NAME_LIMIT]
        assert thread["parentMessageId"] == root["id"]
        assert not root.get("threadId")

        await _wait_for_message(receiver, root["id"])
        await _wait_for_thread(receiver, root["id"])
        received_messages = receiver.wakuext_service.chat_messages(sender.public_key, limit=20)
        received_root = _message_by_text(received_messages, root_text)
        assert received_root["id"] == root["id"]
        assert received_root.get("startsThread") is True
        assert received_root["text"] == root_text
        assert _texts(received_messages).count(root_text) == 1

    @pytest.mark.spec("SC-THRD-02")
    async def test_start_thread_from_new_message_with_image_album(self, sender, receiver):
        sender_chat_id, receiver_chat_id = await _seed_one_to_one(sender, receiver)
        caption = f"album-{uuid4()}"
        thread_name = f"Album-{uuid4()}"
        image_paths = [messenger.import_test_image(sender.backend, container_dir=f"/tmp/thread-album-{suffix}/") for suffix in ("a", "b")]
        started = sender.wakuext_service.start_thread_from_new_message(sender_chat_id, caption, thread_name, image_paths=image_paths)

        messages = started.get("messages") or []
        assert len(messages) == len(image_paths)
        threads = started.get("threads") or []
        assert len(threads) == 1
        thread = threads[0]
        root_id = thread["threadId"]
        assert thread["name"] == thread_name
        assert thread["parentMessageId"] == root_id
        assert thread["messagesCount"] == 1

        root = next(message for message in messages if message.get("id") == root_id)
        album_id = root.get("albumId")
        assert album_id
        assert root["text"] == caption
        assert root.get("startsThread") is True
        for message in messages:
            assert message.get("contentType") == MessageContentType.IMAGE.value
            assert not message.get("threadId")
            assert message.get("albumId") == album_id
            assert message.get("albumImagesCount") == len(image_paths)
            if message.get("id") != root_id:
                assert not message.get("startsThread")

        _assert_thread_page_has_root_album(
            sender.wakuext_service.chat_messages_in_thread(sender_chat_id, root_id, limit=20),
            root_id,
            album_id,
            len(image_paths),
        )

        for message in messages:
            await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=message["id"], timeout=120, check_buffer=True)
        await _wait_for_thread(receiver, root_id)
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), root_id)["name"] == thread_name
        receiver_messages = receiver.wakuext_service.chat_messages(receiver_chat_id, limit=20).get("messages") or []
        assert len([message for message in receiver_messages if message.get("albumId") == album_id]) == len(image_paths)
        _assert_thread_page_has_root_album(
            receiver.wakuext_service.chat_messages_in_thread(receiver_chat_id, root_id, limit=20),
            root_id,
            album_id,
            len(image_paths),
        )

    @pytest.mark.spec("SC-THRD-23")
    async def test_thread_reply_reaction_stays_in_thread(self, sender, receiver):
        parent_text = f"parent-{uuid4()}"
        reply_text = f"reply-{uuid4()}"
        sender_chat_id, receiver_chat_id, parent_id, reply_id = await _one_to_one_thread(sender, receiver, parent_text, reply_text)

        parent_reaction = receiver.wakuext_service.send_emoji_reaction(receiver_chat_id, parent_id, "1f44d")
        parent_emoji_id = parent_reaction["emojiReactions"][0]["id"]
        await sender.wait_for_signal(SignalType.MESSAGES_NEW, pattern=parent_emoji_id, timeout=60, check_buffer=True)
        reaction = receiver.wakuext_service.send_emoji_reaction(receiver_chat_id, reply_id, "2764")
        emoji_id = reaction["emojiReactions"][0]["id"]
        await sender.wait_for_signal(SignalType.MESSAGES_NEW, pattern=emoji_id, timeout=60, check_buffer=True)

        parent_reactions = sender.wakuext_service.emoji_reactions_by_chat_id(sender_chat_id, 20)
        assert any(item.get("messageId") == parent_id and item.get("emoji") == "1f44d" for item in parent_reactions)
        assert all(item.get("messageId") != reply_id for item in parent_reactions)
        thread_reactions = sender.wakuext_service.emoji_reactions_by_chat_id_v2(sender_chat_id, parent_id, 20)
        assert any(item.get("messageId") == reply_id and item.get("emoji") == "2764" for item in thread_reactions)
        assert all(item.get("messageId") != parent_id for item in thread_reactions)

    @pytest.mark.spec("SC-THRD-29")
    async def test_thread_search_finds_reply_not_sibling(self, sender, receiver):
        chat_id, _, _ = await _open_shared_chat(sender, receiver, ChatKind.PRIVATE_GROUP)
        parent_text = f"parent-{uuid4()}"
        reply_text = f"reply-{uuid4()}"
        sibling_text = f"sibling-{uuid4()}"
        parent_response = sender.wakuext_service.send_chat_message(chat_id, parent_text)
        parent_id = _message_by_text(parent_response, parent_text)["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=parent_id, timeout=60, check_buffer=True)
        sender.wakuext_service.create_thread(chat_id, parent_id)
        reply_response = sender.wakuext_service.send_chat_message(chat_id, reply_text, thread_id=parent_id)
        reply_id = _message_by_text(reply_response, reply_text)["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=reply_id, timeout=60, check_buffer=True)
        sender.wakuext_service.send_chat_message(chat_id, sibling_text)
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=sibling_text, timeout=60, check_buffer=True)

        found = receiver.wakuext_service.all_messages_from_thread_which_match_term(chat_id, parent_id, reply_text, False)
        assert reply_text in _texts(found)
        missed = receiver.wakuext_service.all_messages_from_thread_which_match_term(chat_id, parent_id, sibling_text, False)
        assert sibling_text not in _texts(missed)

    @pytest.mark.spec("SC-THRD-29")
    async def test_search_incoming_one_to_one_thread_reply(self, sender, receiver):
        sender_chat_id, receiver_chat_id, _ = await _open_shared_chat(sender, receiver, ChatKind.ONE_TO_ONE)
        parent_text = f"parent-{uuid4()}"
        match = str(uuid4())
        reply_text = f"reply-{match}"
        sibling_text = f"sibling-{match}"

        parent = sender.wakuext_service.send_one_to_one_message(sender_chat_id, parent_text)
        thread_id = _message_by_text(parent, parent_text)["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=thread_id, timeout=60, check_buffer=True)
        sender.wakuext_service.create_thread(sender_chat_id, thread_id)

        reply = sender.wakuext_service.send_chat_message(sender_chat_id, reply_text, thread_id=thread_id)
        reply_id = _message_by_text(reply, reply_text)["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=reply_id, timeout=60, check_buffer=True)
        sibling = sender.wakuext_service.send_one_to_one_message(sender_chat_id, sibling_text)
        sibling_id = _message_by_text(sibling, sibling_text)["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=sibling_id, timeout=60, check_buffer=True)

        found = receiver.wakuext_service.all_messages_from_thread_which_match_term(receiver_chat_id, thread_id, match, False)
        assert [message["id"] for message in found["messages"]] == [reply_id]

    @pytest.mark.spec("SC-THRD-03")
    @pytest.mark.spec("SC-THRD-06")
    @pytest.mark.spec("SC-THRD-10")
    @pytest.mark.spec("SC-THRD-22")
    async def test_community_member_can_create_thread(self, sender, receiver):
        sender_chat_id, receiver_chat_id, _ = await _open_shared_chat(sender, receiver, ChatKind.COMMUNITY)
        parent_text = f"parent-{uuid4()}"
        parent_response = sender.wakuext_service.send_chat_message(sender_chat_id, parent_text)
        parent_id = _message_by_text(parent_response, parent_text)["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=parent_id, timeout=60, check_buffer=True)

        created = receiver.wakuext_service.create_thread(receiver_chat_id, parent_id)
        assert _thread(created, parent_id)["parentMessageId"] == parent_id

        reply_text = f"reply-{uuid4()}"
        reply_response = receiver.wakuext_service.send_chat_message(receiver_chat_id, reply_text, thread_id=parent_id)
        reply = _message_by_text(reply_response, reply_text)
        assert reply.get("threadId") == parent_id

        await sender.wait_for_signal(SignalType.MESSAGES_NEW, pattern=reply["id"], timeout=60, check_buffer=True)
        assert _thread(sender.wakuext_service.chat_threads(sender_chat_id), parent_id)["parentMessageId"] == parent_id
        assert reply_text in _texts(sender.wakuext_service.chat_messages_in_thread(sender_chat_id, parent_id, limit=20))
        assert reply_text not in _texts(sender.wakuext_service.chat_messages(sender_chat_id, limit=20))

        thread_name = f"Named-{uuid4()}"
        root_text = f"first-{uuid4()}"
        started = receiver.wakuext_service.start_thread_from_new_message(receiver_chat_id, root_text, thread_name)
        assert len(started.get("messages") or []) == 1
        root = _message_by_text(started, root_text)
        assert _thread(started, root["id"])["name"] == thread_name
        assert not root.get("threadId")
        assert not root.get("responseTo")

        await sender.wait_for_signal(SignalType.MESSAGES_NEW, pattern=root["id"], timeout=60, check_buffer=True)
        await _wait_for_thread(sender, root["id"])
        assert _thread(sender.wakuext_service.chat_threads(sender_chat_id), root["id"])["name"] == thread_name
        assert not _texts(sender.wakuext_service.chat_messages_in_thread(sender_chat_id, root["id"], limit=20))

        renamed = f"Admin-{uuid4()}".ljust(THREAD_RENAME_LIMIT, "x")
        with pytest.raises(ApiResponseError):
            sender.wakuext_service.edit_thread(sender_chat_id, parent_id, renamed + "x")
        edited = sender.wakuext_service.edit_thread(sender_chat_id, parent_id, renamed)
        assert _thread(edited, parent_id)["name"] == renamed
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=renamed, timeout=60, check_buffer=True)
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["name"] == renamed

        deleted = sender.wakuext_service.delete_thread(sender_chat_id, parent_id)
        assert _thread(deleted, parent_id)["deleted"] is True
        await _wait_for_thread_deleted(receiver, parent_id)
        for backend, chat_id in ((sender, sender_chat_id), (receiver, receiver_chat_id)):
            _assert_thread_deleted_preserves_parent(backend, chat_id, parent_id, parent_text, reply["id"])

    @pytest.mark.spec("SC-THRD-03")
    @pytest.mark.spec("SC-THRD-06")
    @pytest.mark.spec("SC-THRD-10")
    @pytest.mark.spec("SC-THRD-22")
    async def test_community_member_can_reply_in_admin_thread(self, sender, receiver):
        sender_chat_id, receiver_chat_id, _ = await _open_shared_chat(sender, receiver, ChatKind.COMMUNITY)
        parent_text = f"parent-{uuid4()}"
        parent_response = sender.wakuext_service.send_chat_message(sender_chat_id, parent_text)
        parent_id = _message_by_text(parent_response, parent_text)["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=parent_id, timeout=60, check_buffer=True)

        sender.wakuext_service.create_thread(sender_chat_id, parent_id)
        await _wait_for_thread(receiver, parent_id)
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["parentMessageId"] == parent_id

        reply_text = f"reply-{uuid4()}"
        reply_response = receiver.wakuext_service.send_chat_message(receiver_chat_id, reply_text, thread_id=parent_id)
        reply = _message_by_text(reply_response, reply_text)
        assert reply.get("threadId") == parent_id

        await sender.wait_for_signal(SignalType.MESSAGES_NEW, pattern=reply["id"], timeout=60, check_buffer=True)
        assert reply_text in _texts(sender.wakuext_service.chat_messages_in_thread(sender_chat_id, parent_id, limit=20))
        assert reply_text not in _texts(sender.wakuext_service.chat_messages(sender_chat_id, limit=20))

        rejected_name = f"Member-{uuid4()}"
        with pytest.raises(ApiResponseError, match=THREAD_EDIT_PERMISSION_ERROR):
            receiver.wakuext_service.edit_thread(receiver_chat_id, parent_id, rejected_name)
        with pytest.raises(ApiResponseError, match=THREAD_DELETE_PERMISSION_ERROR):
            receiver.wakuext_service.delete_thread(receiver_chat_id, parent_id)
        assert _thread(sender.wakuext_service.chat_threads(sender_chat_id), parent_id).get("deleted", False) is False


@pytest.mark.rpc
@pytest.mark.asyncio
@parametrize_waku_light_client
class TestWakuextThreadRename:

    @pytest.fixture
    async def sender(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("sender", waku_light_client=waku_light_client)

    @pytest.fixture
    async def receiver(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("receiver", waku_light_client=waku_light_client)

    @pytest.mark.spec("SC-THRD-22")
    async def test_thread_deletion_reaches_peer_and_preserves_parent(self, sender, receiver):
        parent_text = f"parent-{uuid4()}"
        sender_chat, receiver_chat, parent_id, reply_id = await _one_to_one_thread(sender, receiver, parent_text, f"reply-{uuid4()}")
        with pytest.raises(ApiResponseError):
            receiver.wakuext_service.delete_thread(receiver_chat, parent_id)

        deleted = sender.wakuext_service.delete_thread(sender_chat, parent_id)
        assert _thread(deleted, parent_id)["deleted"] is True
        await _wait_for_thread_deleted(receiver, parent_id)
        for backend, chat_id in [(sender, sender_chat), (receiver, receiver_chat)]:
            _assert_thread_deleted_preserves_parent(backend, chat_id, parent_id, parent_text, reply_id)
            with pytest.raises(ApiResponseError):
                backend.wakuext_service.send_chat_message(chat_id, "late reply", thread_id=parent_id)

    @pytest.mark.spec("SC-THRD-03")
    async def test_thread_rename_reaches_the_peer(self, sender, receiver):
        parent_text = f"parent-{uuid4()}"
        reply_text = f"reply-{uuid4()}"
        renamed = f"Renamed-{uuid4()}".ljust(THREAD_RENAME_LIMIT, "x")
        sender_chat_id, receiver_chat_id, parent_id, _ = await _one_to_one_thread(sender, receiver, parent_text, reply_text)

        with pytest.raises(ApiResponseError):
            sender.wakuext_service.edit_thread(sender_chat_id, parent_id, renamed + "x")

        edited = sender.wakuext_service.edit_thread(sender_chat_id, parent_id, renamed)
        assert _thread(edited, parent_id)["name"] == renamed

        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=renamed, timeout=60, check_buffer=True)
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["name"] == renamed
        assert receiver.wakuext_service.message_by_message_id(parent_id).get("text") == parent_text

    @pytest.mark.spec("SC-THRD-26")
    async def test_mark_thread_message_as_unread_updates_thread_not_parent_chat(self, sender, receiver):
        parent_text = f"parent-{uuid4()}"
        reply_text = f"reply-{uuid4()}"
        _, receiver_chat, parent_id, reply_id = await _one_to_one_thread(sender, receiver, parent_text, reply_text)

        receiver.wakuext_service.mark_all_read(receiver_chat)
        assert receiver.wakuext_service.chat(receiver_chat).get("unviewedMessagesCount") == 0
        marked = receiver.wakuext_service.mark_thread_read(receiver_chat, parent_id)
        assert _thread(marked, parent_id)["unviewedMessagesCount"] == 0

        receiver.wakuext_service.mark_message_as_unread(receiver_chat, reply_id)
        thread = _thread(receiver.wakuext_service.chat_threads(receiver_chat), parent_id)
        assert thread["unviewedMessagesCount"] == 1
        assert receiver.wakuext_service.chat(receiver_chat).get("unviewedMessagesCount") == 0
        assert receiver.wakuext_service.message_by_message_id(reply_id).get("seen") is False

    @pytest.mark.spec("SC-THRD-17")
    async def test_thread_follow_state(self, sender, receiver):
        sender_chat, receiver_chat, parent_id, _ = await _one_to_one_thread(sender, receiver, f"parent-{uuid4()}", f"reply-{uuid4()}")
        assert _thread(sender.wakuext_service.chat_threads(sender_chat), parent_id)["followed"] is True
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat), parent_id)["followed"] is False

        assert _thread(receiver.wakuext_service.follow_thread(receiver_chat, parent_id), parent_id)["followed"] is True
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat), parent_id)["followed"] is True
        assert _thread(receiver.wakuext_service.unfollow_thread(receiver_chat, parent_id), parent_id)["followed"] is False
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat), parent_id)["followed"] is False

        assert _thread(sender.wakuext_service.unfollow_thread(sender_chat, parent_id), parent_id)["followed"] is False
        receiver_reply = f"receiver-reply-{uuid4()}"
        reply_response = receiver.wakuext_service.send_chat_message(receiver_chat, receiver_reply, thread_id=parent_id)
        reply_id = _message_by_text(reply_response, receiver_reply)["id"]
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat), parent_id)["followed"] is True

        await sender.wait_for_signal(SignalType.MESSAGES_NEW, pattern=reply_id, timeout=60, check_buffer=True)
        assert _thread(sender.wakuext_service.chat_threads(sender_chat), parent_id)["followed"] is False

        # The parent author follows a thread created by someone else without replying.
        author_parent_text = f"author-parent-{uuid4()}"
        author_parent = _message_by_text(
            receiver.wakuext_service.send_one_to_one_message(sender.public_key, author_parent_text),
            author_parent_text,
        )
        await sender.wait_for_signal(SignalType.MESSAGES_NEW, pattern=author_parent["id"], timeout=60, check_buffer=True)
        sender.wakuext_service.create_thread(receiver.public_key, author_parent["id"])
        await _wait_for_thread(receiver, author_parent["id"])
        assert _thread(receiver.wakuext_service.chat_threads(sender.public_key), author_parent["id"])["followed"] is True
        assert _thread(sender.wakuext_service.chat_threads(receiver.public_key), author_parent["id"])["followed"] is True


@pytest.mark.rpc
@pytest.mark.asyncio
class TestWakuextThreadActivityCenter:

    @pytest.fixture
    async def sender(self, async_backend_new_profile):
        return await async_backend_new_profile("sender")

    @pytest.fixture
    async def receiver(self, async_backend_new_profile):
        return await async_backend_new_profile("receiver")

    @pytest.mark.spec("SC-THRD-17")
    @pytest.mark.spec("SC-THRD-26")
    @pytest.mark.spec("SC-THRD-27")
    @pytest.mark.spec("SC-THRD-34")
    @pytest.mark.parametrize("chat_kind", [ChatKind.PRIVATE_GROUP, ChatKind.COMMUNITY], ids=lambda kind: kind.value)
    async def test_mention_and_reply_in_thread_expose_thread_name(self, sender, receiver, chat_kind):
        sender_chat_id, receiver_chat_id, community_id = await _open_shared_chat(sender, receiver, chat_kind)
        section_id = _section_id(chat_kind, community_id)
        parent_text = f"Release-{uuid4()}"
        mention_text = f"Hello @{receiver.public_key}"
        reply_text = f"reply-{uuid4()}"
        renamed = f"Renamed-{uuid4()}"

        if chat_kind == ChatKind.COMMUNITY:
            open_chat_text = f"open-chat-{uuid4()}"
            sender.wakuext_service.send_chat_message(sender_chat_id, open_chat_text)
            await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=open_chat_text, timeout=60, check_buffer=True)

        parent_response = receiver.wakuext_service.send_chat_message(receiver_chat_id, parent_text)
        parent_id = _message_by_text(parent_response, parent_text)["id"]
        await sender.wait_for_signal(SignalType.MESSAGES_NEW, pattern=parent_id, timeout=60, check_buffer=True)

        sender.wakuext_service.create_thread(sender_chat_id, parent_id)
        await _wait_for_thread(receiver, parent_id)
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["followed"] is True
        expected_name = parent_text[:THREAD_NAME_LIMIT]
        _, mentions_before = _section_counts(receiver, section_id)
        parent_unread_before = receiver.wakuext_service.chat(receiver_chat_id).get("unviewedMessagesCount")

        mention_response = sender.wakuext_service.send_chat_message(sender_chat_id, mention_text, thread_id=parent_id)
        mention_id = _message_by_text(mention_response, mention_text)["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=mention_id, timeout=60, check_buffer=True)
        _, mentions_after = _section_counts(receiver, section_id)
        assert mentions_after == mentions_before + 1

        reply_response = sender.wakuext_service.send_chat_message(sender_chat_id, reply_text, thread_id=parent_id, responseTo=parent_id)
        reply_id = _message_by_text(reply_response, reply_text)["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=reply_id, timeout=60, check_buffer=True)
        assert receiver.wakuext_service.chat(receiver_chat_id).get("unviewedMessagesCount") == parent_unread_before

        mention = _mention_ac(receiver, mention_id)
        assert mention["type"] == ActivityCenterNotificationType.NOTIFICATION_TYPE_MENTION.value
        assert mention["message"]["threadId"] == parent_id
        assert mention["threadName"] == expected_name

        reply = _notification_by_message_id(
            _activity_notifications(receiver, ActivityCenterNotificationType.NOTIFICATION_TYPE_REPLY),
            reply_id,
        )
        assert reply["type"] == ActivityCenterNotificationType.NOTIFICATION_TYPE_REPLY.value
        assert reply["message"]["threadId"] == parent_id
        assert reply["threadName"] == expected_name

        sender.wakuext_service.edit_thread(sender_chat_id, parent_id, renamed)
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=renamed, timeout=60, check_buffer=True)
        assert _mention_ac(receiver, mention_id)["threadName"] == renamed


@pytest.mark.rpc
@pytest.mark.asyncio
@parametrize_waku_light_client_non_lc
class TestWakuextThreadMute:

    @pytest.fixture
    async def sender(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("sender", waku_light_client=waku_light_client)

    @pytest.fixture
    async def receiver(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("receiver", waku_light_client=waku_light_client)

    @pytest.mark.spec("SC-THRD-17")
    @pytest.mark.spec("SC-THRD-18")
    @pytest.mark.spec("SC-THRD-26")
    @pytest.mark.spec("SC-THRD-34")
    @pytest.mark.spec("SC-THRD-37")
    async def test_muted_thread_silences_ordinary_messages_but_keeps_mentions(self, sender, receiver):
        sender_chat_id, receiver_chat_id, _ = await _open_shared_chat(sender, receiver, ChatKind.PRIVATE_GROUP)
        # The sender writes the parent, so its thread messages aren't replies to the receiver.
        parent_text = f"parent-{uuid4()}"
        parent_response = sender.wakuext_service.send_chat_message(sender_chat_id, parent_text)
        parent_id = _message_by_text(parent_response, parent_text)["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=parent_id, timeout=60, check_buffer=True)

        sender.wakuext_service.create_thread(sender_chat_id, parent_id)
        await _wait_for_thread(receiver, parent_id)
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["followed"] is False
        unread_before_follow, mentions_before_follow = _section_counts(receiver, PERSONAL_SECTION_ID)
        parent_unread_before_follow = receiver.wakuext_service.chat(receiver_chat_id).get("unviewedMessagesCount")

        ordinary_before_follow = f"before-follow-{uuid4()}"
        ordinary_before_follow_id = _message_by_text(
            sender.wakuext_service.send_chat_message(sender_chat_id, ordinary_before_follow, thread_id=parent_id),
            ordinary_before_follow,
        )["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=ordinary_before_follow_id, timeout=60, check_buffer=True)
        assert _section_counts(receiver, PERSONAL_SECTION_ID) == (unread_before_follow, mentions_before_follow)
        assert receiver.wakuext_service.chat(receiver_chat_id).get("unviewedMessagesCount") == parent_unread_before_follow
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["followed"] is False

        _, audible_id = await _post_thread_mention(sender, receiver, sender_chat_id, parent_id, receiver.public_key)
        assert _mention_ac(receiver, audible_id)["message"]["threadId"] == parent_id
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["followed"] is True
        _, mentions_after_follow = _section_counts(receiver, PERSONAL_SECTION_ID)
        assert mentions_after_follow == mentions_before_follow + 1
        assert _thread(receiver.wakuext_service.unfollow_thread(receiver_chat_id, parent_id), parent_id)["followed"] is False
        assert _thread(receiver.wakuext_service.follow_thread(receiver_chat_id, parent_id), parent_id)["followed"] is True

        assert (
            receiver.wakuext_service.mute_thread(
                receiver_chat_id,
                parent_id,
                MuteType.MUTE_TILL_UNMUTED.value,
            )
            == "0001-01-01T00:00:00Z"
        )
        muted_thread = _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)
        assert muted_thread["muted"] is True
        assert receiver.wakuext_service.chat(receiver_chat_id).get("muted", False) is False
        unread_before_muted_message = muted_thread["unviewedMessagesCount"]
        mentions_before_muted_message = muted_thread["unviewedMentionsCount"]
        chat_unread_before_muted_message = receiver.wakuext_service.chat(receiver_chat_id).get("unviewedMessagesCount")

        silenced_text = f"ordinary-{uuid4()}"
        silenced_id = _message_by_text(
            sender.wakuext_service.send_chat_message(sender_chat_id, silenced_text, thread_id=parent_id),
            silenced_text,
        )["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=silenced_id, timeout=60, check_buffer=True)
        assert silenced_text in _texts(
            receiver.wakuext_service.chat_messages_in_thread(receiver_chat_id, parent_id, limit=20),
        )
        silenced_thread = _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)
        assert silenced_thread["unviewedMessagesCount"] == (unread_before_muted_message + 1)
        assert silenced_thread["unviewedMentionsCount"] == mentions_before_muted_message
        assert receiver.wakuext_service.chat(receiver_chat_id).get("unviewedMessagesCount") == chat_unread_before_muted_message
        assert _find_notification(receiver.wakuext_service.get_activity_center_notifications(), silenced_id) is None

        _, muted_mention_id = await _post_thread_mention(sender, receiver, sender_chat_id, parent_id, receiver.public_key)
        assert _mention_ac(receiver, muted_mention_id)["message"]["threadId"] == parent_id
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["unviewedMentionsCount"] == (
            mentions_before_muted_message + 1
        )

        channel_text = _mention(receiver.public_key)
        channel_id = _message_by_text(
            sender.wakuext_service.send_chat_message(sender_chat_id, channel_text),
            channel_text,
        )["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=channel_id, timeout=60, check_buffer=True)
        assert not _mention_ac(receiver, channel_id)["message"].get("threadId")

        receiver.wakuext_service.unmute_thread(receiver_chat_id, parent_id)
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["muted"] is False

        _, restored_id = await _post_thread_mention(sender, receiver, sender_chat_id, parent_id, receiver.public_key)
        assert _mention_ac(receiver, restored_id)["message"]["threadId"] == parent_id


async def _thread_parent_message(sender, receiver, chat_kind: ChatKind) -> tuple[str, str, str | None]:
    sender_chat_id, _, community_id = await _open_shared_chat(sender, receiver, chat_kind)
    parent_text = f"parent-{uuid4()}"
    if chat_kind == ChatKind.ONE_TO_ONE:
        parent_response = sender.wakuext_service.send_one_to_one_message(receiver.public_key, parent_text)
    else:
        parent_response = sender.wakuext_service.send_chat_message(sender_chat_id, parent_text)
    parent_id = _message_by_text(parent_response, parent_text)["id"]
    await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=parent_id, timeout=60, check_buffer=True)
    sender.wakuext_service.create_thread(sender_chat_id, parent_id)
    if chat_kind != ChatKind.COMMUNITY:
        community_id = None
    return sender_chat_id, parent_id, community_id


@pytest.mark.rpc
@pytest.mark.asyncio
@parametrize_waku_light_client_non_lc
class TestWakuextThreadSectionUnread:

    @pytest.fixture
    async def sender(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("sender", waku_light_client=waku_light_client)

    @pytest.fixture
    async def receiver(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("receiver", waku_light_client=waku_light_client)

    @pytest.mark.spec("SC-THRD-34")
    async def test_section_unread_counts_mentions_only_followed_threads(self, sender, receiver):
        sender_chat_id, receiver_chat_id, _ = await _open_shared_chat(sender, receiver, ChatKind.PRIVATE_GROUP)
        parent_text = f"parent-{uuid4()}"
        parent_id = _message_by_text(sender.wakuext_service.send_chat_message(sender_chat_id, parent_text), parent_text)["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=parent_id, timeout=60, check_buffer=True)
        receiver.wakuext_service.mark_all_read(receiver_chat_id)

        sender.wakuext_service.create_thread(sender_chat_id, parent_id)
        await _wait_for_thread(receiver, parent_id)
        assert not _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["followed"]
        receiver.wakuext_service.mark_all_read(receiver_chat_id)

        baseline = _personal_mentions(receiver, include_threads=True)
        await _post_thread_mention(sender, receiver, sender_chat_id, parent_id, receiver.public_key)
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["followed"] is True
        assert _personal_mentions(receiver, include_threads=True) == baseline + 1
        assert _personal_mentions(receiver, include_threads=False) == baseline

        receiver.wakuext_service.unfollow_thread(receiver_chat_id, parent_id)
        assert not _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["followed"]
        await _post_thread_mention(sender, receiver, sender_chat_id, parent_id, receiver.public_key)
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["followed"] is True
        assert _personal_mentions(receiver, include_threads=True) == baseline + 2
        assert _personal_mentions(receiver, include_threads=False) == baseline

    @pytest.mark.spec("SC-THRD-34")
    @pytest.mark.parametrize("chat_kind", [ChatKind.PRIVATE_GROUP, ChatKind.COMMUNITY], ids=lambda kind: kind.value)
    async def test_muted_thread_ordinary_messages_do_not_raise_section_unread(self, sender, receiver, chat_kind):
        sender_chat_id, receiver_chat_id, community_id = await _open_shared_chat(sender, receiver, chat_kind)
        section_id = _section_id(chat_kind, community_id)

        if chat_kind == ChatKind.COMMUNITY:
            open_chat_text = f"open-chat-{uuid4()}"
            sender.wakuext_service.send_chat_message(sender_chat_id, open_chat_text)
            await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=open_chat_text, timeout=60, check_buffer=True)

        # Receiver writes the parent so the thread is followed; sender messages are not replies.
        parent_text = f"parent-{uuid4()}"
        parent_id = _message_by_text(
            receiver.wakuext_service.send_chat_message(receiver_chat_id, parent_text),
            parent_text,
        )["id"]
        await sender.wait_for_signal(SignalType.MESSAGES_NEW, pattern=parent_id, timeout=60, check_buffer=True)

        sender.wakuext_service.create_thread(sender_chat_id, parent_id)
        await _wait_for_thread(receiver, parent_id)
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["followed"] is True

        if chat_kind == ChatKind.COMMUNITY:
            receiver.wakuext_service.mark_all_read_in_community(community_id)
        else:
            receiver.wakuext_service.mark_all_read(receiver_chat_id)
        receiver.wakuext_service.mark_thread_read(receiver_chat_id, parent_id)

        unread_before, mentions_before = _section_counts(receiver, section_id)
        unread_without_threads, mentions_without_threads = _section_counts(receiver, section_id, include_threads=False)

        receiver.wakuext_service.mute_thread(receiver_chat_id, parent_id, MuteType.MUTE_TILL_UNMUTED.value)
        assert _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)["muted"] is True
        assert receiver.wakuext_service.chat(receiver_chat_id).get("muted", False) is False
        assert _section_counts(receiver, section_id) == (unread_before, mentions_before)

        ordinary = f"ordinary-{uuid4()}"
        ordinary_id = _message_by_text(
            sender.wakuext_service.send_chat_message(sender_chat_id, ordinary, thread_id=parent_id),
            ordinary,
        )["id"]
        await receiver.wait_for_signal(SignalType.MESSAGES_NEW, pattern=ordinary_id, timeout=60, check_buffer=True)
        muted_thread = _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)
        assert muted_thread["unviewedMessagesCount"] == 1
        assert muted_thread["unviewedMentionsCount"] == 0
        assert _section_counts(receiver, section_id) == (unread_before, mentions_before)
        assert _section_counts(receiver, section_id, include_threads=False) == (
            unread_without_threads,
            mentions_without_threads,
        )

        await _post_thread_mention(sender, receiver, sender_chat_id, parent_id, receiver.public_key)
        mentioned_thread = _thread(receiver.wakuext_service.chat_threads(receiver_chat_id), parent_id)
        assert mentioned_thread["unviewedMessagesCount"] == 2
        assert mentioned_thread["unviewedMentionsCount"] == 1
        assert _section_counts(receiver, section_id) == (unread_before + 2, mentions_before + 1)
        assert _section_counts(receiver, section_id, include_threads=False) == (
            unread_without_threads,
            mentions_without_threads,
        )


@pytest.mark.rpc
@pytest.mark.asyncio
@parametrize_waku_light_client_non_lc
class TestWakuextThreadLinks:

    @pytest.fixture
    async def sender(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("sender", waku_light_client=waku_light_client)

    @pytest.fixture
    async def receiver(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("receiver", waku_light_client=waku_light_client)

    @pytest.fixture
    async def outsider(self, async_backend_new_profile, waku_light_client):
        return await async_backend_new_profile("outsider", waku_light_client=waku_light_client)

    @pytest.mark.spec("SC-THRD-21")
    async def test_share_and_parse_thread_url_round_trip(self, sender, receiver, outsider):
        sender_chat_id, parent_id, community_id = await _thread_parent_message(sender, receiver, ChatKind.COMMUNITY)
        sharedurls = sender.backend.sharedurls_service
        outsider_urls = outsider.backend.sharedurls_service
        community_url = sharedurls.share_thread_url(sender_chat_id, parent_id)
        assert "thread-id=" in community_url and "/cc/" in community_url
        parsed = sharedurls.parse_thread_url(community_url)
        assert parsed["threadId"] == parent_id
        assert parsed["communityId"] == community_id
        assert parsed["chatId"] == sender_chat_id
        outsider_parsed = outsider_urls.parse_thread_url(community_url)
        assert outsider_parsed["threadId"] == parent_id
        assert outsider_parsed["communityId"] == community_id

        dm_chat_id, dm_parent_id, _ = await _thread_parent_message(sender, receiver, ChatKind.ONE_TO_ONE)
        dm_url = sharedurls.share_thread_url(dm_chat_id, dm_parent_id)
        assert "thread-id=" in dm_url and "/p/" in dm_url
        parsed_dm = sharedurls.parse_thread_url(dm_url)
        assert parsed_dm["threadId"] == dm_parent_id
        assert parsed_dm["chatId"] == dm_chat_id
        with pytest.raises(ApiResponseError):
            outsider_urls.parse_thread_url(dm_url)
