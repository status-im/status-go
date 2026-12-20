"""Nim token catalogue (status-app#22773) at the status-backend level.

SC-TCAT-09: wallet activity shows token transfers with the correct token symbol and amount.
SC-TCAT-10 (token selectors only): after a log out and a log in in the same process, the token selectors load.
The asset list half needs live mainnet RPC and is not covered here.
"""

import json
import uuid as uuid_lib

import pytest
from web3 import Web3

from clients.contract_deployers.snt import SNT_TOKEN_CONTROLLER_ABI, SNTV2_ABI
from clients.signals import SignalType, WalletEventType
from resources.constants import ANVIL_NETWORK_ID, BURN_ADDRESS, DEPLOYER_ACCOUNT, NATIVE_TOKEN_ADDRESS
from utils import wallet_utils
from utils.anvil_lock import anvil_lock

# activity.common.Type and TokenType in pkg/services/wallet/activity/common/types.go
SEND_ACTIVITY_TYPE = 0
NATIVE_TOKEN_TYPE = 0
ERC20_TOKEN_TYPE = 1

ETH_SENT = 10**17  # 0.1 ETH, in wei
SNT_MINTED = 1_000 * 10**18
SNT_SENT = 5 * 10**18  # 5 SNT in base units

ETHEREUM_MAINNET = 1
OPTIMISM_MAINNET = 10
BSC_MAINNET = 56
BASE_MAINNET = 8453
ARBITRUM_MAINNET = 42161

# Tokens the token selectors must list on the default active networks, with the symbol, decimals and address that
# the built-in token lists give them (pkg/services/wallet/token/local-token-lists/default-lists), and ETH, the native
# token of Ethereum. SNT and USDC are in several lists, status.json among them. Each other token is in one list file
# only, so each list for an active network is checked: FLUX status.json, WFB uniswap.json, UTU coingecko_ethereum.json, EXAUSDC
# coingecko_optimism.json, RAAOI coingecko_arbitrum.json, ONED coingecko_base.json, BFG coingecko_bsc.json.
# coingecko_linea.json is not checked: Linea is not active by default (pkg/services/networks/default_networks_config.go).
EXPECTED_SELECTOR_TOKENS = [
    (ETHEREUM_MAINNET, NATIVE_TOKEN_ADDRESS, "ETH", 18),
    (ETHEREUM_MAINNET, "0x744d70fdbe2ba4cf95131626614a1763df805b9e", "SNT", 18),
    (ETHEREUM_MAINNET, "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48", "USDC", 6),
    (OPTIMISM_MAINNET, "0x0b2c639c533813f4aa9d7837caf62653d097ff85", "USDC", 6),
    (ETHEREUM_MAINNET, "0xbfde5ac4f5adb419a931a5bf64b0f3bb5a623d06", "FLUX", 18),
    (ETHEREUM_MAINNET, "0x6c28f8cab28121ed757edb36201511aa18cdd187", "WFB", 8),
    (ETHEREUM_MAINNET, "0xa58a4f5c4bb043d2cc1e170613b74e767c94189b", "UTU", 18),
    (OPTIMISM_MAINNET, "0x6926b434cce9b5b7966ae1bfeef6d0a7dcf3a8bb", "EXAUSDC", 6),
    (ARBITRUM_MAINNET, "0x09cef543943c8092a59c4191b434cf626c43a324", "RAAOI", 18),
    (BASE_MAINNET, "0x10ed0050b7a5d5e1e9cc164f77a71d0bf69f64bd", "ONED", 6),
    (BSC_MAINNET, "0xbb46693ebbea1ac2070e59b4d043b47e2e095f86", "BFG", 18),
]


def _send(rpc_client, wallet_address, token_key, amount):
    params = {
        "uuid": str(uuid_lib.uuid4()),
        "sendType": 0,
        "addrFrom": wallet_address,
        "addrTo": BURN_ADDRESS,
        "amountIn": hex(amount),
        "amountOut": "0x0",
        "tokenKey": token_key,
        "tokenIDIsOwnerToken": False,
        "toTokenKey": token_key,
        "fromChainID": ANVIL_NETWORK_ID,
        "toChainID": ANVIL_NETWORK_ID,
        "gasFeeMode": 1,
        "slippagePercentage": 0,
    }
    tx = wallet_utils.send_router_transaction(rpc_client, **params)
    return tx["tx_status"]["hash"].lower()


