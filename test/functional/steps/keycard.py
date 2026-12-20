import hashlib
import os
import re

from eth_account import Account
from eth_account.hdaccount import key_from_seed, seed_from_mnemonic
from eth_keys.datatypes import PrivateKey, PublicKey

PATH_EIP1581_CHAT = "m/43'/60'/1581'/0'/0"
PATH_EIP1581_ENCRYPTION = "m/43'/60'/1581'/1'/0"
PATH_DEFAULT_WALLET = "m/44'/60'/0'/0/0"

KEYCARD_UID = "mock-keycard-uid"
KEYCARD_PAIRING_SECURE_CHANNEL_V2 = "secure-channel-v2"
KEYPAIR_FIELDS = ("key-uid", "type", "name", "derived-from", "xpub")

Account.enable_unaudited_hdwallet_features()


def derive_keycard_password(backend, mnemonic: str) -> str:
    derived = backend.wallet_service.get_derived_addresses_for_mnemonic(mnemonic, [PATH_EIP1581_ENCRYPTION])
    return derived[0]["public-key"]


def derive_chat_private_key(mnemonic: str) -> str:
    return Account.from_mnemonic(mnemonic, account_path=PATH_EIP1581_CHAT).key.hex()


def derive_chat_address(mnemonic: str) -> str:
    return Account.from_mnemonic(mnemonic, account_path=PATH_EIP1581_CHAT).address.lower()


def _key_at(mnemonic: str, path: str) -> PrivateKey:
    return PrivateKey(key_from_seed(seed_from_mnemonic(mnemonic, ""), path))


def _uncompressed_hex(public_key: PublicKey) -> str:
    return "0x04" + public_key.to_bytes().hex()


def card_keys_of(mnemonic: str) -> dict:
    """The keys a card loaded with this seed phrase holds, derived here with BIP-32 and EIP-1581 so that
    no status-go code is the oracle. The key UID is the SHA-256 of the master public key."""
    master = _key_at(mnemonic, "m")
    chat = _key_at(mnemonic, PATH_EIP1581_CHAT)
    return {
        "key_uid": "0x" + hashlib.sha256(bytes.fromhex(_uncompressed_hex(master.public_key)[2:])).hexdigest(),
        "master_address": master.public_key.to_checksum_address().lower(),
        "chat_private_key": chat.to_hex(),
        "chat_address": chat.public_key.to_checksum_address().lower(),
        "wallet_address": _key_at(mnemonic, PATH_DEFAULT_WALLET).public_key.to_checksum_address().lower(),
        "encryption_public_key": _uncompressed_hex(_key_at(mnemonic, PATH_EIP1581_ENCRYPTION).public_key),
    }


def assert_keystore_state(backend, addresses, password: str, present: bool):
    for address in addresses:
        resp = backend.accounts_service.verify_keystore_file_for_account(address, password)
        expectation = "a keystore file" if present else "no keystore file"
        assert resp is present, f"Expected {expectation} for {address} with password {password!r}"


def keystore_file_addresses(backend) -> set:
    """Lower-case addresses, without 0x, of every key file under the backend's keystore folder, read from the files.
    Fails if the folder does not exist, so a wrong path cannot pass as "no files"."""
    root = f"{backend.data_dir}/keystore"
    if backend.container:
        text = backend.container_exec(f'test -d "{root}" && find "{root}" -type f -exec cat {{}} +')
    else:
        assert os.path.isdir(root), f"Expected the keystore folder {root}"
        text = ""
        for folder, _, files in os.walk(root):
            for name in files:
                with open(os.path.join(folder, name), encoding="utf-8", errors="replace") as f:
                    text += f.read()
    return {a.lower() for a in re.findall(r'"address"\s*:\s*"(?:0x)?([0-9a-fA-F]{40})"', text)}


def assert_no_key_files_on_disk(backend):
    """The backend holds only the keycard profile under test, so no key file of any address may exist: this also
    covers a file that does not decrypt with the card's key, which verifyKeystoreFileForAccount reports as absent."""
    on_disk = keystore_file_addresses(backend)
    assert not on_disk, f"Expected no keystore file on disk for a keycard profile, found files for {sorted(on_disk)}"


def mock_pairing(key_uid, suffix=""):
    return f"mock-pairing-{key_uid[:8]}{suffix}"


def keypair_addresses(keypair):
    return [a["address"] for a in keypair["accounts"]] + [keypair["derived-from"]]


def account_shape(keypair):
    return sorted((a["address"], a["path"], a["wallet"], a["chat"]) for a in keypair["accounts"])


def keycard_pairing_of(accounts, key_uid):
    entry = next((a for a in accounts if a.get("key-uid") == key_uid), None)
    assert entry is not None, f"Expected InitializeApplication to list the account {key_uid}"
    return entry.get("keycard-pairing", "")


def fresh_profile_keypair(backend):
    keypair = backend.accounts_service.get_keypair_by_key_uid(backend.key_uid)
    assert keypair["type"] == "profile"
    assert keypair.get("cold-wallet", "") == "", "Expected a fresh profile keypair to not be on a cold wallet"
    assert keypair.get("xpub", "").startswith("xpub"), "Expected a fresh profile keypair to carry its wallet xpub"
    assert keypair["derived-from"], "Expected the profile keypair to carry its master address"
    return keypair
