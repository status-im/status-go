from dataclasses import dataclass
from enum import Enum
from typing import TypedDict, Union, Optional

from typing_extensions import NotRequired

from clients.rpc import RpcClient
from clients.services.service import Service
from utils.rpc_helpers import list_or_empty
from resources.enums import MessageContentType
from utils.image_utils import ImageCropRect


class PushNotificationRegistrationTokenType(Enum):
    UNKNOWN = 0
    APN_TOKEN = 1
    FIREBASE_TOKEN = 2


class ActivityCenterNotificationType(Enum):
    NOTIFICATION_NO_TYPE = 0
    NOTIFICATION_TYPE_NEW_ONE_TO_ONE = 1
    NOTIFICATION_TYPE_NEW_PRIVATE_GROUP_CHAT = 2
    NOTIFICATION_TYPE_MENTION = 3
    NOTIFICATION_TYPE_REPLY = 4
    NOTIFICATION_TYPE_CONTACT_REQUEST = 5
    NOTIFICATION_TYPE_COMMUNITY_INVITATION = 6
    NOTIFICATION_TYPE_COMMUNITY_REQUEST = 7
    NOTIFICATION_TYPE_COMMUNITY_MEMBERSHIP_REQUEST = 8
    NOTIFICATION_TYPE_COMMUNITY_KICKED = 9
    NOTIFICATION_TYPE_CONTACT_VERIFICATION = 10
    NOTIFICATION_TYPE_CONTACT_REMOVED = 11
    NOTIFICATION_TYPE_NEW_KEYPAIR_ADDED_TO_PAIRED_DEVICE = 12
    NOTIFICATION_TYPE_OWNER_TOKEN_RECEIVED = 13
    NOTIFICATION_TYPE_OWNERSHIP_RECEIVED = 14
    NOTIFICATION_TYPE_OWNERSHIP_LOST = 15
    NOTIFICATION_TYPE_SET_SIGNER_FAILED = 16
    NOTIFICATION_TYPE_SET_SIGNER_DECLINED = 17
    NOTIFICATION_TYPE_SHARE_ACCOUNTS = 18
    NOTIFICATION_TYPE_COMMUNITY_TOKEN_RECEIVED = 19
    NOTIFICATION_TYPE_FIRST_COMMUNITY_TOKEN_RECEIVED = 20
    NOTIFICATION_TYPE_COMMUNITY_BANNED = 21
    NOTIFICATION_TYPE_COMMUNITY_UNBANNED = 22
    NOTIFICATION_TYPE_NEW_INSTALLATION_RECEIVED = 23
    NOTIFICATION_TYPE_NEW_INSTALLATION_CREATED = 24
    NOTIFICATION_TYPE_BACKUP_SYNCING_FETCHING = 25
    NOTIFICATION_TYPE_BACKUP_SYNCING_SUCCESS = 26
    NOTIFICATION_TYPE_BACKUP_SYNCING_PARTIAL_FAILURE = 27
    NOTIFICATION_TYPE_BACKUP_SYNCING_FAILURE = 28
    NOTIFICATION_TYPE_NEWS = 29


class ActivityCenterMembershipStatus(Enum):
    IDLE = 0
    PENDING = 1
    ACCEPTED = 2
    DECLINED = 3
    ACCEPTED_PENDING = 4
    DECLINED_PENDING = 5
    OWNERSHIP_CHANGED = 6


class ActivityCenterQueryParamsRead(Enum):
    READ = 1
    UNREAD = 2
    ALL = 3


class ContactRequestState(Enum):
    NONE = 0
    MUTUAL = 1
    SENT = 2
    RECEIVED = 3
    DISMISSED = 4


class SendPinMessagePayload(TypedDict):
    chat_id: str
    message_id: str
    pinned: bool


class PaymentRequestPayload(TypedDict):
    receiver: str
    symbol: str
    amount: str
    chain_id: int
    token_key: str
    logo_uri: NotRequired[str]


class SendChatMessagePayload(TypedDict):
    chat_id: str
    text: str
    content_type: int
    image_path: NotRequired[str]
    payment_requests: NotRequired[list[PaymentRequestPayload]]


class CommunityPermissionsAccess(Enum):
    UNKNOWN = 0
    AUTO_ACCEPT = 1
    MANUAL_ACCEPT = 3


class CommunityTokenPermissionType(Enum):
    """Values match protobuf CommunityTokenPermission.Type in protocol/protobuf/communities.proto."""

    BECOME_ADMIN = 1
    BECOME_MEMBER = 2
    CAN_VIEW_CHANNEL = 3
    CAN_VIEW_AND_POST_CHANNEL = 4
    BECOME_TOKEN_MASTER = 5
    BECOME_TOKEN_OWNER = 6


class CommunityTokenType(Enum):
    ERC20 = 1
    ERC721 = 2
    ENS = 3


class CommunityTokenPrivilegesLevel(Enum):
    OWNER_LEVEL = 1
    MASTER_LEVEL = 2
    COMMUNITY_LEVEL = 3