@pytest.mark.rpc
@pytest.mark.wallet
@pytest.mark.activity
class TestActivityTokenTransfers:

    @pytest.fixture(autouse=True)
    def setup_backend(self, funded_new_profile, anvil_client, multicall3_deployer, snt_addresses, snt_token_overrides):
        self.snt_address = snt_addresses["snt"].lower()
        # The expected symbol and decimals are the SNT contract's own; the profile's custom token entry
        # (fixture snt_token_overrides, sent as customTokens) must agree with them.
        snt = anvil_client.eth.contract(address=Web3.to_checksum_address(self.snt_address), abi=SNTV2_ABI)
        self.snt_symbol, self.snt_decimals = snt.functions.symbol().call(), snt.functions.decimals().call()
        override = snt_token_overrides[0]
        if (override["symbol"], override["decimals"]) != (self.snt_symbol, self.snt_decimals):
            pytest.fail(f"Fixture SNT entry {override} does not match the contract ({self.snt_symbol}, {self.snt_decimals})")
        self.rpc_client, self.wallet_address = funded_new_profile(
            name="activity", token_overrides=snt_token_overrides, multicall_contract_address=multicall3_deployer.contract_address
        )
        anvil_client.eth.default_account = Web3.to_checksum_address(DEPLOYER_ACCOUNT.address)
        controller = anvil_client.eth.contract(address=snt_addresses["controller"], abi=SNT_TOKEN_CONTROLLER_ABI)
        with anvil_lock():
            anvil_client.eth.wait_for_transaction_receipt(controller.functions.generateTokens(self.wallet_address, SNT_MINTED).transact())

    def _activity_entries(self):
        params = [
            [self.wallet_address],
            [ANVIL_NETWORK_ID],
            {
                "period": {"startTimestamp": 0, "endTimestamp": 0},
                "types": [],
                "statuses": [],
                "counterpartyAddresses": [],
                "assets": [],
                "collectibles": [],
                "filterOutAssets": False,
                "filterOutCollectibles": False,
            },
            10,
        ]
        with self.rpc_client.expect_signal(
            SignalType.WALLET,
            accept_fn=lambda signal: signal["event"]["type"] == WalletEventType.WALLET_ACTIVITY_FILTERING_DONE.value,
            timeout=30,
        ) as exp:
            session_id = int(self.rpc_client.wallet_service.start_activity_filter_session_v2(params))
        self.rpc_client.wallet_service.rpc_request("stopActivityFilterSession", [session_id])
        event = exp.result["event"]
        assert int(event["requestId"]) == session_id, f"Activity result is for request {event['requestId']}, not session {session_id}"
        message = json.loads(event["message"])
        assert int(message["errorCode"]) == 1, f"Activity filtering failed: {message}"
        return {entry["transaction"]["hash"].lower(): entry for entry in message["activities"] if entry.get("transaction")}

    @pytest.mark.spec("SC-TCAT-09")
    def test_activity_shows_token_transfers_with_symbol_and_amount(self):
        eth_hash = _send(self.rpc_client, self.wallet_address, wallet_utils.get_token_key(ANVIL_NETWORK_ID, NATIVE_TOKEN_ADDRESS), ETH_SENT)
        snt_hash = _send(self.rpc_client, self.wallet_address, wallet_utils.get_token_key(ANVIL_NETWORK_ID, self.snt_address), SNT_SENT)

        entries = self._activity_entries()
        assert eth_hash in entries, f"No activity entry for the ETH transfer {eth_hash}; entries: {list(entries)}"
        assert snt_hash in entries, f"No activity entry for the SNT transfer {snt_hash}; entries: {list(entries)}"
        eth_entry, snt_entry = entries[eth_hash], entries[snt_hash]

        assert eth_entry["activityType"] == SEND_ACTIVITY_TYPE, f"ETH transfer is not a send: {eth_entry}"
        assert eth_entry["tokenOut"]["tokenType"] == NATIVE_TOKEN_TYPE, f"ETH transfer token is not the native token: {eth_entry['tokenOut']}"
        assert eth_entry.get("symbolOut") == "ETH", f"ETH transfer shows symbol {eth_entry.get('symbolOut')!r}, expected 'ETH'"
        assert int(eth_entry["amountOut"], 16) == ETH_SENT, f"ETH transfer shows amount {int(eth_entry['amountOut'], 16)} wei, expected {ETH_SENT}"

        assert snt_entry["activityType"] == SEND_ACTIVITY_TYPE, f"SNT transfer is not a send: {snt_entry}"
        assert snt_entry["tokenOut"]["tokenType"] == ERC20_TOKEN_TYPE, f"SNT transfer token is not an ERC-20 token: {snt_entry['tokenOut']}"
        assert (
            snt_entry["tokenOut"]["address"].lower() == self.snt_address
        ), f"SNT transfer shows token {snt_entry['tokenOut']['address']}, expected the SNT contract {self.snt_address}"
        assert (
            snt_entry.get("symbolOut") == self.snt_symbol
        ), f"SNT transfer shows symbol {snt_entry.get('symbolOut')!r}, expected {self.snt_symbol!r}, the contract's symbol"
        assert int(snt_entry["amountOut"], 16) == SNT_SENT, f"SNT transfer shows amount {int(snt_entry['amountOut'], 16)}, expected {SNT_SENT}"
        # The app turns the base units into an amount with the decimals of the token the entry points at.
        snt_token = self.rpc_client.wallet_service.rpc_request("getTokenByChainAddress", [ANVIL_NETWORK_ID, self.snt_address])
        assert (
            snt_token and snt_token["decimals"] == self.snt_decimals
        ), f"Activity token {self.snt_address} has decimals {(snt_token or {}).get('decimals')}, expected {self.snt_decimals}, the contract's"


