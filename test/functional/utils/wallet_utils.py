import json
import logging
import time
import uuid as uuid_lib

import resources.constants as constants
from clients.signals import SignalType, WalletEventType
from clients.wallet_pending_tx_status import WalletPendingTxStatus

from utils.anvil_lock import anvil_lock
from utils.config import Config


def get_token_key(chain_id, token_address):
    return f"{chain_id}-{token_address}"


def get_suggested_routes(rpc_client, **kwargs):
    required_params = [
        "uuid",
        "sendType",
        "addrFrom",
        "addrTo",
        "amountIn",
        "tokenKey",
        "toTokenKey",
        "gasFeeMode",
    ]
    input_params = {}

    for key, new_value in kwargs.items():
        input_params[key] = new_value

    for key in required_params:
        if key not in input_params:
            logging.info(f"Warning: The key '{key}' does not exist in the input_params parameters and will be ignored.")

    with rpc_client.expect_signal("wallet.suggested.routes") as exp:
        _ = rpc_client.wallet_service.get_suggested_routes_async(input_params)
    routes_signal = exp.result
    routes = routes_signal["event"]

    return routes


def build_transactions_from_route(rpc_client, uuid):
    if uuid is None or uuid == "":
        logging.info(f"Warning: provided '{uuid}' does not exist or is empty")

    with rpc_client.expect_signal("wallet.router.sign-transactions") as exp:
        _ = rpc_client.wallet_service.build_transactions_from_route(uuid)
    wallet_router_sign_transactions_signal = exp.result
    wallet_router_sign_transactions = wallet_router_sign_transactions_signal["event"]

    assert "signingDetails" in wallet_router_sign_transactions
    assert wallet_router_sign_transactions["signingDetails"]["signOnKeycard"] is False
    transaction_hashes = wallet_router_sign_transactions["signingDetails"]["hashes"]

    assert transaction_hashes, "Transaction hashes are empty!"

    return wallet_router_sign_transactions


def sign_messages(rpc_client, hashes, address, password=None):
    if password is None:
        password = getattr(rpc_client, "password", None) or Config.password

    tx_signatures = {}

    for hash in hashes:

        response = rpc_client.wallet_service.sign_message(hash, address, password)

        assert response and response.startswith("0x"), f"Invalid transaction signature for hash {hash}: {response}"

        tx_signature = response[2:]

        signature = {
            "r": tx_signature[:64],
            "s": tx_signature[64:128],
            "v": tx_signature[128:],
        }

        tx_signatures[hash] = signature
    return tx_signatures


def check_fees(fee_mode, base_fee, max_priority_fee_per_gas, max_fee_per_gas, suggested_fee_levels):
    assert base_fee.startswith("0x")
    assert max_priority_fee_per_gas.startswith("0x")
    assert max_fee_per_gas.startswith("0x")

    base_fee_int = int(base_fee, 16)
    max_priority_fee_per_gas_int = int(max_priority_fee_per_gas, 16)
    max_fee_per_gas_int = int(max_fee_per_gas, 16)

    low_max_fee_per_gas = int(suggested_fee_levels["low"], 16)
    low_priority_max_fee_per_gas = int(suggested_fee_levels["lowPriority"], 16)
    medium_max_fee_per_gas = int(suggested_fee_levels["medium"], 16)
    medium_priority_max_fee_per_gas = int(suggested_fee_levels["mediumPriority"], 16)
    high_max_fee_per_gas = int(suggested_fee_levels["high"], 16)
    high_priority_max_fee_per_gas = int(suggested_fee_levels["highPriority"], 16)

    if fee_mode == constants.gas_fee_mode_low:
        assert max_fee_per_gas_int == low_max_fee_per_gas
        assert max_priority_fee_per_gas_int == low_priority_max_fee_per_gas
        assert base_fee_int + max_priority_fee_per_gas_int <= max_fee_per_gas_int
    elif fee_mode == constants.gas_fee_mode_medium:
        assert max_fee_per_gas_int == medium_max_fee_per_gas
        assert max_priority_fee_per_gas_int == medium_priority_max_fee_per_gas
        assert base_fee_int + max_priority_fee_per_gas_int <= max_fee_per_gas_int
    elif fee_mode == constants.gas_fee_mode_high:
        assert max_fee_per_gas_int == high_max_fee_per_gas
        assert max_priority_fee_per_gas_int == high_priority_max_fee_per_gas
        assert base_fee_int + max_priority_fee_per_gas_int <= max_fee_per_gas_int
    elif fee_mode == constants.gas_fee_mode_custom:
        assert base_fee_int + max_priority_fee_per_gas_int == max_fee_per_gas_int
    else:
        assert False, "Invalid gas fee mode"


def check_fees_for_path(path_name, gas_fee_mode, check_approval, route):
    for path_tx in route:
        if path_tx["ProcessorName"] != path_name:
            continue
        if check_approval:
            assert path_tx["ApprovalRequired"]
            check_fees(
                gas_fee_mode,
                path_tx["ApprovalBaseFee"],
                path_tx["ApprovalPriorityFee"],
                path_tx["ApprovalMaxFeesPerGas"],
                path_tx["SuggestedLevelsForMaxFeesPerGas"],
            )
            return
        check_fees(
            gas_fee_mode,
            path_tx["TxBaseFee"],
            path_tx["TxPriorityFee"],
            path_tx["TxMaxFeesPerGas"],
            path_tx["SuggestedLevelsForMaxFeesPerGas"],
        )


