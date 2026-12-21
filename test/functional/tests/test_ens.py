import asyncio
import json
import logging
import time
from contextlib import contextmanager
import uuid

import pytest

from clients.api import ApiResponseError
from clients.foundry import retry_anvil_read
from clients.signals import SignalType
import resources.constants as constants
from steps import async_messenger, messenger
from utils import wallet_utils
from utils.anvil_lock import anvil_lock
from utils.config import Config

logger = logging.getLogger(__name__)

CHAIN_ID = constants.ANVIL_NETWORK_ID


def random_ens_username():
    return f"test{uuid.uuid4().hex[:8]}"


def _login_account_name(backend):
    accounts = backend.reinit_and_get_accounts() or []
    named = next((account for account in accounts if account.get("name")), None)
    if named:
        return named.get("name")
    return None


def wait_for_saved_username(backend, full_name, saved=True, timeout=10):
    names = []
    deadline = time.time() + timeout
    while time.time() < deadline:
        names = [u.get("username") for u in backend.ens_service.get_ens_usernames() or []]
        if (full_name in names) == saved:
            return
        time.sleep(0.5)
    raise AssertionError(f"{full_name} saved={full_name in names}, expected {saved}: {names}")


def cast_send(foundry, to, sig, args, private_key=constants.DEPLOYER_ACCOUNT.private_key):
    foundry.ensure_anvil_reachable()
    args_str = " ".join(str(a) for a in args)
    cmd = f"cast send {to} '{sig}' {args_str} --rpc-url {constants.ANVIL_RPC_URL} --private-key {private_key}"
    result = foundry.exec_anvil(cmd)
    if result.exit_code != 0:
        raise RuntimeError(f"cast send failed: {result.output.decode().strip()}")
    return result.output.decode().strip()


@retry_anvil_read
def cast_call(foundry, to, sig, args=None):
    args_str = " ".join(str(a) for a in args) if args else ""
    cmd = f"cast call {to} '{sig}' {args_str} --rpc-url {constants.ANVIL_RPC_URL}"
    result = foundry.container.exec_run(cmd)
    if result.exit_code != 0:
        raise RuntimeError(f"cast call failed: {result.output.decode().strip()}")
    return result.output.decode().strip()


def cast_calldata(foundry, sig, args):
    args_str = " ".join(str(a) for a in args)
    cmd = f"cast calldata '{sig}' {args_str}"
    result = foundry.container.exec_run(cmd)
    if result.exit_code != 0:
        raise RuntimeError(f"cast calldata failed: {result.output.decode().strip()}")
    return result.output.decode().strip()


def cast_keccak(foundry, text):
    cmd = f"cast keccak '{text}'"
    result = foundry.container.exec_run(cmd)
    if result.exit_code != 0:
        raise RuntimeError(f"cast keccak failed: {result.output.decode().strip()}")
    return result.output.decode().strip()


def cast_namehash(foundry, name):
    cmd = f"cast namehash '{name}'"
    result = foundry.container.exec_run(cmd)
    if result.exit_code != 0:
        raise RuntimeError(f"cast namehash failed: {result.output.decode().strip()}")
    return result.output.decode().strip()


def extract_pubkey_coordinates(public_key):
    raw = public_key
    if raw.startswith("0x"):
        raw = raw[2:]
    if raw.startswith("04"):
        raw = raw[2:]
    x = "0x" + raw[:64]
    y = "0x" + raw[64:128]
    return x, y


def cast_rpc(foundry, method, params=None):
    foundry.ensure_anvil_reachable()
    params_str = " ".join(str(p) for p in params) if params else ""
    cmd = f"cast rpc {method} {params_str} --rpc-url {constants.ANVIL_RPC_URL}"
    result = foundry.container.exec_run(cmd)
    if result.exit_code != 0:
        raise RuntimeError(f"cast rpc {method} failed: {result.output.decode().strip()}")
    return result.output.decode().strip()


def sync_registry_to_well_known(foundry, registry_addr, username):
    """Sync deployed registry storage to well-known address so Go code can read it."""
    foundry.ensure_anvil_reachable()
    well_known = "0x00000000000C2E074eC69A0dFb2997BA6C7d2e1e"
    user_namehash = f"$(cast namehash '{username}.stateofus.eth')"
    cmd = f"/app/sync_ens_registry.sh {registry_addr} {well_known} {constants.ANVIL_RPC_URL} {user_namehash}"
    result = foundry.exec_anvil(["sh", "-c", cmd])
    if result.exit_code != 0:
        raise RuntimeError(f"sync_registry failed: {result.output.decode().strip()}")


