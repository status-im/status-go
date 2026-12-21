import time

import pytest

from clients.services.wakuext import CommunityPermissionsAccess
from resources.enums import RequestToJoinState
from steps import community_tokens, messenger
from utils import fake


def _community(backend, community_id):
    communities = messenger.communities_list(backend.wakuext_service.communities())
    return next((item for item in communities if item.get("id") == community_id), None)


def _wait_for_pending_join(member, owner, community_id, timeout=60):
    deadline = time.time() + timeout
    last_member = None
    last_owner = None
    while time.time() < deadline:
        last_member = member.wakuext_service.latest_request_to_join_for_community(community_id)
        pending = owner.wakuext_service.pending_requests_to_join_for_community(community_id) or []
        last_owner = next(
            (item for item in pending if item.get("communityId") == community_id or item.get("id")),
            None,
        )
        member_pending = last_member and last_member.get("state") == RequestToJoinState.RequestToJoinStatePending.value
        if member_pending and last_owner and last_owner.get("id"):
            return last_owner
        time.sleep(0.5)
    raise AssertionError(f"join request did not become pending: member={last_member} owner={last_owner}")


def _wait_until_joined(member, community_id, timeout=60):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        last = _community(member, community_id)
        if last and (last.get("joined") is True or last.get("isMember") is True):
            return last
        time.sleep(0.5)
    raise AssertionError(f"member did not join community {community_id}: {last}")


@pytest.mark.rpc
class TestCommunityDescriptionRace:
    def test_member_keeps_the_newest_description_after_owner_edit(self, backend_new_profile):
        owner = backend_new_profile("owner")
        member = backend_new_profile("member")

        original_description = fake.community_description()
        community_resp = owner.wakuext_service.create_community(
            name=fake.community_name(),
            description=original_description,
            membership=CommunityPermissionsAccess.MANUAL_ACCEPT,
        )
        community_id = community_resp.get("communities", [{}])[0].get("id")
        assert community_id, "Community was not created"
        assert messenger.spectate_and_fetch_community(member, community_id), "Community not found for member"

        seen_before = _community(member, community_id)
        assert seen_before is not None
        assert seen_before.get("description") == original_description

        join_resp = member.wakuext_service.request_to_join_community(community_id, [messenger.wallet_address(member)])
        join_requests = join_resp.get("requestsToJoinCommunity") or []
        assert join_requests, f"join request was not created: {join_resp}"
        pending = _wait_for_pending_join(member, owner, community_id)
        join_id = pending.get("id") or join_requests[0].get("id")
        assert join_id, pending

        latest_name = fake.community_name()
        latest_description = f"latest-{fake.community_description()}"
        owner.wakuext_service.edit_community(
            community_id=community_id,
            name=latest_name,
            description=latest_description,
            membership=CommunityPermissionsAccess.MANUAL_ACCEPT,
        )
        owner.wakuext_service.accept_request_to_join_community(join_id)
        _wait_until_joined(member, community_id)

        community_tokens.wait_until_member_sees_community_update(
            member,
            community_id,
            latest_name,
            latest_description,
            attempts=40,
        )
        seen = _community(member, community_id)
        assert seen is not None
        assert seen.get("description") == latest_description, seen
        assert seen.get("description") != original_description

        time.sleep(3)
        seen_again = _community(member, community_id)
        assert seen_again is not None
        assert seen_again.get("description") == latest_description, seen_again
