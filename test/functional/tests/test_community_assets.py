import time

import pytest

from clients.services.wakuext import CommunityPermissionsAccess, CommunityTokenType
from resources.constants import ANVIL_NETWORK_ID
from steps import community_token_deploy, community_tokens, messenger
from steps.community_token_deploy import CommunityTokenDeployState
from utils import wallet_utils

ASSET_SUPPLY = 10 * 10**18
ASSET_AIRDROP = 10**18


def _community_asset(tokens, address):
    address = address.lower()
    for token in tokens or []:
        token_address = str(token.get("address") or "").lower()
        if token_address == address:
            return token
    return None


def _held_balance(backend, wallet_address, asset_address):
    balances = backend.wallet_service.fetch_or_get_cached_wallet_balances([wallet_address], True) or {}
    for entry in balances.get(wallet_address) or balances.get(wallet_address.lower()) or []:
        if str(entry.get("tokenAddress") or "").lower() == asset_address.lower():
            return entry
    return None


def _wallet_community_token(backend, asset_address):
    token_key = wallet_utils.get_token_key(ANVIL_NETWORK_ID, asset_address)
    by_key = _community_asset(backend.wallet_service.get_tokens_by_keys([token_key]), asset_address)
    if by_key:
        return by_key
    return _community_asset(backend.wallet_service.get_tokens_for_active_networks_mode(), asset_address)


def _wait_for_community_asset(backend, wallet_address, asset_address, community_id, timeout=90):
    deadline = time.time() + timeout
    last_token = None
    last_balance = None
    while time.time() < deadline:
        backend.wallet_service.restart_wallet_reload_timer()
        last_balance = _held_balance(backend, wallet_address, asset_address)
        last_token = _wallet_community_token(backend, asset_address)
        community = (last_token or {}).get("communityData") or {}
        if last_balance and last_token and community.get("id") == community_id:
            return last_token, last_balance
        time.sleep(1)
    raise AssertionError(f"held community asset {asset_address} missing from wallet: token={last_token} balance={last_balance}")


@pytest.mark.rpc
@pytest.mark.wallet
@pytest.mark.assets
@pytest.mark.usefixtures("community_token_deploy_context")
class TestCommunityAssets:
    community_token_deployer: str
    deploy_state: CommunityTokenDeployState

    def test_held_community_asset_appears_in_wallet_without_custom_token(
        self,
        backend_new_profile,
        snt_token_overrides,
        multicall3_deployer,
        community_token_deployer_contract_address,
        foundry_client,
        anvil_client,
    ):
        profile_kwargs = {
            "token_overrides": snt_token_overrides,
            "multicall_contract_address": multicall3_deployer.contract_address,
            "community_token_deployer_contract_address": community_token_deployer_contract_address,
        }
        owner = backend_new_profile("owner", **profile_kwargs)
        member = backend_new_profile("member", **profile_kwargs)

        community_resp = owner.wakuext_service.create_community(
            name="HeldAssets",
            description="community asset visibility",
            membership=CommunityPermissionsAccess.AUTO_ACCEPT,
        )
        community_id = community_resp.get("communities", [{}])[0].get("id")
        assert community_id, "Community was not created"

        assert messenger.spectate_and_fetch_community(member, community_id), "Community not found for member"
        member_wallet = messenger.wallet_address(member)
        messenger.join_community(member, owner, community_id)

        community_tokens.fund_native_balance(owner, anvil_client)
        owner.wallet_service.restart_wallet_reload_timer()
        tokens = community_token_deploy.deploy_owner_and_master_tokens(
            owner,
            community_id,
            self.community_token_deployer,
            self.deploy_state,
            anvil_client=anvil_client,
            wait_for_deploy_status_signal=False,
            wait_for_backend_transition=False,
        )

        asset_address = community_token_deploy.deploy_community_erc20_asset(
            owner,
            community_id,
            tokens.owner_token_address,
            tokens.master_token_address,
            self.community_token_deployer,
            foundry_client,
            anvil_client=anvil_client,
            name="HeldAsset",
            symbol="HAST",
            supply=str(ASSET_SUPPLY),
            description="Held community asset",
        )

        before_balance = _held_balance(member, member_wallet, asset_address)
        assert before_balance is None, "community asset balance showed up before the member held it"

        owner_wallet = messenger.wallet_address(owner)
        community_token_deploy.wait_until_community_admin_token_is_mint_usable(
            backend=owner,
            community_id=community_id,
            token_contract_address=asset_address,
            sender_wallet_address=owner_wallet,
            recipient_wallet_addresses=[member_wallet],
            token_type=CommunityTokenType.ERC20,
            attempts=40,
            delay=1,
        )
        community_token_deploy.airdrop_community_admin_token(
            owner,
            community_id,
            asset_address,
            wallet_addresses=[member_wallet],
            token_type=CommunityTokenType.ERC20,
        )
        community_tokens.verify_token_balance(
            foundry_client,
            CommunityTokenType.ERC20,
            asset_address,
            member_wallet,
            min_balance=ASSET_AIRDROP,
        )

        messenger.spectate_and_fetch_community(member, community_id)
        held, balance = _wait_for_community_asset(member, member_wallet, asset_address, community_id)
        assert held.get("symbol") == "HAST"
        assert (held.get("communityData") or {}).get("id") == community_id
        assert int(balance.get("rawBalance") or 0) >= ASSET_AIRDROP