@contextmanager
def anvil_manual_mine(foundry):
    """Pause automine so a router transaction can stay pending until evm_mine."""
    with anvil_lock():
        cast_rpc(foundry, "evm_setAutomine", ["false"])
        try:
            yield
        finally:
            cast_rpc(foundry, "evm_setAutomine", ["true"])


def broadcast_router_transaction(rpc_client, **kwargs):
    """Send a router transaction and return its hash without waiting for confirmation."""
    with anvil_lock():
        routes = wallet_utils.get_suggested_routes(rpc_client, **kwargs)
        assert "Route" in routes, f"No route found: {routes}"

        build_tx = wallet_utils.build_transactions_from_route(rpc_client, kwargs.get("uuid"))
        tx_signatures = wallet_utils.sign_messages(rpc_client, build_tx["signingDetails"]["hashes"], kwargs.get("addrFrom"))

        with rpc_client.expect_signal(SignalType.WALLET_ROUTER_TRANSACTIONS_SENT, timeout=60) as sent_exp:
            rpc_client.wallet_service.send_router_transactions_with_signatures(routes["Uuid"], tx_signatures)

        event = sent_exp.result.get("event") or {}
        error_response = (event.get("sendDetails") or {}).get("errorResponse") or event.get("errorResponse")
        assert not error_response, f"Router failed to send transactions: {error_response}"

        hashes = [str(tx["hash"]).lower() for tx in event.get("sentTransactions", []) if tx.get("hash")]
        assert hashes, f"Router reported success without transaction hashes: {event}"
        return hashes


def wait_for_pending_username(backend, full_name, present=True, timeout=10):
    names = []
    deadline = time.time() + timeout
    while time.time() < deadline:
        names = [u.get("username") for u in backend.ens_service.get_pending_usernames() or []]
        if (full_name in names) == present:
            return
        time.sleep(0.2)
    raise AssertionError(f"{full_name} pending={full_name in names}, expected {present}: {names}")


@contextmanager
def anvil_snapshot(foundry):
    """Snapshot Anvil state and revert on exit. Use around evm_increaseTime
    to prevent permanent timestamp drift from affecting other tests."""
    with anvil_lock():
        raw = cast_rpc(foundry, "evm_snapshot")
        snapshot_id = json.loads(raw)
        try:
            yield snapshot_id
        finally:
            cast_rpc(foundry, "evm_revert", [snapshot_id])


def register_ens_name(foundry, ens_addresses, username, account_address, public_key):
    token = ens_addresses["token"]
    registrar = ens_addresses["registrar"]

    label = cast_keccak(foundry, username)
    x, y = extract_pubkey_coordinates(public_key)

    extra_data = cast_calldata(
        foundry,
        "register(bytes32,address,bytes32,bytes32)",
        [label, account_address, x, y],
    )

    price_raw = cast_call(foundry, registrar, "getPrice()(uint256)")
    price = price_raw.strip().split()[0]

    cast_send(
        foundry,
        token,
        "generateTokens(address,uint256)",
        [constants.DEPLOYER_ACCOUNT.address, price],
    )

    cast_send(
        foundry,
        token,
        "approveAndCall(address,uint256,bytes)",
        [registrar, price, extra_data],
    )


def register_and_sync_ens_name(foundry, ens_addresses, username, account_address, public_key):
    with anvil_lock():
        register_ens_name(foundry, ens_addresses, username, account_address, public_key)
        sync_registry_to_well_known(foundry, ens_addresses["registry"], username)


MAINNET_NETWORK = {
    "chainID": 1,
    "chainName": "Ethereum Mainnet",
    "rpcProviders": [
        {
            "chainId": 1,
            "name": "Anvil as Mainnet",
            "url": Config.anvil_url,
            "enabled": True,
            "authType": "token-auth",
            "enableRpsLimiter": False,
            "type": "embedded-direct",
        }
    ],
    "shortName": "eth",
    "nativeCurrencyName": "Ether",
    "nativeCurrencySymbol": "ETH",
    "nativeCurrencyDecimals": 18,
    "isTest": False,
    "layer": 1,
    "enabled": True,
    "isActive": True,
    "isDeactivatable": False,
}


