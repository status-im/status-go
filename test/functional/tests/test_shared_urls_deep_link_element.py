"""Backend half of deep link prettifying (status-app#22528, from status-app#22031).

The app renders a Status link in a message as a compact element. These tests check what
status-go gives the app for that element: where a link goes (SC-DLNK-06), that a malformed
link gives no data (SC-DLNK-08), and that the data carried in the link itself is readable
with link previews turned off (SC-DLNK-14).
"""

import uuid

import base58
import pytest
import requests

from clients.api import ApiResponseError
from clients.services.linkpreview import URLUnfurlPermission
from steps import messenger
from utils import fake, keys

# settings.URLUnfurlingDisableAll: the "never show link previews" choice in the app.
URL_UNFURLING_ENABLE_ALL = 2
URL_UNFURLING_DISABLE_ALL = 3


def _create_community_with_channel(owner):
    """Create a community and one channel on the owner, with names this test chooses."""
    owner.wait_for_online()
    community_name = fake.community_name()
    community_description = fake.community_description()
    response = owner.wakuext_service.create_community(community_name, community_description)
    community_id = response["communities"][0]["id"]

    # The request takes the protobuf JSON name display_name (fake.community_channel_identity uses displayName).
    channel_name = fake.community_channel_name()
    channel_identity = {
        "display_name": channel_name,
        "emoji": fake.emoji(),
        "color": fake.color(),
        "description": fake.community_description(),
    }
    response = owner.wakuext_service.create_community_chat(
        community_id,
        {
            "identity": channel_identity,
            "viewersCanPostReactions": False,
            "hideIfPermissionsNotMet": False,
            "permissions": {"access": 1},
        },
    )
    channel_chat_id = response["chats"][0]["id"]
    assert response["chats"][0]["name"] == channel_name, f"setup: the channel was created as {response['chats'][0]!r}"
    return {
        "community_id": community_id,
        "community_name": community_name,
        "channel_chat_id": channel_chat_id,
        # A community chat ID is the community ID followed by the channel UUID.
        "channel_uuid": channel_chat_id[len(community_id) :],
        "channel_name": channel_name,
    }


# JSON-RPC code status-go returns when a parse function rejects its input. A panic recovered by the
# RPC layer comes back as -32603 "method handler crashed", which is not a rejection.
RPC_REJECTED = -32000
RPC_CRASHED = -32603

# What a link with a known parser bug gets instead of a rejection. A case with a known bug expects
# exactly that outcome and is reported as xfail; any other outcome fails it, so the valid-link
# controls and unrelated errors stay visible, and a fixed bug shows up as a failure to clean up.
ACCEPTED = "accepted"
CRASHED = "crashed"


def _rpc_error(call, *args):
    """Return the JSON-RPC response of a call that must reject its input; fail if it returns a result or crashes."""
    with pytest.raises(ApiResponseError) as raised:
        result = call(*args)
        pytest.fail(f"expected an error for {args!r}, got result {result!r}")
    payload = raised.value.payload or {}
    assert payload["error"]["code"] == RPC_REJECTED, f"{args!r} was not rejected by the parser: {payload['error']}"
    return payload


def _chat_key(uncompressed_public_key):
    """The chat key format of a status.app link (multibase base58btc 'z' + multicodec secp256k1-pub 0xe7 0x01 +
    the 33-byte compressed key), built here from the key itself, not by status-go."""
    compressed = bytes.fromhex(keys.compress_public_key(uncompressed_public_key)[2:])
    return "z" + base58.b58encode(bytes([0xE7, 0x01]) + compressed).decode()


# Malformed links for SC-DLNK-08, built from the parts of a valid profile link and a valid message link.
MALFORMED_LINKS = [
    pytest.param("shared", lambda p: f"https://status.app/u#{p['key'][:-6]}", None, id="profile-key-not-a-key"),
    pytest.param("shared", lambda p: f"https://status.app/u/{p['data']}", None, id="profile-data-link-without-key"),
    pytest.param(
        "shared",
        lambda p: f"https://status.app/u/{p['data']}#notakey",
        (ACCEPTED, "status-go parseUserURLWithData does not check the key"),
        id="profile-data-link-with-key-not-a-key",
    ),
    pytest.param(
        "shared",
        lambda p: "https://status.app/u/#notakey",
        (ACCEPTED, "status-go parseUserURLWithData does not check the key"),
        id="profile-link-empty-data-key-not-a-key",
    ),
    pytest.param("shared", lambda p: "https://status.app/c#notacommunitykey", None, id="community-key-not-a-key"),
    pytest.param("shared", lambda p: f"https://status.app/c/%%%%#{p['key']}", None, id="community-data-not-data"),
    pytest.param("shared", lambda p: f"https://status.app/cc/not-a-channel#{p['key']}", None, id="channel-neither-uuid-nor-data"),
    pytest.param("shared", lambda p: "https://status.app/cc/0b8a6d3e-1f2c-4d5e-8a9b-0c1d2e3f4a5b#notakey", None, id="channel-uuid-key-not-a-key"),
    pytest.param(
        "shared",
        lambda p: f"https://status.app/cc/{p['data']}#{p['key']}",
        (CRASHED, "status-go parseCommunityChannelURLWithData panics on nil Community"),
        id="profile-data-in-a-channel-link",
    ),
    pytest.param("shared", lambda p: f"https://status.app/x/{p['data']}#{p['key']}", None, id="status-app-path-no-link-type"),
    pytest.param("message", lambda p: p["message_link"].split("?", 1)[0], None, id="message-link-without-message-id"),
    pytest.param("message", lambda p: "https://status.app/m/?message-id=0x01", None, id="message-link-without-chat"),
]