def _pending_tx_status(signal: dict) -> dict | None:
    event = signal.get("event") or {}
    if event.get("type") != WalletEventType.TRANSACTIONS_PENDING_TRANSACTION_STATUS_CHANGED.value:
        return None
    try:
        tx_status = json.loads(event.get("message", "{}").replace("'", '"'))
    except json.JSONDecodeError:
        return None
    if not isinstance(tx_status, dict):
        return None
    return tx_status


def _record_terminal_status(signal: dict, sent_hashes: list[str], statuses: dict[str, dict]) -> bool:
    tx_status = _pending_tx_status(signal)
    if not sent_hashes or tx_status is None:
        return False
    tx_hash = str(tx_status.get("hash", "")).lower()
    if tx_hash not in sent_hashes or tx_status.get("status") not in (
        WalletPendingTxStatus.SUCCESS,
        WalletPendingTxStatus.FAILED,
    ):
        return False
    statuses[tx_hash] = tx_status
    return set(sent_hashes) <= set(statuses)


def send_router_transactions_with_signatures(rpc_client, uuid, tx_signatures):
    sent_hashes: list[str] = []
    statuses: dict[str, dict] = {}

    def _capture_sent_hashes(signal: dict) -> bool:
        event = signal.get("event") or {}
        if event.get("uuid") != uuid and (event.get("sendDetails") or {}).get("uuid") != uuid:
            return False
        sent_hashes.extend(str(tx["hash"]).lower() for tx in event.get("sentTransactions", []) if tx.get("hash"))
        return True

    with anvil_lock(), rpc_client.expect_signal(
        SignalType.WALLET,
        timeout=60,
        accept_fn=lambda signal: _record_terminal_status(signal, sent_hashes, statuses),
    ):
        with rpc_client.expect_signal(
            SignalType.WALLET_ROUTER_TRANSACTIONS_SENT,
            timeout=60,
            accept_fn=_capture_sent_hashes,
        ) as sent_exp:
            _ = rpc_client.wallet_service.send_router_transactions_with_signatures(uuid, tx_signatures)

        sent_signal = sent_exp.result
        assert isinstance(sent_signal, dict), f"Unexpected sent signal payload: {sent_signal}"
        event = sent_signal.get("event") or {}
        error_response = (event.get("sendDetails") or {}).get("errorResponse") or event.get("errorResponse")
        assert not error_response, f"Router failed to send transactions: {error_response}"
        assert sent_hashes, f"Router reported success without transaction hashes: {event}"

    assert set(sent_hashes) <= set(statuses), f"Missing terminal statuses for {sent_hashes}: {statuses}"
    failed = [statuses[tx_hash] for tx_hash in sent_hashes if statuses[tx_hash].get("status") != WalletPendingTxStatus.SUCCESS]
    assert not failed, failed
    return statuses[sent_hashes[-1]]


def wait_for_router_terminal_status(rpc_client, sent_hashes, *, timeout=60, mine_block=None):
    """Wait until every router transaction hash reaches a terminal wallet status."""
    sent_hashes = [str(tx_hash).lower() for tx_hash in sent_hashes]
    statuses: dict[str, dict] = {}
    deadline = time.time() + timeout
    with rpc_client.expect_signal(
        SignalType.WALLET,
        timeout=timeout,
        accept_fn=lambda signal: _record_terminal_status(signal, sent_hashes, statuses),
    ):
        while set(sent_hashes) - set(statuses) and time.time() < deadline:
            if mine_block is not None:
                mine_block()
            time.sleep(0.3)
    assert set(sent_hashes) <= set(statuses), f"Missing terminal statuses for {sent_hashes}: {statuses}"
    failed = [statuses[tx_hash] for tx_hash in sent_hashes if statuses[tx_hash].get("status") != WalletPendingTxStatus.SUCCESS]
    assert not failed, failed


def collectible_token_key(chain_id, contract_address, token_id):
    return f"{chain_id}-{contract_address}-{token_id}"


def send_token_transfer(rpc_client, send_type, addr_from, token_key, amount_in):
    """Route, sign, and broadcast a same-chain token transfer on Anvil."""
    return send_router_transaction(
        rpc_client,
        uuid=str(uuid_lib.uuid4()),
        sendType=int(send_type),
        addrFrom=addr_from,
        addrTo=constants.BURN_ADDRESS,
        amountIn=amount_in,
        amountOut="0x0",
        tokenKey=token_key,
        tokenIDIsOwnerToken=False,
        toTokenKey=token_key,
        fromChainID=constants.ANVIL_NETWORK_ID,
        toChainID=constants.ANVIL_NETWORK_ID,
        gasFeeMode=constants.gas_fee_mode_medium,
    )


def send_collectible_transfer(rpc_client, send_type, addr_from, contract_address, token_id, amount_in):
    """Route, sign, and broadcast an ERC-721 or ERC-1155 transfer on Anvil."""
    token_key = collectible_token_key(constants.ANVIL_NETWORK_ID, contract_address, token_id)
    return send_token_transfer(rpc_client, send_type, addr_from, token_key, amount_in)


def send_router_transaction(rpc_client, **kwargs):
    with anvil_lock():
        routes = get_suggested_routes(rpc_client, **kwargs)
        assert "Route" in routes, f"No route found: {routes}"

        build_tx = build_transactions_from_route(rpc_client, kwargs.get("uuid"))

        tx_signatures = sign_messages(rpc_client, build_tx["signingDetails"]["hashes"], kwargs.get("addrFrom"))

        tx_status = send_router_transactions_with_signatures(rpc_client, routes["Uuid"], tx_signatures)
    return {
        "routes": routes,
        "build_tx": build_tx,
        "tx_signatures": tx_signatures,
        "tx_status": tx_status,
    }