@pytest.mark.rpc
@pytest.mark.wallet
class TestSecondLoginLoadsTokens:

    @pytest.fixture(autouse=True)
    def setup_backend(self, backend_new_profile):
        self.backend = backend_new_profile("relogin")
        # Auto refresh stays off for the relogin, so no remote list is fetched. A new profile is created with it off;
        # saving it too fails loudly if the setting is ever renamed (getSettings omits a false value).
        assert not self.backend.settings_service.get_settings().get(
            "auto-refresh-tokens-enabled"
        ), "Token-list auto refresh is on: the relogin could load remote lists"
        self.backend.settings_service.save_setting("auto-refresh-tokens-enabled", False)

    def _log_out_and_in_again(self):
        # The same status-backend process, as when the user logs out and in without closing the app.
        # LoginAccount rebuilds the networks from the defaults (status-im/status-go#6010), so after this the
        # profile is on the default mainnets, not Anvil. The token selectors come from the built-in lists; the
        # asset list would need live mainnet RPC, so this test does not check it.
        self.backend.logout()
        self.backend.login(self.backend.key_uid, self.backend.password)
        self.backend.wait_for_login()
        self.backend.wakuext_service.start_messenger()
        self.backend.wallet_service.start_wallet()

    @pytest.mark.spec("SC-TCAT-10")
    def test_second_login_in_one_process_loads_token_selectors(self):
        self._log_out_and_in_again()

        tokens = self.backend.wallet_service.rpc_request("getTokensForActiveNetworksMode") or []
        by_id = {(t["chainId"], t["address"].lower()): t for t in tokens}
        for chain_id, address, symbol, decimals in EXPECTED_SELECTOR_TOKENS:
            token = by_id.get((chain_id, address))
            assert token is not None, f"Token selectors after the second login have no {symbol} on chain {chain_id} ({address}); {len(tokens)} tokens"
            assert token["symbol"] == symbol, f"Token {address} on chain {chain_id} has symbol {token['symbol']!r}, expected {symbol!r}"
            assert token["decimals"] == decimals, f"{symbol} on chain {chain_id} has {token['decimals']} decimals, expected {decimals}"