@pytest.mark.rpc
@pytest.mark.ens
@pytest.mark.asyncio
class TestEnsVisibility:

    @pytest.fixture
    async def sender(
        self,
        async_backend_new_profile,
        foundry_client,
        ens_addresses,
        multicall3_deployer,
    ):
        backend = await async_backend_new_profile(
            "ens_sender",
            multicall_contract_address=multicall3_deployer.contract_address,
        )
        username = f"ensvis{uuid.uuid4().hex[:8]}"
        full_name = f"{username}.stateofus.eth"

        register_and_sync_ens_name(
            foundry_client,
            ens_addresses,
            username,
            constants.DEPLOYER_ACCOUNT.address,
            backend.public_key,
        )
        backend.backend.ens_service.add(CHAIN_ID, full_name)
        logger.info(f"Sender registered and linked {full_name}")

        backend._ens_full_name = full_name
        return backend

    @pytest.fixture
    async def receiver(self, async_backend_new_profile, ens_addresses, multicall3_deployer):
        return await async_backend_new_profile(
            "ens_receiver",
            multicall_contract_address=multicall3_deployer.contract_address,
            extra_networks_override=[MAINNET_NETWORK],
            verify_ens_contract_address=ens_addresses["registry"],
        )

    async def test_ens_name_visible_to_contact(self, sender, receiver):
        """Verify ENS name propagates to a contact via sendContactUpdates."""
        full_name = sender._ens_full_name

        await async_messenger.make_contacts(sender, receiver)

        async with receiver.expect_signal(
            SignalType.MESSAGES_NEW,
            predicate=lambda s: any(c.get("name") == full_name for c in (s.event.get("contacts") or [])),
            timeout=30,
        ):
            sender.wakuext_service.send_contact_updates(full_name, "", "blue")
            logger.info(f"Sender propagated ENS name: {full_name}")

        contact = receiver.wakuext_service.get_contact_by_id(sender.public_key)
        assert contact is not None, "get_contact_by_id returned None"
        assert contact.get("name") == full_name, f"ENS name not visible to receiver: expected={full_name}, got={contact.get('name')}"

    async def test_ens_name_auto_verified(self, sender, receiver):
        """The verifier loop should confirm the ENS name on-chain without manual RPC calls."""
        full_name = sender._ens_full_name

        await async_messenger.make_contacts(sender, receiver)

        async with receiver.expect_signal(
            SignalType.MESSAGES_NEW,
            predicate=lambda s: any(c.get("name") == full_name for c in (s.event.get("contacts") or [])),
            timeout=30,
        ):
            sender.wakuext_service.send_contact_updates(full_name, "", "blue")
            logger.info(f"Sender propagated ENS name: {full_name}")

        async with receiver.expect_signal(
            SignalType.MESSAGES_NEW,
            predicate=lambda s: any(c.get("name") == full_name and c.get("ensVerified") is True for c in (s.event.get("contacts") or [])),
            timeout=75,
        ):
            pass

    async def test_ens_name_from_chat_message_verified(self, sender, receiver):
        """A chat message carries the sender's ENS name, which a non-contact verifies on-chain."""
        full_name = sender._ens_full_name
        sender.backend.settings_service.save_setting("preferred-name", full_name)

        sender.wakuext_service.create_one_to_one_chat(receiver.public_key, "")
        async with receiver.expect_signal(
            SignalType.MESSAGES_NEW,
            predicate=lambda s: any(
                c.get("id") == sender.public_key and c.get("name") == full_name and c.get("ensVerified") is True
                for c in (s.event.get("contacts") or [])
            ),
            timeout=90,
        ):
            sender.wakuext_service.send_chat_message(receiver.public_key, f"hello {uuid.uuid4()}")

        contact = receiver.wakuext_service.get_contact_by_id(sender.public_key)
        assert contact.get("ensVerified") is True, f"ENS name from chat message not verified: contact={contact}"

    async def test_ens_name_of_another_key_not_verified(self, sender, receiver, foundry_client, ens_addresses):
        """A name linked to a different chat key stays unverified."""
        username = f"ensother{uuid.uuid4().hex[:8]}"
        claimed_name = f"{username}.stateofus.eth"
        register_and_sync_ens_name(
            foundry_client,
            ens_addresses,
            username,
            constants.DEPLOYER_ACCOUNT.address,
            receiver.public_key,
        )

        await async_messenger.make_contacts(sender, receiver)

        def claimed(s):
            return any(c.get("id") == sender.public_key and c.get("name") == claimed_name for c in (s.event.get("contacts") or []))

        async with receiver.expect_signal(SignalType.MESSAGES_NEW, predicate=claimed, timeout=30):
            sender.wakuext_service.send_contact_updates(claimed_name, "", "blue")

        # A failed verdict changes nothing on the contact, so nothing signals it:
        # the name must stay unverified across more than one verification round.
        deadline = time.monotonic() + 40
        while time.monotonic() < deadline:
            contact = receiver.wakuext_service.get_contact_by_id(sender.public_key)
            assert contact.get("name") == claimed_name
            assert contact.get("ensVerified") is False, f"ENS name of another key was verified: contact={contact}"
            await asyncio.sleep(2)

        # The verifier did run for this receiver: the sender's own name gets verified.
        own_name = sender._ens_full_name
        async with receiver.expect_signal(
            SignalType.MESSAGES_NEW,
            predicate=lambda s: any(
                c.get("id") == sender.public_key and c.get("name") == own_name and c.get("ensVerified") is True
                for c in (s.event.get("contacts") or [])
            ),
            timeout=90,
        ):
            sender.wakuext_service.send_contact_updates(own_name, "", "blue")