class CommunityRoles(Enum):
    ROLE_NONE = 0
    ROLE_OWNER = 1
    ROLE_ADMIN = 4
    ROLE_TOKEN_MASTER = 5


@dataclass
class SignParams:
    data: bytes
    account: str
    password: str


class Error(Exception):
    def __init__(self, message):
        self.message = message


def _payment_request_payload(request: PaymentRequestPayload) -> dict:
    payload = {
        "receiver": request["receiver"],
        "symbol": request["symbol"],
        "amount": request["amount"],
        "chainId": request["chain_id"],
        "tokenKey": request["token_key"],
    }
    logo_uri = request.get("logo_uri")
    if logo_uri:
        payload["logoUri"] = logo_uri
    return payload


class WakuextService(Service):
    def __init__(self, client: RpcClient):
        super().__init__(client, "wakuext")

    def start_messenger(self):
        self.rpc_request("startMessenger")

    def get_our_installations(self):
        return self.rpc_request("getOurInstallations") or []

    def enable_installation_and_pair(self, installation_id: str):
        return self.rpc_request("enableInstallationAndPair", [{"installationId": installation_id}])

    def enable_installation_and_sync(self, installation_id: str):
        return self.rpc_request("enableInstallationAndSync", [{"installationId": installation_id}])

    def send_contact_request(self, contact_id: str, message: str):
        params = [{"id": contact_id, "message": message}]
        response = self.rpc_request("sendContactRequest", params)
        return response

    def accept_contact_request(self, request_id: str, contact_id: str):
        params = [{"id": request_id, "contactID": contact_id}]
        response = self.rpc_request("acceptContactRequest", params)
        return response

    def accept_latest_contact_request_for_contact(self, request_id: str):
        params = [{"id": request_id}]
        response = self.rpc_request("acceptLatestContactRequestForContact", params)
        return response

    def decline_contact_request(self, request_id: str, contact_id: str):
        params = [{"id": request_id, "contactID": contact_id}]
        response = self.rpc_request("declineContactRequest", params)
        return response

    def dismiss_latest_contact_request_for_contact(self, request_id: str):
        params = [{"id": request_id}]
        response = self.rpc_request("dismissLatestContactRequestForContact", params)
        return response

    def get_latest_contact_request_for_contact(self, request_id: str):
        params = [request_id]
        response = self.rpc_request("getLatestContactRequestForContact", params)
        return response

    def retract_contact_request(self, request_id: str):
        params = [{"id": request_id}]
        response = self.rpc_request("retractContactRequest", params)
        return response

    def remove_contact(self, request_id: str):
        params = [request_id]
        response = self.rpc_request("removeContact", params)
        return response

    def set_contact_local_nickname(self, request_id: str, nickname: str):
        params = [{"id": request_id, "nickname": nickname}]
        response = self.rpc_request("setContactLocalNickname", params)
        return response

    def get_contacts(self):
        response = self.rpc_request("contacts")
        return response

    def get_contact_by_id(self, id: str):
        params = [id]
        response = self.rpc_request("getContactByID", params)
        return response

    def add_contact(self, contact_id: str, displayName: str):
        params = [
            {
                "id": contact_id,
                "nickname": "fake_nickname",
                "displayName": displayName,
                "ensName": "",
            }
        ]
        response = self.rpc_request("addContact", params)
        return response

    def send_one_to_one_message(self, contact_id: str, message: str):
        params = [{"id": contact_id, "message": message}]
        response = self.rpc_request("sendOneToOneMessage", params)
        return response

    def create_group_chat_with_members(self, pubkey_list: list, group_chat_name: str):
        params = [group_chat_name, pubkey_list]
        response = self.rpc_request("createGroupChatWithMembers", params)
        return response

    def send_group_chat_message(self, group_id: str, message: str):
        params = [{"id": group_id, "message": message}]
        response = self.rpc_request("sendGroupChatMessage", params)
        return response

    def leave_group_chat(self, chat_id: str, remove: bool):
        params = [chat_id, remove]
        response = self.rpc_request("leaveGroupChat", params)
        return response

    def create_group_chat_from_invitation(self, name: str, chat_id: str, admin_pk: str):
        params = [name, chat_id, admin_pk]
        response = self.rpc_request("createGroupChatFromInvitation", params)
        return response

    def add_members_to_group_chat(self, chat_id: str, members: list):
        params = [chat_id, members]
        response = self.rpc_request("addMembersToGroupChat", params)
        return response

    def remove_member_from_group_chat(self, chat_id: str, member: str):
        params = [chat_id, member]
        response = self.rpc_request("removeMemberFromGroupChat", params)
        return response

    def remove_members_from_group_chat(self, chat_id: str, members: list):
        params = [chat_id, members]
        response = self.rpc_request("removeMembersFromGroupChat", params)
        return response

    def confirm_joining_group(self, chat_id: str):
        params = [chat_id]
        response = self.rpc_request("confirmJoiningGroup", params)
        return response

    def change_group_chat_name(self, chat_id: str, name: str):
        params = [chat_id, name]
        response = self.rpc_request("changeGroupChatName", params)
        return response

    def send_group_chat_invitation_request(self, chat_id: str, admin_pk: str, message: str):
        params = [chat_id, admin_pk, message]
        response = self.rpc_request("sendGroupChatInvitationRequest", params)
        return response

    def get_group_chat_invitations(self):
        response = self.rpc_request("getGroupChatInvitations")
        return response

    def send_group_chat_invitation_rejection(self, invitation_request_id: str):
        params = [invitation_request_id]
        response = self.rpc_request("sendGroupChatInvitationRejection", params)
        return response

    def create_community(
        self,
        name,
        description,
        color="#ffffff",
        membership: CommunityPermissionsAccess = CommunityPermissionsAccess.AUTO_ACCEPT,
        image="",
        image_rect=ImageCropRect(),
        history_archive_support_enabled=False,
    ):
        params = {
            "membership": membership.value,
            "name": name,
            "color": color,
            "description": description,
            "image": image,
            "imageAx": image_rect.ax,
            "imageAy": image_rect.ay,
            "imageBx": image_rect.bx,
            "imageBy": image_rect.by,
            "historyArchiveSupportEnabled": history_archive_support_enabled,
        }
        response = self.rpc_request("createCommunity", [params])
        return response

    def edit_community(
        self,
        community_id,
        name,
        color="#ffffff",
        membership: CommunityPermissionsAccess = CommunityPermissionsAccess.AUTO_ACCEPT,
        description="",
        image="",
        image_rect=ImageCropRect(),
    ):
        params = {
            "CommunityID": community_id,
            "membership": membership.value,
            "name": name,
            "color": color,
            "description": description,
            "image": image,
            "imageAx": image_rect.ax,
            "imageAy": image_rect.ay,
            "imageBx": image_rect.bx,
            "imageBy": image_rect.by,
        }
        response = self.rpc_request("editCommunity", [params])
        return response

    def fetch_community(self, community_key, wait_for_response: bool = True, try_database: bool = True, **kwargs):
        params = [
            {
                "communityKey": community_key,
                "waitForResponse": wait_for_response,
                "tryDatabase": try_database,
            }
        ]
        response = self.rpc_request("fetchCommunity", params, **kwargs)
        return response

    def spectate_community(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("spectateCommunity", params)
        return response

    def request_to_join_community(
        self,
        community_id: str,
        addresses_to_reveal: Optional[list[str]] = None,
        signatures: Optional[list[str]] = None,
    ):
        # TODO: refactor tests to fully comply with signature:
        # TODO: (self, community_id: str, addresses_to_reveal: list[str], signatures: list[str]):
        # TODO: NON-FAKE addresses to reveal, and REAL signatures need to be provided
        if addresses_to_reveal is None:
            addresses_to_reveal = ["fakeaddress"]

        params = [
            {
                "communityId": community_id,
                "addressesToReveal": addresses_to_reveal,
                "airdropAddress": addresses_to_reveal[0],
                "signatures": signatures,
            }
        ]

        response = self.rpc_request("requestToJoinCommunity", params)
        return response

    def accept_request_to_join_community(self, request_to_join_id: str):
        params = [{"id": request_to_join_id}]
        response = self.rpc_request("acceptRequestToJoinCommunity", params)
        return response

    def cancel_request_to_join_community(self, request_to_join_id: str):
        params = [{"id": request_to_join_id}]
        response = self.rpc_request("cancelRequestToJoinCommunity", params)
        return response

    def decline_request_to_join_community(self, request_to_join_id: str):
        params = [{"id": request_to_join_id}]
        response = self.rpc_request("declineRequestToJoinCommunity", params)
        return response

    def canceled_requests_to_join_for_community(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("canceledRequestsToJoinForCommunity", params)
        return response

    def pending_requests_to_join_for_community(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("pendingRequestsToJoinForCommunity", params)
        return response

    def declined_requests_to_join_for_community(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("declinedRequestsToJoinForCommunity", params)
        return response

    def latest_request_to_join_for_community(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("latestRequestToJoinForCommunity", params)
        return response

    def my_pending_requests_to_join(self):
        params = []
        response = self.rpc_request("myPendingRequestsToJoin", params)
        return response

    def my_canceled_requests_to_join(self):
        params = []
        response = self.rpc_request("myCanceledRequestsToJoin", params)
        return response

    def check_and_delete_pending_request_to_join_community(self):
        params = []
        response = self.rpc_request("checkAndDeletePendingRequestToJoinCommunity", params)
        return response

    def all_non_approved_communities_requests_to_join(self):
        params = []
        response = self.rpc_request("allNonApprovedCommunitiesRequestsToJoin", params)
        return response

    def check_permissions_to_join_community(self, community_id: str):
        params = [{"communityId": community_id}]
        response = self.rpc_request("checkPermissionsToJoinCommunity", params)
        return response

    def reevaluate_community_members_permissions(self, community_id: str, *, force: bool = False):
        params = [{"communityId": community_id, "force": force}]
        response = self.rpc_request("reevaluateCommunityMembersPermissions", params)
        return response

    def generate_joining_community_requests_for_signing(self, member_pub_key: str, community_id: str, addresses_to_reveal: list[str]):
        params = [member_pub_key, community_id, addresses_to_reveal]
        response = self.rpc_request("generateJoiningCommunityRequestsForSigning", params)
        return response

    def generate_edit_community_requests_for_signing(self, member_pub_key: str, community_id: str, addresses_to_reveal: list):
        params = [member_pub_key, community_id, addresses_to_reveal]
        response = self.rpc_request("generateEditCommunityRequestsForSigning", params)
        return response

    def send_chat_message(
        self,
        chat_id,
        message,
        content_type=MessageContentType.TEXT_PLAIN.value,
        responseTo: str = "",
        image_path: str = "",
        thread_id: str = "",
        payment_requests: Optional[list[PaymentRequestPayload]] = None,
    ):
        payload = {
            "chatId": chat_id,
            "text": message,
            "contentType": content_type,
            "responseTo": responseTo,
        }
        if thread_id:
            payload["threadId"] = thread_id
        if image_path:
            payload["imagePath"] = image_path
        if payment_requests:
            payload["paymentRequests"] = [_payment_request_payload(request) for request in payment_requests]
        params = [payload]
        response = self.rpc_request("sendChatMessage", params)
        return response

    def send_chat_messages(self, messages: list[SendChatMessagePayload]):
        rpc_messages = []
        for m in messages:
            entry = {
                "chatId": m["chat_id"],
                "text": m["text"],
                "contentType": m["content_type"],
            }
            image_path = m.get("image_path")
            if image_path:
                entry["imagePath"] = image_path
            payment_requests = m.get("payment_requests")
            if payment_requests:
                entry["paymentRequests"] = [_payment_request_payload(request) for request in payment_requests]
            rpc_messages.append(entry)
        params = [rpc_messages]
        response = self.rpc_request("sendChatMessages", params)
        return response

    def resend_chat_message(self, message_id: str):
        params = [message_id]
        response = self.rpc_request("reSendChatMessage", params)
        return response

    def leave_community(self, community_id):
        params = [community_id]
        response = self.rpc_request("leaveCommunity", params)
        return response

    def ban_user_from_community(self, community_id: str, user: str, delete_all_messages: bool = False):
        params = [{"communityId": community_id, "user": user, "deleteAllMessages": delete_all_messages}]
        response = self.rpc_request("banUserFromCommunity", params)
        return response

    def set_light_client(self, enabled=True):
        params = [{"enabled": enabled}]
        response = self.rpc_request("setLightClient", params)
        return response

    def peers(self, timeout=5):
        params = []
        response = self.rpc_request("peers", params, timeout=timeout)
        return response

    def tick_community_sds_sync(self):
        return self.rpc_request("tickCommunitySDSSync")

    def replay_last_community_sds_sync(self):
        return self.rpc_request("replayLastCommunitySDSSync")

    def set_relay_drop_content_topics(self, topics: list[str]):
        return self.rpc_request("setRelayDropContentTopics", [topics])

    def sds_test_state(self):
        return self.rpc_request("sdsTestState")

    def chat_messages(self, chat_id: str, cursor="", limit=10):
        params = [chat_id, cursor, limit]
        response = self.rpc_request("chatMessages", params)
        return response

    def create_thread(self, chat_id: str, parent_message_id: str):
        return self.rpc_request("createThread", [chat_id, parent_message_id])

    def delete_thread(self, chat_id: str, thread_id: str):
        return self.rpc_request("deleteThread", [{"chatId": chat_id, "threadId": thread_id}])

    def edit_thread(self, chat_id: str, thread_id: str, name: str):
        return self.rpc_request("editThread", [{"chatId": chat_id, "threadId": thread_id, "name": name}])

    def follow_thread(self, chat_id: str, thread_id: str):
        return self.rpc_request("followThread", [{"chatId": chat_id, "threadId": thread_id}])

    def unfollow_thread(self, chat_id: str, thread_id: str):
        return self.rpc_request("unfollowThread", [{"chatId": chat_id, "threadId": thread_id}])

    def chat_threads(self, chat_id: str):
        return self.rpc_request("chatThreads", [chat_id])

    def chat_thread_messages(self, chat_id: str, thread_id: str, cursor: str = "", limit: int = 10):
        return self.rpc_request("chatMessagesV2", [chat_id, thread_id, cursor, limit])

    def chat_messages_in_thread(self, chat_id: str, thread_id: str, cursor="", limit=10):
        params = [chat_id, thread_id, cursor, limit]
        response = self.rpc_request("chatMessagesV2", params)
        return response

    def chat_thread_summaries_by_parent_message_ids(self, chat_id: str, parent_message_ids: list[str], participants_preview_limit: int = 6):
        params = [chat_id, parent_message_ids, participants_preview_limit]
        response = self.rpc_request("chatThreadSummariesByParentMessageIDs", params)
        return response

    def start_thread_from_new_message(self, chat_id: str, message: str, thread_name: str, image_paths: list[str] | None = None):
        payload = {
            "message": {
                "chatId": chat_id,
                "text": message,
                "contentType": MessageContentType.TEXT_PLAIN.value,
            },
            "threadName": thread_name,
        }
        if image_paths:
            payload["imagePaths"] = image_paths
        params = [payload]
        response = self.rpc_request("startThreadFromNewMessage", params)
        return response

    def mark_all_read(self, chat_id: str):
        params = [chat_id]
        response = self.rpc_request("markAllRead", params)
        return response

    def mark_all_read_in_community(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("markAllReadInCommunity", params)
        return response

    def mark_thread_read(self, chat_id: str, thread_id: str):
        return self.rpc_request("markThreadRead", [chat_id, thread_id])

    def message_by_message_id(self, message_id: str):
        params = [message_id]
        response = self.rpc_request("messageByMessageID", params)
        return response

    def all_messages_from_chat_which_match_term(self, chat_id: str, searchTerm: str, caseSensitive: bool):
        params = [chat_id, searchTerm, caseSensitive]
        response = self.rpc_request("allMessagesFromChatWhichMatchTerm", params)
        return response

    def all_messages_from_thread_which_match_term(self, chat_id: str, thread_id: str, searchTerm: str, caseSensitive: bool):
        params = [chat_id, thread_id, searchTerm, caseSensitive]
        response = self.rpc_request("allMessagesFromThreadWhichMatchTerm", params)
        return response

    def all_messages_from_chats_and_communities_which_match_term(
        self,
        community_ids: list[str],
        chat_ids: list[str],
        searchTerm: str,
        caseSensitive: bool,
    ):
        params = [community_ids, chat_ids, searchTerm, caseSensitive]
        response = self.rpc_request("allMessagesFromChatsAndCommunitiesWhichMatchTerm", params)
        return response

    def send_pin_message(self, message: SendPinMessagePayload):
        params = [message]
        response = self.rpc_request("sendPinMessage", params)
        return response

    def chat_pinned_messages(self, chat_id: str, cursor="", limit=10):
        params = [chat_id, cursor, limit]
        response = self.rpc_request("chatPinnedMessages", params)
        return response

    def set_user_status(self, new_status: int, custom_text=""):
        params = [new_status, custom_text]
        response = self.rpc_request("setUserStatus", params)
        return response

    def set_bio(self, bio: str):
        params = [bio]
        response = self.rpc_request("setBio", params)
        return response

    def set_customization_color(self, color: str, key_uid: str):
        params = [{"customizationColor": color, "keyUid": key_uid}]
        response = self.rpc_request("setCustomizationColor", params)
        return response

    def set_syncing_on_mobile_network(self, enabled: bool):
        params = [{"enabled": enabled}]
        response = self.rpc_request("setSyncingOnMobileNetwork", params)
        return response

    def status_updates(self):
        params = []
        response = self.rpc_request("statusUpdates", params)
        return response

    def edit_message(self, message_id: str, new_text: str):
        params = [{"id": message_id, "text": new_text}]
        response = self.rpc_request("editMessage", params)
        return response

    def delete_message(self, message_id: str):
        params = [message_id]
        response = self.rpc_request("deleteMessage", params)
        return response

    def delete_messages_by_chat_id(self, chat_id: str):
        params = [chat_id]
        response = self.rpc_request("deleteMessagesByChatID", params)
        return response

    def delete_message_and_send(self, message_id: str):
        params = [message_id]
        response = self.rpc_request("deleteMessageAndSend", params)
        return response

    def delete_message_for_me_and_sync(self, local_chat_id: str, message_id: str):
        params = [local_chat_id, message_id]
        response = self.rpc_request("deleteMessageForMeAndSync", params)
        return response

    def mark_message_as_unread(self, chat_id: str, message_id: str):
        params = [chat_id, message_id]
        response = self.rpc_request("markMessageAsUnread", params)
        return response

    def first_unseen_message_id(self, chat_id: str):
        params = [chat_id]
        response = self.rpc_request("firstUnseenMessageID", params)
        return response

    def update_message_outgoing_status(self, message_id: str, new_status: str):
        params = [message_id, new_status]
        response = self.rpc_request("updateMessageOutgoingStatus", params)
        return response

    def chats(self):
        params = []
        response = self.rpc_request("chats", params)
        return response or []

    def chat(self, chat_id: str):
        params = [chat_id]
        response = self.rpc_request("chat", params)
        return response

    def chats_preview(self, filter_type: int):
        params = [filter_type]
        response = self.rpc_request("chatsPreview", params)
        return list_or_empty(response)

    def active_chats(self):
        params = []
        response = self.rpc_request("activeChats", params)
        return response or []

    def mute_chat(self, chat_id: str):
        params = [chat_id]
        response = self.rpc_request("muteChat", params)
        return response

    def mute_chat_v2(self, chat_id: str, muted_type: int):
        params = [{"ChatId": chat_id, "MutedType": muted_type}]
        response = self.rpc_request("muteChatV2", params)
        return response

    def mute_thread(self, chat_id: str, thread_id: str, muted_type: int):
        params = [{"ChatId": chat_id, "threadId": thread_id, "MutedType": muted_type}]
        return self.rpc_request("muteChatV2", params)

    def unmute_thread(self, chat_id: str, thread_id: str):
        return self.rpc_request("unmuteThread", [chat_id, thread_id])

    def unmute_chat(self, chat_id: str):
        params = [chat_id]
        response = self.rpc_request("unmuteChat", params)
        return response

    def clear_history(self, chat_id: str):
        params = [{"id": chat_id}]
        response = self.rpc_request("clearHistory", params)
        return response

    def deactivate_chat(self, chat_id: str, preserve_history: bool):
        params = [{"id": chat_id, "preserveHistory": preserve_history}]
        response = self.rpc_request("deactivateChat", params)
        return response

    def save_chat(self, chat_id: str, active=True):
        params = [{"id": chat_id, "active": active}]
        response = self.rpc_request("saveChat", params)
        return response

    def create_one_to_one_chat(self, chat_id: str, ens_name: str):
        params = [{"id": chat_id, "ensName": ens_name}]
        response = self.rpc_request("createOneToOneChat", params)
        return response

    def register_for_push_notifications(
        self,
        device_token: str,
        apnTopic: str,
        tokenType: PushNotificationRegistrationTokenType,
    ):
        params = [device_token, apnTopic, tokenType.value]
        response = self.rpc_request("registerForPushNotifications", params)
        return response

    def get_activity_center_notifications(
        self,
        activity_types: list = list(ActivityCenterNotificationType),
        read_type: Union[ActivityCenterQueryParamsRead, None] = None,
        cursor: str = "",
        limit: int = 20,
    ):
        params = {
            "activityTypes": [item.value for item in activity_types],
            "cursor": cursor,
            "limit": limit,
        }
        if read_type is not None:
            params["readType"] = read_type

        response = self.rpc_request(method="activityCenterNotifications", params=[params])
        return response

    def activity_center_notifications_count(
        self,
        activity_types: list = list(ActivityCenterNotificationType),
        read_type: Union[ActivityCenterQueryParamsRead, None] = None,
    ):
        params = [{"activityTypes": activity_types, "readType": read_type}]
        response = self.rpc_request("activityCenterNotificationsCount", params)
        return response

    def has_unseen_activity_center_notifications(self):
        params = []
        response = self.rpc_request("hasUnseenActivityCenterNotifications", params)
        return response

    def mark_as_seen_activity_center_notifications(self):
        params = []
        response = self.rpc_request("markAsSeenActivityCenterNotifications", params)
        return response

    def mark_activity_center_notifications_read(self, message_id: str):
        params = [message_id]
        response = self.rpc_request("markActivityCenterNotificationsRead", params)
        return response

    def mark_activity_center_notifications_unread(self, message_id: str):
        params = [message_id]
        response = self.rpc_request("markActivityCenterNotificationsUnread", params)
        return response

    def mark_all_activity_center_notifications_read(self):
        params = []
        response = self.rpc_request("markAllActivityCenterNotificationsRead", params)
        return response

    def accept_activity_center_notifications(self, message_id: str):
        params = [message_id]
        response = self.rpc_request("acceptActivityCenterNotifications", params)
        return response

    def dismiss_activity_center_notifications(self, message_id: str):
        params = [message_id]
        response = self.rpc_request("dismissActivityCenterNotifications", params)
        return response

    def delete_activity_center_notifications(self, message_id: str):
        params = [message_id]
        response = self.rpc_request("deleteActivityCenterNotifications", params)
        return response

    def get_activity_center_state(self):
        params = []
        response = self.rpc_request("getActivityCenterState", params)
        return response

    def section_unread_counts(self, include_threads: bool = False):
        return self.rpc_request("sectionUnreadCounts", [{"includeThreads": include_threads}])

    def peer_id(self):
        params = []
        response = self.rpc_request("peerID", params)
        return response

    def send_emoji_reaction(self, chat_id: str, message_id: str, emoji: str):
        params = [chat_id, message_id, emoji]
        response = self.rpc_request(method="sendEmojiReaction", params=params)
        return response

    def send_emoji_reaction_retraction(self, last_emoji_id: str):
        params = [last_emoji_id]
        response = self.rpc_request(method="sendEmojiReactionRetraction", params=params)
        return response

    def emoji_reactions_by_chat_id(self, sender_chat_id: str, limit: int):
        params = [sender_chat_id, None, limit]
        response = self.rpc_request(method="emojiReactionsByChatID", params=params)
        return list_or_empty(response)

    def emoji_reactions_by_chat_id_v2(self, chat_id: str, thread_id: str, limit: int):
        params = [chat_id, thread_id, "", limit]
        response = self.rpc_request(method="emojiReactionsByChatIDV2", params=params)
        return list_or_empty(response)

    def emoji_reactions_by_chat_id_message_id(self, sender_chat_id: str, message_id: str):
        params = [sender_chat_id, message_id]
        response = self.rpc_request(method="emojiReactionsByChatIDMessageID", params=params)
        return list_or_empty(response)

    def get_saved_addresses(self, params=[]):
        response = self.rpc_request("getSavedAddresses", params)
        return response

    def get_saved_addresses_per_mode(self, is_test: bool):
        params = [is_test]
        response = self.rpc_request("getSavedAddressesPerMode", params)
        return response

    def upsert_saved_address(
        self,
        address: str,
        name: str,
        color_id: str = "",
        ens: str = "",
        chain_short_names: str = "",
        is_test: bool = False,
    ):
        params = [
            {
                "address": address,
                "name": name,
                "ens": ens,
                "colorId": color_id,
                "isTest": is_test,
                "chainShortNames": chain_short_names,
            },
        ]
        response = self.rpc_request("upsertSavedAddress", params)
        return response

    def delete_saved_address(self, address: str, is_test: bool):
        params = [address, is_test]
        response = self.rpc_request("deleteSavedAddress", params)
        return response

    def remaining_capacity_for_saved_addresses(self, is_test: bool):
        params = [is_test]
        response = self.rpc_request("remainingCapacityForSavedAddresses", params)
        return response

    def set_display_name(self, name: str):
        params = [name]
        response = self.rpc_request("setDisplayName", params)
        return response

    def set_profile_showcase_preferences(self, prefs: dict):
        response = self.rpc_request("setProfileShowcasePreferences", [prefs])
        return response

    def get_profile_showcase_preferences(self):
        params = []
        response = self.rpc_request("getProfileShowcasePreferences", params)
        return response

    def create_community_from_payload(self, community: dict):
        params = [community]
        response = self.rpc_request("createCommunity", params)
        return response

    def communities(self):
        params = []
        response = self.rpc_request("communities", params)
        return response

    def get_community_members(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("getCommunityMembers", params)
        return response

    def joined_communities(self):
        params = []
        response = self.rpc_request("joinedCommunities", params)
        return response

    def log_test(self):
        response = self.rpc_request("logTest")
        return response

    def create_community_chat(self, community_id: str, c: dict):
        params = [community_id, c]
        response = self.rpc_request("createCommunityChat", params)
        return response

    def edit_community_chat(self, community_id: str, chat_id: str, c: dict):
        params = [community_id, chat_id, c]
        response = self.rpc_request("editCommunityChat", params)
        return response

    def delete_community_chat(self, community_id: str, chat_id: str):
        params = [community_id, chat_id]
        response = self.rpc_request("deleteCommunityChat", params)
        return response

    def reorder_community_chat(self, community_id: str, chat_id: str, position: int):
        params = [{"communityId": community_id, "chatId": chat_id, "position": position}]
        response = self.rpc_request("reorderCommunityChat", params)
        return response

    def mute_community_chats(self, community_id: str, muted_type):
        params = [{"communityId": community_id, "mutedType": muted_type}]
        response = self.rpc_request("muteCommunityChats", params)
        return response

    def un_mute_community_chats(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("unMuteCommunityChats", params)
        return response

    def accept_contact_verification_request(self, id: str, response: str):
        params = [id, response]
        response = self.rpc_request("acceptContactVerificationRequest", params)
        return response

    def decline_contact_verification_request(self, id: str):
        params = [id]
        response = self.rpc_request("declineContactVerificationRequest", params)
        return response

    def cancel_verification_request(self, id: str):
        params = [id]
        response = self.rpc_request("cancelVerificationRequest", params)
        return response

    def get_latest_verification_request_from(self, contact_id: str):
        params = [contact_id]
        response = self.rpc_request("getLatestVerificationRequestFrom", params)
        return response

    def send_contact_verification_request(self, contact_id: str, challenge: str):
        params = [contact_id, challenge]
        response = self.rpc_request("sendContactVerificationRequest", params)
        return response

    def get_received_verification_requests(self):
        params = []
        response = self.rpc_request("getReceivedVerificationRequests", params)
        return response

    def get_verification_request_sent_to(self, contact_id: str):
        params = [contact_id]
        response = self.rpc_request("getVerificationRequestSentTo", params)
        return response

    def save_community_token(self, token_data: dict):
        params = [token_data]
        response = self.rpc_request("saveCommunityToken", params)
        return response

    def add_community_token(self, community_id: str, chain_id: int, contract_address: str):
        params = [community_id, chain_id, contract_address]
        response = self.rpc_request("addCommunityToken", params)
        return response

    def create_history_archive_torrent_from_db(
        self,
        community_id: str,
        topics: list,
        start_date,
        end_date,
        partition_duration,
        encrypted: bool,
    ):
        params = [
            community_id,
            topics,
            (start_date.isoformat() if hasattr(start_date, "isoformat") else str(start_date)),
            end_date.isoformat() if hasattr(end_date, "isoformat") else str(end_date),
            partition_duration,
            encrypted,
        ]
        response = self.rpc_request("createHistoryArchiveTorrentFromDB", params)
        return response

    def load_history_archive_index_from_file(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("loadHistoryArchiveIndexFromFile", params)
        return response

    def save_message_archive_id(self, community_id: str, archive_hash: str):
        params = [community_id, archive_hash]
        response = self.rpc_request("saveMessageArchiveID", params)
        return response

    def import_history_archives(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("importHistoryArchives", params)
        return response

    def backup_community(self, community_id: str, clock: int):
        params = [community_id, clock]
        response = self.rpc_request("backupCommunity", params)
        return response

    def handle_local_backup_communities(self, communities_data: dict):
        params = [communities_data]
        response = self.rpc_request("handleLocalBackupCommunities", params)
        return response

    def generate_hash_ratchet_key(self, group_id: str):
        params = [group_id]
        response = self.rpc_request("generateHashRatchetKey", params)
        return response

    def create_community_token_permission(
        self,
        community_id: str,
        permission_type: CommunityTokenPermissionType,
        token_criteria: list,
        chat_ids: Optional[list] = None,
    ):
        params = [
            {
                "communityId": community_id,
                "type": permission_type.value,
                "tokenCriteria": token_criteria,
            }
        ]
        if chat_ids:
            params[0]["chat_ids"] = chat_ids
        response = self.rpc_request("createCommunityTokenPermission", params)
        return response

    def edit_community_token_permission(
        self,
        permission_id: str,
        community_id: str,
        permission_type: CommunityTokenPermissionType,
        token_criteria: list,
        chat_ids: Optional[list] = None,
    ):
        params = [
            {
                "permissionId": permission_id,
                "communityId": community_id,
                "type": permission_type.value,
                "tokenCriteria": token_criteria,
            }
        ]
        if chat_ids:
            params[0]["chat_ids"] = chat_ids
        response = self.rpc_request("editCommunityTokenPermission", params)
        return response

    def delete_community_token_permission(self, community_id: str, permission_id: str):
        params = [
            {
                "communityId": community_id,
                "permissionId": permission_id,
            }
        ]
        response = self.rpc_request("deleteCommunityTokenPermission", params)
        return response

    def promote_self_to_control_node(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("promoteSelfToControlNode", params)
        return response

    def register_received_ownership_notification(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("registerReceivedOwnershipNotification", params)
        return response

    def sign_data(self, sign_params: list[dict]):
        params = [sign_params]
        response = self.rpc_request("signData", params)
        return response

    def send_contact_updates(self, ens_name: str, profile_image: str = "", customization_color: str = "blue"):
        params = [ens_name, profile_image, customization_color]
        response = self.rpc_request("sendContactUpdates", params)
        return response

    def create_community_token_deployment_signature(self, chain_id: int, address_from: str, community_id: str):
        params = [chain_id, address_from, community_id]
        response = self.rpc_request("createCommunityTokenDeploymentSignature", params)
        return response

    def has_community_archive(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("hasCommunityArchive", params)
        return response

    def connect(self, peerId: str, addrs: list = []):
        params = [peerId, addrs]
        response = self.rpc_request("connect", params)
        return response

    def debug(self):
        params = []
        response = self.rpc_request("debug", params)
        return response

    def get_downloaded_message_archive_ids(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("getDownloadedMessageArchiveIDs", params)
        return response

    def get_message_archive_ids_to_import(self, community_id: str):
        params = [community_id]
        response = self.rpc_request("getMessageArchiveIDsToImport", params)
        return response

    def update_message_archive_interval(self, duration_seconds: int):
        params = [duration_seconds]
        response = self.rpc_request("updateMessageArchiveInterval", params)
        return response

    def enable_logos_storage_community_history_archive_protocol(self, overrides: dict | None = None):
        if overrides:
            string_overrides = {k: str(v) for k, v in overrides.items()}
            params = [string_overrides]
        else:
            params = [{}]
        response = self.rpc_request("enableLogosStorageCommunityHistoryArchiveProtocol", params)
        return response

    def add_browser(self, browser: dict):
        return self.rpc_request("addBrowser", [browser])

    def get_browsers(self):
        return self.rpc_request("getBrowsers") or []

    def delete_browser(self, browser_id: str):
        return self.rpc_request("deleteBrowser", [browser_id])
