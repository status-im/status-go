import json

import pytest
from eth_account import Account
from eth_hash.auto import keccak

from clients.signals import SignalType
from resources.constants import COLD_WALLET_TYPE_STATUS_KEYCARD, user_1, user_mnemonic_12
from steps.keycard import (
    KEYCARD_PAIRING_SECURE_CHANNEL_V2,
    assert_keystore_state,
    card_keys_of,
    keycard_pairing_of,
    keypair_addresses,
    keystore_file_addresses,
)

KEYCARD_INSTANCE_UID = "mock-keycard-instance-uid"
KEYCARD_PAIRING_FROM_FILE = "mock-keycard-pairing-from-file"
# The app sends the hash of an empty password for a keycard profile (hashPassword("")); status-go then uses
# the card's encryption public key as the database password.
APP_KEYCARD_PASSWORD = "0x" + keccak(b"").hex()


@pytest.mark.rpc
class TestKeycardProfileFromSeedPhrase:
    """The app loads a seed phrase onto a card, then sends RestoreAccountAndLogin with the seed phrase and the
    card's instance UID: for a new profile (new or existing seed phrase) and for a restored one."""

    @pytest.fixture()
    def backend(self, backend_factory):
        backend = backend_factory("keycard-seed")
        backend.init_status_backend()
        return backend

    @staticmethod
    def _load_onto_card_and_login(backend, mnemonic, keycard_secure_channel_v2):
        with backend.expect_signal(SignalType.NODE_LOGIN, timeout=60) as exp:
            backend.restore_account_onto_keycard_and_login(
                mnemonic,
                KEYCARD_INSTANCE_UID,
                APP_KEYCARD_PASSWORD,
                keycard_secure_channel_v2=keycard_secure_channel_v2,
            )
        return exp.result["event"]

    @staticmethod
    def _log_in_again_with_the_card(backend, card):
        # The app opens the card with the stored pairing and passes status-go the keys it reads.
        # status-go never talks to the card, so this logs in with those keys directly: the checks
        # after it show the backend keeps the pairing the app needs, not that the app can use it.
        backend.logout()
        with backend.expect_signal(SignalType.NODE_LOGIN, timeout=60) as exp:
            backend.login_with_keycard(card["key_uid"], card["encryption_public_key"], card["chat_private_key"])
        return exp.result["event"]

    @pytest.mark.spec("SC-APLT-07")
    @pytest.mark.parametrize("seed_phrase", ["new", "existing"])
    def test_create_profile_on_a_blank_secure_channel_v2_card_logs_in(self, backend, seed_phrase):
        mnemonic = Account.create_with_mnemonic()[1] if seed_phrase == "new" else user_1.passphrase
        card = card_keys_of(mnemonic)

        created = self._load_onto_card_and_login(backend, mnemonic, keycard_secure_channel_v2=True)
        assert not created.get("error"), f"Expected the profile to be created on the applet 4.x card, got: {created.get('error')}"
        assert created["account"]["key-uid"] == card["key_uid"], "Expected the new profile to be the key pair on the card"

        keypair = backend.accounts_service.get_keypair_by_key_uid(card["key_uid"])
        assert keypair["cold-wallet"] == COLD_WALLET_TYPE_STATUS_KEYCARD, "Expected the profile key pair to be on a Keycard"
        # The keys stay on the card: none of the key pair's accounts gets a local keystore file.
        assert_keystore_state(backend, keypair_addresses(keypair), card["encryption_public_key"], present=False)
        # The card's own addresses come from the seed phrase, so a wrong key pair answer cannot hide a key file.
        card_addresses = [card["master_address"], card["chat_address"], card["wallet_address"]] + keypair_addresses(keypair)
        on_card = {a.lower().removeprefix("0x") for a in card_addresses}
        on_disk = on_card & keystore_file_addresses(backend)
        assert not on_disk, f"Expected no keystore file on disk for the card's accounts, found {sorted(on_disk)}"

        login = self._log_in_again_with_the_card(backend, card)
        assert not login.get("error"), f"Expected the new profile to log in with the card, got: {login.get('error')}"

        assert (
            keycard_pairing_of(backend.reinit_and_get_accounts(), card["key_uid"]) == KEYCARD_PAIRING_SECURE_CHANNEL_V2
        ), "Expected the profile stored as a Keycard profile without pairing"

    @pytest.mark.spec("SC-APLT-09")
    def test_restore_profile_from_seed_phrase_onto_a_secure_channel_v2_card(self, backend):
        card = card_keys_of(user_1.passphrase)

        restored = self._load_onto_card_and_login(backend, user_1.passphrase, keycard_secure_channel_v2=True)
        assert not restored.get("error"), f"Expected the profile to be restored onto the applet 4.x card, got: {restored.get('error')}"
        assert restored["account"]["key-uid"] == card["key_uid"], "Expected the restored profile to keep the key UID of its seed phrase"

        keypair = backend.accounts_service.get_keypair_by_key_uid(card["key_uid"])
        assert keypair["cold-wallet"] == COLD_WALLET_TYPE_STATUS_KEYCARD, "Expected the restored key pair to be on a Keycard"
        assert_keystore_state(backend, keypair_addresses(keypair), card["encryption_public_key"], present=False)
        # The card's own addresses come from the seed phrase, so a wrong key pair answer cannot hide a key file.
        card_addresses = [card["master_address"], card["chat_address"], card["wallet_address"]] + keypair_addresses(keypair)
        on_card = {a.lower().removeprefix("0x") for a in card_addresses}
        on_disk = on_card & keystore_file_addresses(backend)
        assert not on_disk, f"Expected no keystore file on disk for the card's accounts, found {sorted(on_disk)}"
        assert keypair["derived-from"].lower() == card["master_address"], "Expected the master address of the seed phrase"
        assert keypair["xpub"] == user_1.wallet_xpub, "Expected the wallet xpub of the seed phrase"
        addresses = {a["address"].lower() for a in keypair["accounts"]}
        assert user_1.address.lower() in addresses, "Expected the default wallet account of the seed phrase to be restored"
        assert card["chat_address"] in addresses, "Expected the chat account of the seed phrase to be restored"

        login = self._log_in_again_with_the_card(backend, card)
        assert not login.get("error"), f"Expected the restored profile to log in with the card, got: {login.get('error')}"

        assert (
            keycard_pairing_of(backend.reinit_and_get_accounts(), card["key_uid"]) == KEYCARD_PAIRING_SECURE_CHANNEL_V2
        ), "Expected the restored profile stored as a Keycard profile without pairing"

    @pytest.mark.spec("SC-APLT-20")
    def test_profile_on_a_paired_card_stores_the_pairing_from_the_pairings_file_and_keeps_it_after_login(self, backend, tmp_path):
        # An applet 3.x card: the app's keycard library has written the pairing to <data dir>/keycard/pairings.json.
        pairings = tmp_path / "pairings.json"
        pairings.write_text(json.dumps({KEYCARD_INSTANCE_UID: {"key": KEYCARD_PAIRING_FROM_FILE, "index": 1}}))
        pairings.chmod(0o644)
        keycard_dir = f"{backend.data_dir}/keycard"
        # A container copy goes into the directory; a local copy needs the full file name.
        backend.import_data(str(pairings), keycard_dir if backend.container else f"{keycard_dir}/pairings.json")
        card = card_keys_of(user_mnemonic_12.passphrase)

        created = self._load_onto_card_and_login(backend, user_mnemonic_12.passphrase, keycard_secure_channel_v2=False)
        assert not created.get("error"), f"Expected the profile to be created on the applet 3.x card, got: {created.get('error')}"
        assert (
            keycard_pairing_of(backend.reinit_and_get_accounts(), card["key_uid"]) == KEYCARD_PAIRING_FROM_FILE
        ), "Expected the card's pairing from the pairings file to be stored with the profile"

        login = self._log_in_again_with_the_card(backend, card)
        assert not login.get("error"), f"Expected the paired profile to log in with the card, got: {login.get('error')}"

        assert (
            keycard_pairing_of(backend.reinit_and_get_accounts(), card["key_uid"]) == KEYCARD_PAIRING_FROM_FILE
        ), "Expected the stored pairing to be kept after the login"
