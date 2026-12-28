import pytest

from utils import fake
from utils.config import Config

ZKSYNC_TESTNET_CHAIN_ID = 312
ZKSYNC_SEPOLIA_CHAIN_ID = 300


def _chain_ids(chains):
    ids = set()
    for entry in chains or []:
        if not isinstance(entry, dict):
            continue
        if entry.get("chainId") is not None:
            ids.add(int(entry["chainId"]))
        for key in ("Prod", "Test"):
            network = entry.get(key)
            if isinstance(network, dict) and network.get("chainId") is not None:
                ids.add(int(network["chainId"]))
    return ids


@pytest.mark.rpc
@pytest.mark.wallet
def test_login_default_networks_include_zksync_testnet(backend_factory):
    previous = Config.disable_override_networks
    Config.disable_override_networks = True
    backend = None
    try:
        backend = backend_factory("default_networks")
        backend.init_status_backend()
        backend.create_account_and_login(password=fake.profile_password())
        backend.wait_for_login()

        chain_ids = _chain_ids(backend.networks_service.get_ethereum_chains())
        assert ZKSYNC_TESTNET_CHAIN_ID in chain_ids, f"ZKsync Testnet missing from {sorted(chain_ids)}"
        assert ZKSYNC_SEPOLIA_CHAIN_ID not in chain_ids, f"zkSync Sepolia still present in {sorted(chain_ids)}"
    finally:
        Config.disable_override_networks = previous
        if backend is not None:
            try:
                backend.logout(timeout=10)
            except Exception:
                pass
