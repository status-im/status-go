from uuid import uuid4

import pytest

from clients.api import ApiResponseError
from clients.services.wakuext import CommunityPermissionsAccess
from steps import messenger
from utils import fake


def _channel_payload(name):
    return {
        "identity": {
            "display_name": name,
            "color": "#1f2c75",
            "description": name,
        },
        "viewersCanPostReactions": True,
        "hideIfPermissionsNotMet": False,
        "permissions": {"access": 1},
    }


def _community_chats(backend, community_id):
    community = next(
        (item for item in messenger.communities_list(backend.wakuext_service.communities()) if item.get("id") == community_id),
        None,
    )
    return (community or {}).get("chats", {}) or {}


@pytest.mark.rpc
def test_edit_community_chat_rejects_duplicate_name(backend_new_profile):
    owner = backend_new_profile("owner")
    community_resp = owner.wakuext_service.create_community(
        name=fake.community_name(),
        description=fake.community_description(),
        membership=CommunityPermissionsAccess.MANUAL_ACCEPT,
    )
    community_id = community_resp.get("communities", [{}])[0].get("id")
    assert community_id, "Community was not created"

    taken_name = f"taken-{uuid4().hex[:8]}"
    other_name = f"other-{uuid4().hex[:8]}"
    owner.wakuext_service.create_community_chat(community_id, _channel_payload(taken_name))
    owner.wakuext_service.create_community_chat(community_id, _channel_payload(other_name))
    chats_after_create = _community_chats(owner, community_id)
    taken_chat_id = next((chat_id for chat_id, chat in chats_after_create.items() if chat.get("name") == taken_name), None)
    other_chat_id = next((chat_id for chat_id, chat in chats_after_create.items() if chat.get("name") == other_name), None)
    assert taken_chat_id and other_chat_id, chats_after_create

    with pytest.raises(ApiResponseError, match="duplicated"):
        owner.wakuext_service.edit_community_chat(
            community_id,
            other_chat_id,
            _channel_payload(taken_name),
        )

    chats = _community_chats(owner, community_id)
    other_chat = chats.get(other_chat_id) or {}
    current_name = other_chat.get("name")
    assert current_name == other_name, f"duplicate rename was accepted: chats={chats}"
