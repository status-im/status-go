"""A profile can keep a one-to-one chat with itself through the wakuext RPC."""

from uuid import uuid4

import pytest


@pytest.mark.rpc
@pytest.mark.asyncio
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
