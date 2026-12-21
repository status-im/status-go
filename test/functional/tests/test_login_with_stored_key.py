import base64
import os
import re
import secrets
import time

import pytest
from web3 import Web3

from clients.api import ApiResponseError
from clients.signals import SignalType
from utils import fake

DEK_PATTERN = re.compile(r"[0-9a-f]{64}")


def _client_hash(secret):
    return "0x" + bytes(Web3.keccak(text=secret)).hex()


def _logged_forms(dek, password):
    key = bytes.fromhex(dek)
    return [
        ("the stored key", dek.lower(), False),
        ("the hash of the stored key", _client_hash(dek)[2:], False),
        ("the stored key in base64", base64.b64encode(key).decode(), True),
        ("the stored key as bytes", ",".join(str(b) for b in key), True),
        ("the password", password.lower(), False),
        ("the hash of the password", _client_hash(password)[2:], False),
    ]


def _wait_for_profile_logging(backend, profile_log_path):
    backend.wait_for_wakuext_ready(timeout=30)
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        backend.wakuext_service.log_test()
        path = backend.extract_data(profile_log_path)
        if path:
            with open(path) as f:
                if "test message" in f.read():
                    return
        time.sleep(1)
    pytest.fail("the login did not switch logging to the profile log within 30s")


def _login_with_stored_key(backend, dek):
    backend.logout()
    backend.login_with_dek(backend.key_uid, dek)
    return backend.wait_for_login()


@pytest.mark.rpc
class TestLoginWithStoredKey:
    @pytest.mark.spec("SC-RPWD-03")
    def test_stored_key_logs_in_without_the_password(self, backend_new_profile):
        backend = backend_new_profile("stored-key-login")
        public_key = backend.public_key
        dek = backend.export_profile_dek(backend.password)

        _login_with_stored_key(backend, dek)

        assert backend.settings_service.get_settings()["public-key"] == public_key

    @pytest.mark.spec("SC-RPWD-03")
    def test_wrong_stored_key_does_not_log_in(self, backend_new_profile):
        backend = backend_new_profile("stored-key-wrong")
        assert backend.export_profile_dek(backend.password), "The profile has no stored key to export"
        wrong_dek = secrets.token_hex(32)

        # A wrong key opens no database; other DEK-login errors mean the feature is broken.
        with pytest.raises(AssertionError, match="failed to open database"):
            _login_with_stored_key(backend, wrong_dek)

    @pytest.mark.spec("SC-RPWD-05")
    def test_stored_key_is_a_key_and_a_wrong_password_cannot_export_it(self, backend_new_profile):
        backend = backend_new_profile("stored-key-export")
        dek = backend.export_profile_dek(backend.password)

        assert DEK_PATTERN.fullmatch(dek)

        with pytest.raises(ApiResponseError, match="incorrect password provided"):
            backend.export_profile_dek(backend.password + "-wrong")

    @pytest.mark.spec("SC-RPWD-07")
    def test_stored_key_still_logs_in_after_a_password_change_without_rekey(self, backend_new_profile):
        backend = backend_new_profile("stored-key-password-change")
        dek = backend.export_profile_dek(backend.password)
        new_password = fake.profile_password(8)

        backend.change_database_password(backend.password, new_password)

        _login_with_stored_key(backend, dek)
        # After a stored-key login the session has no password cached, so the export unwraps the file.
        assert backend.export_profile_dek(new_password) == dek

    @pytest.mark.spec("SC-RPWD-07")
    @pytest.mark.asyncio
    async def test_stored_key_stops_working_after_a_password_change_with_rekey(self, async_backend_new_profile):
        async_backend = await async_backend_new_profile("stored-key-rekey")
        backend = async_backend.backend
        old_dek = backend.export_profile_dek(backend.password)
        new_password = fake.profile_password(8)

        backend.change_database_password(backend.password, new_password, rekey=True)
        signals = await async_backend.wait_for_signals_sequence(
            [
                SignalType.DB_REENCRYPTION_STARTED,
                SignalType.NODE_STOPPED,
                SignalType.DB_REENCRYPTION_FINISHED,
                SignalType.NODE_STARTED,
                SignalType.NODE_READY,
            ],
            timeout=120,
        )
        new_dek = backend.export_profile_dek(new_password)
        assert new_dek != old_dek

        backend.logout()
        signal = await async_backend.wait_for_signal(SignalType.NODE_STOPPED, timeout=60, check_buffer=True, after_seq=signals[-1].seq)

        backend.login_with_dek(backend.key_uid, old_dek)
        signal = await async_backend.wait_for_signal(SignalType.NODE_LOGIN, timeout=60, check_buffer=True, after_seq=signal.seq)
        assert "failed to open database" in (signal.raw["event"].get("error") or "")

        backend.login_with_dek(backend.key_uid, new_dek)
        signal = await async_backend.wait_for_signal(SignalType.NODE_LOGIN, timeout=60, check_buffer=True, after_seq=signal.seq)
        assert not signal.raw["event"].get("error")

    @pytest.mark.spec("SC-RPWD-08")
    def test_password_and_stored_key_are_not_logged(self, backend_new_profile):
        backend = backend_new_profile("stored-key-logs")
        if not backend.container:
            pytest.skip("needs a status-backend container, to read its logs")
        dek = backend.export_profile_dek(backend.password)
        _login_with_stored_key(backend, dek)

        key_uid = backend.key_uid
        profile_log = f"{key_uid[:4]}..{key_uid[-4:]}.log"
        _wait_for_profile_logging(backend, os.path.join(backend.data_dir, profile_log))

        logs = {"container log": backend.container.container.logs().decode()}
        for name in ("api.log", "pre_login.log", profile_log):
            path = backend.extract_data(os.path.join(backend.data_dir, name))
            assert path, f"{name} not found"
            with open(path) as f:
                logs[name] = f.read()

        assert "exportProfileDEK" in logs["api.log"] and "loginAccount" in logs["api.log"]
        assert "status-backend started" in logs["container log"]

        forms = _logged_forms(dek, backend.password)
        for name, log in logs.items():
            assert log, f"{name} is empty"
            for secret, value, case_sensitive in forms:
                found = value in log if case_sensitive else value in log.lower()
                assert not found, f"{name} contains {secret}"

    @pytest.mark.spec("SC-RPWD-10")
    def test_pairing_does_not_accept_the_stored_key_as_the_password(self, backend_new_profile):
        backend = backend_new_profile("stored-key-pairing")
        dek = backend.export_profile_dek(backend.password)

        assert backend.get_connection_string_for_bootstrapping_another_device().startswith("cs")
        for credential in (dek, _client_hash(dek)):
            response = backend.get_connection_string_for_bootstrapping_another_device(password=credential)
            assert "invalid key-encryption key" in response
