import json
import logging
import queue
import threading
import uuid
from typing import Any, Dict

from clients.api import ApiResponseError
from clients.rpc import RpcClient

DAPP_BROWSER_CLIENT_ID = "status-desktop/dapp-browser"


class ConnectorApiError(Exception):
    def __init__(self, message, code):
        super().__init__(message)
        self.code = code


class ConnectorClient:
    """A dApp as the in-app browser presents it: its requests go through connector_callRPC."""

    def __init__(self, rpc_client: RpcClient, client_id: str = DAPP_BROWSER_CLIENT_ID):
        self.rpc_client = rpc_client
        self.client_id = client_id
        self.name = f"status-go-functional-tests-{uuid.uuid4().hex[:8]}"
        self._request_id = 0
        self._responses: queue.Queue = queue.Queue()
        self._last_method = None

    @property
    def request_id(self) -> int:
        self._request_id += 1
        return self._request_id

    def eth_chain_id(self):
        self._send("eth_chainId")

    def eth_accounts(self):
        self._send("eth_accounts")

    def eth_request_accounts(self):
        self._send("eth_requestAccounts")

    def eth_block_number(self):
        self._send("eth_blockNumber")

    def eth_get_balance(self, address: str):
        self._send("eth_getBalance", [address, "latest"])

    def eth_get_transaction_count(self, address: str):
        self._send("eth_getTransactionCount", [address, "latest"])

    def eth_call(self, call_object: Dict[str, Any]):
        self._send("eth_call", [call_object, "latest"])

    def eth_estimate_gas(self, tx_object: Dict[str, Any]):
        self._send("eth_estimateGas", [tx_object])

    def eth_get_transaction_receipt(self, tx_hash: str):
        self._send("eth_getTransactionReceipt", [tx_hash])

    def eth_send_transaction(self, tx_object: Dict[str, Any]):
        self._send("eth_sendTransaction", [tx_object])

    def wallet_switch_ethereum_chain(self, chain_id: int):
        self._send("wallet_switchEthereumChain", [{"chainId": hex(chain_id)}])

    def wallet_revoke_permissions(self):
        self._send("wallet_revokePermissions")

    def eth_chain_id_without_client_id(self):
        self._send("eth_chainId", client_id="")

    def _send(self, method, params=None, client_id=None):
        request_id = self.request_id
        request = {
            "jsonrpc": "2.0",
            "id": request_id,
            "name": self.name,
            "url": "http://localhost/",
            "method": method,
            "clientId": self.client_id if client_id is None else client_id,
        }
        if params is not None:
            request["params"] = params

        wrapped_request = {
            "jsonrpc": "2.0",
            "id": request_id,
            "method": "connector_callRPC",
            "params": [json.dumps(request)],
        }

        self._last_method = method
        # A request that needs the user's answer blocks until it gets one.
        threading.Thread(target=self._call, args=(wrapped_request,), daemon=True).start()

    def _call(self, wrapped_request):
        logging.debug(f"Sending Connector request with data: {json.dumps(wrapped_request, sort_keys=True)}")
        try:
            response = self.rpc_client.api_request_json("CallRPC", wrapped_request)
        except ApiResponseError as error:
            response = error.payload
        except Exception as error:
            response = error
        self._responses.put(response)

    def receive(self, timeout=60):
        try:
            response = self._responses.get(timeout=timeout)
        except queue.Empty:
            raise TimeoutError(f"no connector response to {self._last_method} in {timeout} s") from None
        if isinstance(response, Exception):
            raise response
        logging.debug(f"Got Connector response: {json.dumps(response, sort_keys=True)}")
        error = response.get("error")
        if error is not None:
            raise ConnectorApiError(error["message"], error["code"])
        return response