@pytest.mark.rpc
@pytest.mark.ens
class TestEnsRegistration:

    @pytest.fixture()
    def backend(self, backend_new_profile, foundry_client, ens_addresses, multicall3_deployer):
        self.foundry = foundry_client
        self.ens_addresses = ens_addresses
        return backend_new_profile(
            name="ens_user",
            multicall_contract_address=multicall3_deployer.contract_address,
        )

    def test_ens_add_external_registration(self, backend):
        """Register ENS name externally (via cast), then link it to Status profile via ens_service.add."""
        username = random_ens_username()
        full_name = f"{username}.stateofus.eth"

        public_key = backend.public_key
        assert public_key, "Backend public key not available"

        price = backend.ens_service.price(CHAIN_ID)
        assert price, "ens_price returned empty"
        logger.info(f"ENS registration price: {price}")

        registrar_addr = backend.ens_service.get_registrar_address(CHAIN_ID)
        assert registrar_addr, "ens_getRegistrarAddress returned empty"
        assert (
            registrar_addr == self.ens_addresses["registrar"]
        ), f"Registrar mismatch: RPC={registrar_addr}, deployed={self.ens_addresses['registrar']}"

        register_and_sync_ens_name(
            self.foundry,
            self.ens_addresses,
            username,
            constants.DEPLOYER_ACCOUNT.address,
            public_key,
        )
        logger.info(f"Registered {full_name} on-chain")

        owner = backend.ens_service.owner_of(CHAIN_ID, full_name)
        assert (
            owner.lower() == constants.DEPLOYER_ACCOUNT.address.lower()
        ), f"Owner mismatch: expected={constants.DEPLOYER_ACCOUNT.address}, got={owner}"

        resolved_pubkey = backend.ens_service.public_key_of(CHAIN_ID, full_name)
        assert resolved_pubkey, "ens_publicKeyOf returned empty"
        assert resolved_pubkey.startswith("0x04"), f"Unexpected pubkey format: {resolved_pubkey}"

        resolver_addr = backend.ens_service.resolver(CHAIN_ID, full_name)
        assert (
            resolver_addr.lower() == self.ens_addresses["resolver"].lower()
        ), f"Resolver mismatch: expected={self.ens_addresses['resolver']}, got={resolver_addr}"

        resolved_addr = backend.ens_service.address_of(CHAIN_ID, full_name)
        assert resolved_addr, "ens_addressOf returned empty"

        backend.ens_service.add(CHAIN_ID, full_name)

        usernames = backend.ens_service.get_ens_usernames()
        assert usernames, "ens_getEnsUsernames returned empty"
        found = any(u.get("username") == full_name for u in usernames)
        assert found, f"{full_name} not found in {usernames}"

    def test_ens_link_and_manage_names(self, backend):
        public_key = backend.public_key
        user1 = random_ens_username()
        user1_full = f"{user1}.stateofus.eth"
        user2 = random_ens_username()
        user2_full = f"{user2}.stateofus.eth"

        register_and_sync_ens_name(
            self.foundry,
            self.ens_addresses,
            user1,
            constants.DEPLOYER_ACCOUNT.address,
            public_key,
        )
        backend.ens_service.add(CHAIN_ID, user1_full)
        logger.info(f"Linked {user1_full}")

        usernames = backend.ens_service.get_ens_usernames()
        assert any(u.get("username") == user1_full for u in usernames), f"{user1_full} not found in {usernames}"

        resolver_addr = backend.ens_service.resolver(CHAIN_ID, user1_full)
        assert resolver_addr, "ens_resolver returned empty"
        logger.info(f"Resolver for {user1_full}: {resolver_addr}")

        register_and_sync_ens_name(
            self.foundry,
            self.ens_addresses,
            user2,
            constants.DEPLOYER_ACCOUNT.address,
            public_key,
        )
        backend.ens_service.add(CHAIN_ID, user2_full)
        logger.info(f"Linked {user2_full}")

        usernames = backend.ens_service.get_ens_usernames()
        names = [u.get("username") for u in usernames]
        assert user1_full in names, f"{user1_full} not found in {names}"
        assert user2_full in names, f"{user2_full} not found in {names}"

        backend.ens_service.remove(CHAIN_ID, user1_full)
        logger.info(f"Removed {user1_full}")

        usernames = backend.ens_service.get_ens_usernames()
        names = [u.get("username") for u in usernames if not u.get("removed")]
        assert user1_full not in names, f"{user1_full} should have been removed"
        assert user2_full in names, f"{user2_full} not found after removal of first"

        with pytest.raises(ApiResponseError):
            backend.ens_service.add(CHAIN_ID, "INVALID")

        with pytest.raises(ApiResponseError):
            backend.ens_service.add(CHAIN_ID, "test.stateofus.eth.stateofus.eth")

    def test_ens_validity_time(self, backend):
        public_key = backend.public_key
        username = random_ens_username()
        full_name = f"{username}.stateofus.eth"
        one_year_seconds = 365 * 24 * 60 * 60

        register_and_sync_ens_name(
            self.foundry,
            self.ens_addresses,
            username,
            constants.DEPLOYER_ACCOUNT.address,
            public_key,
        )
        logger.info(f"Registered {full_name}")

        # expire_at expects plain username, not full ENS name
        expire_hex = backend.ens_service.expire_at(CHAIN_ID, username)
        assert expire_hex, "ens_expireAt returned empty"
        expire_time = int(expire_hex, 16)
        logger.info(f"Expiration timestamp: {expire_time}")

        label = cast_keccak(self.foundry, username)
        creation_raw = cast_call(
            self.foundry,
            self.ens_addresses["registrar"],
            "getCreationTime(bytes32)(uint256)",
            [label],
        )
        creation_time = int(creation_raw.strip().split()[0])
        expected_expire = creation_time + one_year_seconds
        assert expire_time == expected_expire, f"Expiration {expire_time} != creation {creation_time} + 1 year ({expected_expire})"

        with anvil_snapshot(self.foundry):
            half_year_seconds = 180 * 24 * 60 * 60
            cast_rpc(self.foundry, "evm_increaseTime", [half_year_seconds])
            cast_rpc(self.foundry, "evm_mine")
            logger.info("Advanced time by 180 days")

            expire_hex_after = backend.ens_service.expire_at(CHAIN_ID, username)
            expire_time_after = int(expire_hex_after, 16)
            assert expire_time_after == expire_time, f"Expiration changed after time advance: was {expire_time}, now {expire_time_after}"

    def test_ens_release(self, backend):
        public_key = backend.public_key
        username = random_ens_username()
        full_name = f"{username}.stateofus.eth"
        registrar = self.ens_addresses["registrar"]
        one_year_seconds = 365 * 24 * 60 * 60

        register_and_sync_ens_name(
            self.foundry,
            self.ens_addresses,
            username,
            constants.DEPLOYER_ACCOUNT.address,
            public_key,
        )
        logger.info(f"Registered {full_name}")

        backend.ens_service.add(CHAIN_ID, full_name)
        usernames = backend.ens_service.get_ens_usernames()
        assert any(u.get("username") == full_name for u in usernames), f"{full_name} not found in {usernames}"

        label = cast_keccak(self.foundry, username)
        with pytest.raises(RuntimeError):
            cast_send(self.foundry, registrar, "release(bytes32)", [label])
        logger.info("Early release correctly reverted")

        with anvil_snapshot(self.foundry):
            cast_rpc(self.foundry, "evm_increaseTime", [one_year_seconds + 1])
            cast_rpc(self.foundry, "evm_mine")
            logger.info("Advanced time past 365 days")

            cast_send(self.foundry, registrar, "release(bytes32)", [label])
            logger.info(f"Released {full_name}")

            sync_registry_to_well_known(self.foundry, self.ens_addresses["registry"], username)

            owner = backend.ens_service.owner_of(CHAIN_ID, full_name)
            assert owner == "0x0000000000000000000000000000000000000000", f"Owner should be zero after release: {owner}"

        backend.ens_service.remove(CHAIN_ID, full_name)

        usernames = backend.ens_service.get_ens_usernames() or []
        active = [u.get("username") for u in usernames if not u.get("removed")]
        assert full_name not in active, f"{full_name} should have been removed"