@pytest.mark.rpc
class TestDeepLinkElement:

    @pytest.mark.spec("SC-DLNK-06")
    def test_data_and_message_links_resolve_to_the_target_they_were_shared_for(self, backend_new_profile):
        owner = backend_new_profile("owner")
        community = _create_community_with_channel(owner)
        sharedurls = owner.sharedurls_service

        text = f"deep link target {fake.community_description()}"
        response = owner.wakuext_service.send_chat_message(community["channel_chat_id"], text)
        message_id = messenger.get_message_id(response)

        # A message link in a community channel leads to that message, in that channel and community.
        message_link = sharedurls.share_message_url(community["channel_chat_id"], message_id)
        target = sharedurls.parse_message_url(message_link)
        assert target["chatId"] == community["channel_chat_id"], f"message link {message_link} leads to chat {target['chatId']}"
        assert target["messageId"] == message_id, f"message link {message_link} leads to message {target['messageId']}"
        assert target["communityId"] == community["community_id"], f"message link {message_link} leads to community {target['communityId']}"
        # The message the link leads to is the one that was sent.
        linked = owner.wakuext_service.message_by_message_id(target["messageId"])
        assert linked["text"] == text, f"message {target['messageId']} has text {linked['text']!r}, sent {text!r}"

        # A channel link leads to that channel in that community.
        channel_link = sharedurls.share_community_channel_url_with_data(community["community_id"], community["channel_uuid"])
        target = sharedurls.parse_shared_url(channel_link)
        assert target["channel"]["channelUuid"] == community["channel_uuid"], f"channel link leads to channel {target['channel']}"
        assert target["community"]["communityId"] == community["community_id"], f"channel link leads to community {target['community']}"

        # A community link leads to that community.
        community_link = sharedurls.share_community_url_with_data(community["community_id"])
        target = sharedurls.parse_shared_url(community_link)
        assert target["community"]["communityId"] == community["community_id"], f"community link leads to community {target['community']}"

        # A profile link leads to that profile.
        profile_link = sharedurls.share_user_url_with_data(owner.public_key)
        target = sharedurls.parse_shared_url(profile_link)
        expected_key = _chat_key(owner.public_key)
        assert target["contact"]["publicKey"] == expected_key, f"profile link leads to {target['contact']}, expected {expected_key}"

    @pytest.mark.spec("SC-DLNK-08")
    @pytest.mark.parametrize("kind, make_link, known_bug", MALFORMED_LINKS)
    def test_malformed_status_link_gives_no_data(self, backend_new_profile, kind, make_link, known_bug):
        backend = backend_new_profile("backend")
        sharedurls = backend.sharedurls_service

        # Valid links built from this profile's key, and the parts the malformed link reuses.
        profile_link = sharedurls.share_user_url_with_data(backend.public_key)
        profile_data, profile_key = profile_link.removeprefix("https://status.app/u/").split("#", 1)
        message_link = sharedurls.share_message_url(backend.public_key, "0x01")

        # Positive control: the same calls give data for the valid links.
        assert sharedurls.parse_shared_url(profile_link)["contact"]["publicKey"] == _chat_key(
            backend.public_key
        ), "a valid profile link gives no data"
        assert sharedurls.parse_message_url(message_link)["messageId"] == "0x01", "a valid message link gives no data"
        # The same for the chat-key forms the malformed u#, c# and cc/<uuid># links are built on. The c/ and cc/ data
        # forms are checked valid by the SC-DLNK-06 test, so run it with this one.
        expected_key = _chat_key(backend.public_key)
        contact = sharedurls.parse_shared_url(f"https://status.app/u#{profile_key}").get("contact") or {}
        assert contact.get("publicKey") == expected_key, f"a valid u# link gives {contact}"
        community_id = keys.compress_public_key(backend.public_key)
        community = sharedurls.parse_shared_url(f"https://status.app/c#{profile_key}").get("community") or {}
        assert community.get("communityId") == community_id, f"a valid c# link gives {community}"
        channel_uuid = str(uuid.uuid4())
        channel = sharedurls.parse_shared_url(f"https://status.app/cc/{channel_uuid}#{profile_key}")
        assert (channel.get("community") or {}).get("communityId") == community_id and (channel.get("channel") or {}).get(
            "channelUuid"
        ) == channel_uuid, f"a valid cc/ link gives {channel}"

        link = make_link({"data": profile_data, "key": profile_key, "message_link": message_link})
        parse = sharedurls.parse_shared_url if kind == "shared" else sharedurls.parse_message_url
        if known_bug is None:
            _rpc_error(parse, link)
            return

        outcome, reason = known_bug
        parse_kwargs = {"timeout": 10} if outcome == CRASHED else {}
        try:
            result = parse(link, **parse_kwargs)
        except ApiResponseError as error:
            code = (error.payload or {}).get("error", {}).get("code")
            if code == RPC_REJECTED:
                pytest.fail(f"{link} is now rejected, so '{reason}' looks fixed: remove the known bug from this case")
            message = (error.payload or {}).get("error", {}).get("message")
            assert (
                outcome == CRASHED and code == RPC_CRASHED and message == "method handler crashed"
            ), f"{link}: expected the known bug ({reason}), got {error.payload}"
            pytest.xfail(reason)
            # With --runxfail, xfail() returns, and the known bug must still fail.
            pytest.fail(reason)
        except (requests.exceptions.ConnectionError, requests.exceptions.Timeout) as error:
            # go-waku recovers the parser panic as -32603. logos-delivery dies with SIGSEGV,
            # so CallRPC never returns: the connection drops, or the dead backend stops answering.
            assert outcome == CRASHED, f"{link}: expected the known bug ({reason}), got {error!r}"
            pytest.xfail(reason)
            pytest.fail(reason)
        assert outcome == ACCEPTED, f"{link}: expected the known bug ({reason}), got result {result!r}"
        pytest.xfail(f"{reason}; gave {result!r}")
        pytest.fail(f"{reason}; gave {result!r}")

    @pytest.mark.spec("SC-DLNK-14")
    def test_link_data_is_readable_with_link_previews_off(self, backend_new_profile):
        owner = backend_new_profile("owner")
        community = _create_community_with_channel(owner)
        sharedurls = owner.sharedurls_service
        profile_link = sharedurls.share_user_url_with_data(owner.public_key)
        community_link = sharedurls.share_community_url_with_data(community["community_id"])
        channel_link = sharedurls.share_community_channel_url_with_data(community["community_id"], community["channel_uuid"])

        # The reader is a new profile: not a contact of the owner and not in the community.
        reader = backend_new_profile("reader")
        other_site = "https://example.com/page"

        def other_site_permission():
            plan = reader.linkpreview_service.get_text_urls_to_unfurl(other_site)
            return {entry["url"]: entry["permission"] for entry in plan["urls"]}.get(other_site)

        # If the setting cannot be read, the backend treats previews as off; previews on rules that out.
        reader.settings_service.save_setting("url-unfurling-mode", URL_UNFURLING_ENABLE_ALL)
        assert (
            other_site_permission() == URLUnfurlPermission.URLUnfurlingAllowed.value
        ), "with previews on, another site's link is not allowed, so the backend is not reading the saved setting"
        reader.settings_service.save_setting("url-unfurling-mode", URL_UNFURLING_DISABLE_ALL)
        assert reader.settings_service.get_settings()["url-unfurling-mode"] == URL_UNFURLING_DISABLE_ALL, "link previews are not off"

        # With previews off, the app still asks to unfurl Status links: the setting only stops other sites.
        plan = reader.linkpreview_service.get_text_urls_to_unfurl(" ".join([profile_link, community_link, channel_link, other_site]))
        permissions = {entry["url"]: (entry["isStatusSharedURL"], entry["permission"]) for entry in plan["urls"]}
        assert permissions.get(other_site) == (
            False,
            URLUnfurlPermission.URLUnfurlingForbiddenBySettings.value,
        ), f"with previews off, another site's link is not forbidden, so the setting did not apply: {plan}"
        for link in (profile_link, community_link, channel_link):
            assert permissions.get(link) == (
                True,
                URLUnfurlPermission.URLUnfurlingAllowed.value,
            ), f"with previews off, Status link {link} may not unfurl: {plan}"

        # parseSharedURL decodes the names from the link data; the preview setting does not stop it.
        parsed = reader.sharedurls_service.parse_shared_url(profile_link)
        assert parsed["contact"]["displayName"] == owner.display_name, f"profile link shows {parsed['contact']}, expected {owner.display_name!r}"

        parsed = reader.sharedurls_service.parse_shared_url(community_link)
        assert parsed["community"]["displayName"] == community["community_name"], f"community link shows {parsed['community']}"

        parsed = reader.sharedurls_service.parse_shared_url(channel_link)
        assert parsed["community"]["displayName"] == community["community_name"], f"channel link shows community {parsed['community']}"
        assert parsed["channel"]["displayName"] == community["channel_name"], f"channel link shows channel {parsed['channel']}"