@pytest.mark.rpc
@pytest.mark.ens
class TestEnsRouterRegistration:

    @pytest.fixture()
    def backend(
        self,
        backend_recovered_profile,
        foundry_client,
        ens_addresses,
        multicall3_deployer,
    ):
        self.foundry = foundry_client
        self.ens_addresses = ens_addresses
        token_overrides = [
            {
                "symbol": "SNT",
                "name": "Status Network Token",
                "address": ens_addresses["token"],
                "decimals": 18,
            }
        ]
        self._ens_login_kwargs = {
            "token_overrides": token_overrides,
            "multicall_contract_address": multicall3_deployer.contract_address,
        }
        return backend_recovered_profile(
            name="ens_router_user",
            user=constants.user_1,
            **self._ens_login_kwargs,
        )

    def _relogin_ens_backend(self, backend):
        backend.login(backend.key_uid, backend.password)
        backend.wait_for_login()
        backend.wakuext_service.start_messenger()
        backend.wallet_service.start_wallet()

    def _wait_for_login_account_name(self, backend, expected, timeout=45):
        deadline = time.time() + timeout
        last = None
        while time.time() < deadline:
            last = _login_account_name(backend)
            self._relogin_ens_backend(backend)
            if last == expected:
                return last
            time.sleep(1)
        return last

    def test_ens_register_via_router(self, backend):
        """Register ENS name via wallet router (production flow used by status-app)."""
        username = random_ens_username()
        full_name = f"{username}.stateofus.eth"

        public_key = backend.public_key
        assert public_key, "Backend public key not available"

        price_hex = backend.ens_service.price(CHAIN_ID)
        assert price_hex, "ens_price returned empty"
        amount_in = f"0x{price_hex}"
        logger.info(f"ENS registration price: {amount_in}")

        token_address = self.ens_addresses["token"]
        cast_send(
            self.foundry,
            token_address,
            "generateTokens(address,uint256)",
            [constants.user_1.address, int(price_hex, 16)],
        )

        token_key = wallet_utils.get_token_key(CHAIN_ID, token_address)
        tx_result = wallet_utils.send_router_transaction(
            backend,
            uuid=str(uuid.uuid4()),
            sendType=1,  # ENSRegister
            addrFrom=constants.user_1.address,
            addrTo=constants.user_1.address,
            amountIn=amount_in,
            amountOut="0x0",
            tokenKey=token_key,
            tokenIDIsOwnerToken=False,
            toTokenKey=token_key,
            fromChainID=CHAIN_ID,
            toChainID=CHAIN_ID,
            gasFeeMode=1,
            username=username,
            publicKey=public_key,
        )
        logger.info(f"Router registration tx: {tx_result['tx_status']}")

        sync_registry_to_well_known(self.foundry, self.ens_addresses["registry"], username)

        resolved_pubkey = backend.ens_service.public_key_of(CHAIN_ID, full_name)
        assert resolved_pubkey, "ens_publicKeyOf returned empty after router registration"

        wait_for_saved_username(backend, full_name)

    def test_register_stays_pending_until_mined(self, backend):
        """An unconfirmed router registration is listed as pending and is not saved yet."""
        username = random_ens_username()
        full_name = f"{username}.stateofus.eth"

        public_key = backend.public_key
        assert public_key, "Backend public key not available"

        price_hex = backend.ens_service.price(CHAIN_ID)
        assert price_hex, "ens_price returned empty"
        amount_in = f"0x{price_hex}"

        token_address = self.ens_addresses["token"]
        cast_send(
            self.foundry,
            token_address,
            "generateTokens(address,uint256)",
            [constants.user_1.address, int(price_hex, 16)],
        )

        token_key = wallet_utils.get_token_key(CHAIN_ID, token_address)
        with anvil_manual_mine(self.foundry):
            sent_hashes = broadcast_router_transaction(
                backend,
                uuid=str(uuid.uuid4()),
                sendType=1,  # ENSRegister
                addrFrom=constants.user_1.address,
                addrTo=constants.user_1.address,
                amountIn=amount_in,
                amountOut="0x0",
                tokenKey=token_key,
                tokenIDIsOwnerToken=False,
                toTokenKey=token_key,
                fromChainID=CHAIN_ID,
                toChainID=CHAIN_ID,
                gasFeeMode=1,
                username=username,
                publicKey=public_key,
            )

            wait_for_pending_username(backend, full_name, present=True)
            saved = [u.get("username") for u in backend.ens_service.get_ens_usernames() or [] if not u.get("removed")]
            assert full_name not in saved

            wallet_utils.wait_for_router_terminal_status(
                backend,
                sent_hashes,
                timeout=60,
                mine_block=lambda: cast_rpc(self.foundry, "evm_mine"),
            )

        wait_for_saved_username(backend, full_name, timeout=30)
        wait_for_pending_username(backend, full_name, present=False)

    def test_connect_existing_name_via_router(self, backend):
        """Link an owned name that has no chat key to the profile (production connect flow)."""
        username = random_ens_username()
        full_name = f"{username}.stateofus.eth"
        no_chat_key = "0x04" + "0" * 128

        with anvil_lock():
            register_ens_name(
                self.foundry,
                self.ens_addresses,
                username,
                constants.user_1.address,
                no_chat_key,
            )
            sync_registry_to_well_known(self.foundry, self.ens_addresses["registry"], username)

        assert backend.ens_service.public_key_of(CHAIN_ID, full_name) == "", "a name without a chat key must resolve to no key"

        token_key = wallet_utils.get_token_key(CHAIN_ID, self.ens_addresses["token"])
        wallet_utils.send_router_transaction(
            backend,
            uuid=str(uuid.uuid4()),
            sendType=3,  # ENSSetPubKey
            addrFrom=constants.user_1.address,
            addrTo=constants.user_1.address,
            amountIn="0x0",
            amountOut="0x0",
            tokenKey=token_key,
            tokenIDIsOwnerToken=False,
            toTokenKey=token_key,
            fromChainID=CHAIN_ID,
            toChainID=CHAIN_ID,
            gasFeeMode=1,
            username=full_name,
            publicKey=backend.public_key,
        )

        resolved = backend.ens_service.public_key_of(CHAIN_ID, full_name)
        assert resolved == backend.public_key, f"chat key not linked: expected={backend.public_key}, got={resolved}"
        wait_for_saved_username(backend, full_name)

    def test_ens_release_via_router(self, backend):
        """Release ENS name via wallet router after registration period expires."""
        username = random_ens_username()
        full_name = f"{username}.stateofus.eth"
        one_year_seconds = 365 * 24 * 60 * 60

        public_key = backend.public_key
        assert public_key, "Backend public key not available"

        price_hex = backend.ens_service.price(CHAIN_ID)
        assert price_hex, "ens_price returned empty"
        amount_in = f"0x{price_hex}"

        token_address = self.ens_addresses["token"]
        cast_send(
            self.foundry,
            token_address,
            "generateTokens(address,uint256)",
            [constants.user_1.address, int(price_hex, 16)],
        )

        token_key = wallet_utils.get_token_key(CHAIN_ID, token_address)
        wallet_utils.send_router_transaction(
            backend,
            uuid=str(uuid.uuid4()),
            sendType=1,  # ENSRegister
            addrFrom=constants.user_1.address,
            addrTo=constants.user_1.address,
            amountIn=amount_in,
            amountOut="0x0",
            tokenKey=token_key,
            tokenIDIsOwnerToken=False,
            toTokenKey=token_key,
            fromChainID=CHAIN_ID,
            toChainID=CHAIN_ID,
            gasFeeMode=1,
            username=username,
            publicKey=public_key,
        )
        logger.info(f"Registered {full_name} via router")
        wait_for_saved_username(backend, full_name)

        sync_registry_to_well_known(self.foundry, self.ens_addresses["registry"], username)

        with anvil_snapshot(self.foundry):
            cast_rpc(self.foundry, "evm_increaseTime", [one_year_seconds + 1])
            cast_rpc(self.foundry, "evm_mine")
            logger.info("Advanced time past 365 days")

            wallet_utils.send_router_transaction(
                backend,
                uuid=str(uuid.uuid4()),
                sendType=2,  # ENSRelease
                addrFrom=constants.user_1.address,
                addrTo=constants.user_1.address,
                amountIn="0x0",
                amountOut="0x0",
                tokenKey=token_key,
                tokenIDIsOwnerToken=False,
                toTokenKey=token_key,
                fromChainID=CHAIN_ID,
                toChainID=CHAIN_ID,
                gasFeeMode=1,
                username=username,
            )
            logger.info(f"Released {full_name} via router")

            sync_registry_to_well_known(self.foundry, self.ens_addresses["registry"], username)

            owner = backend.ens_service.owner_of(CHAIN_ID, full_name)
            assert owner == "0x0000000000000000000000000000000000000000", f"Owner should be zero after release: {owner}"
            wait_for_saved_username(backend, full_name, saved=False)

    def test_link_status_normalizes_and_rejects_invalid_names(self, backend):
        wallet = messenger.wallet_address(backend)
        mixed = backend.ens_service.link_status(CHAIN_ID, "Alice.eth", backend.public_key, [wallet])
        assert mixed.get("name") == "alice.eth", mixed
        assert mixed.get("state") != "invalidName", mixed

        invalid = backend.ens_service.link_status(CHAIN_ID, "a b.eth", backend.public_key, [wallet])
        assert invalid.get("state") == "invalidName", invalid

        too_short = backend.ens_service.link_status(CHAIN_ID, "ab.stateofus.eth", backend.public_key, [wallet])
        assert too_short.get("state") == "notRegistrable", too_short
        assert too_short.get("reason") == "tooShort", too_short
        assert too_short.get("minLength"), too_short

        invalid_chars = backend.ens_service.link_status(CHAIN_ID, "a-bcd.stateofus.eth", backend.public_key, [wallet])
        assert invalid_chars.get("state") == "notRegistrable", invalid_chars
        assert invalid_chars.get("reason") == "invalidCharacters", invalid_chars

        address_like = backend.ens_service.link_status(CHAIN_ID, "0xabcdef123456.stateofus.eth", backend.public_key, [wallet])
        assert address_like.get("state") == "notRegistrable", address_like
        assert address_like.get("reason") == "addressLike", address_like

    def test_app_status_text_record_resolves_chat_key(self, backend):
        username = random_ens_username()
        full_name = f"{username}.stateofus.eth"
        no_chat_key = "0x04" + "0" * 128

        with anvil_lock():
            register_ens_name(
                self.foundry,
                self.ens_addresses,
                username,
                constants.DEPLOYER_ACCOUNT.address,
                no_chat_key,
            )
            sync_registry_to_well_known(self.foundry, self.ens_addresses["registry"], username)

        assert backend.ens_service.public_key_of(CHAIN_ID, full_name) == "", "a name without a chat key or app.status record must resolve to no key"

        namehash = cast_namehash(self.foundry, full_name)
        resolver = backend.ens_service.resolver(CHAIN_ID, full_name)
        assert resolver, "registered name has no resolver"
        with anvil_lock():
            cast_send(
                self.foundry,
                resolver,
                "setText(bytes32,string,string)",
                [namehash, "app.status", backend.public_key],
            )

        resolved = backend.ens_service.public_key_of(CHAIN_ID, full_name)
        assert resolved.lower() == backend.public_key.lower(), f"app.status text record did not resolve the chat key: {resolved}"

    def test_preferred_ens_name_updates_login_account_name(self, backend):
        username = random_ens_username()
        full_name = f"{username}.stateofus.eth"
        display_name = backend.settings_service.get_settings().get("display-name")
        assert display_name, "profile has no display name"

        register_and_sync_ens_name(
            self.foundry,
            self.ens_addresses,
            username,
            constants.DEPLOYER_ACCOUNT.address,
            backend.public_key,
        )
        backend.ens_service.add(CHAIN_ID, full_name)
        wait_for_saved_username(backend, full_name)
        backend.settings_service.save_setting("preferred-name", full_name)

        login_name = self._wait_for_login_account_name(backend, full_name)
        assert login_name == full_name, f"login account name stayed {login_name!r}, expected {full_name}"

        backend.ens_service.remove(CHAIN_ID, full_name)
        backend.settings_service.save_setting("preferred-name", "")
        login_restored = self._wait_for_login_account_name(backend, display_name)
        assert login_restored == display_name, f"login account name stayed {login_restored!r}, expected {display_name}"
