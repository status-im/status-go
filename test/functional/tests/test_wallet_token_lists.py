import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from utils import fake
from utils.config import Config

TOKEN_LIST_HOSTS = {"prod.market.status.im", "tokens.uniswap.org"}
REFRESH_INTERVALS = {"tokens_lists_auto_refresh_interval": 3, "tokens_lists_auto_refresh_check_interval": 1}
FIRST_REQUEST_TIMEOUT = 30
QUIET_WINDOW = 15
CATALOGUE_TIMEOUT = 45
CATALOGUE_STABLE_FOR = 5


class _ConnectRecorder(BaseHTTPRequestHandler):
    hosts: list[str] = []

    def do_CONNECT(self):
        _ConnectRecorder.hosts.append(self.path.rsplit(":", 1)[0])
        self.send_error(502)

    def log_message(self, format, *args):
        return


class _Egress:
    def __init__(self, port):
        self.port = port

    def hosts(self):
        return list(_ConnectRecorder.hosts)

    def settled_count(self, quiet=2):
        """Number of requests once none has arrived for `quiet` seconds: a request sent before logout lands first."""
        count, since = len(self.hosts()), time.monotonic()
        while time.monotonic() - since < quiet:
            time.sleep(0.2)
            if len(self.hosts()) != count:
                count, since = len(self.hosts()), time.monotonic()
        return count

    def token_list_requests(self, since=0):
        return [host for host in self.hosts()[since:] if host in TOKEN_LIST_HOSTS]

    def wait_for_token_list_request(self):
        deadline = time.monotonic() + FIRST_REQUEST_TIMEOUT
        while time.monotonic() < deadline:
            if self.token_list_requests():
                return
            time.sleep(0.2)
        pytest.fail(f"no token list request within {FIRST_REQUEST_TIMEOUT}s; hosts requested: {sorted(set(self.hosts()))}")


@pytest.fixture
def egress():
    _ConnectRecorder.hosts = []
    server = ThreadingHTTPServer(("0.0.0.0", 0), _ConnectRecorder)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield _Egress(server.server_address[1])
    finally:
        server.shutdown()
        thread.join(timeout=5)


def _catalogue(backend):
    return {
        token_list["id"]: frozenset(
            (token["chainId"], token["address"].lower(), token["name"], token["symbol"], token["decimals"], token.get("crossChainId"))
            for token in token_list["tokens"]
        )
        for token_list in backend.wallet_service.get_all_token_lists()
    }


def _loaded_catalogue(backend):
    deadline = time.monotonic() + CATALOGUE_TIMEOUT
    previous, unchanged_since = None, time.monotonic()
    while time.monotonic() < deadline:
        current = _catalogue(backend)
        if current != previous:
            previous, unchanged_since = current, time.monotonic()
        elif any(current.values()) and time.monotonic() - unchanged_since >= CATALOGUE_STABLE_FOR:
            return current
        time.sleep(0.5)
    pytest.fail(f"the token catalogue did not load and stay unchanged for {CATALOGUE_STABLE_FOR}s within {CATALOGUE_TIMEOUT}s")


def _login(backend, **kwargs):
    backend.login(backend.key_uid, backend.password, **kwargs)
    backend.wait_for_login()
    backend.wallet_service.start_wallet()


def _relogin(backend, **kwargs):
    backend.logout()
    _login(backend, **kwargs)


@pytest.fixture
def profile(backend_factory, egress):
    if Config.status_backend_urls:
        pytest.skip("needs a status-backend container, to route its HTTPS requests through the recorder")

    def create(**kwargs):
        backend = backend_factory("token-lists", extra_env={"HTTPS_PROXY": f"http://host.docker.internal:{egress.port}"})
        backend.init_status_backend()
        backend.create_account_and_login(password=fake.profile_password(), **kwargs)
        backend.wait_for_login()
        backend.wallet_service.start_wallet()
        return backend

    return create


@pytest.mark.rpc
@pytest.mark.wallet
class TestTokenListsAfterRelogin:
    @pytest.mark.spec("SC-TCAT-10")
    def test_token_lists_load_after_logout_and_login(self, profile):
        backend = profile()
        _loaded_catalogue(backend)

        # LoginAccount takes no network override, so only the later logins share one set of networks.
        _relogin(backend)
        second_login = _loaded_catalogue(backend)
        assert second_login.get("status")

        _relogin(backend)
        assert _loaded_catalogue(backend) == second_login


@pytest.mark.rpc
@pytest.mark.wallet
class TestTokenListRefreshRequests:
    @pytest.mark.spec("SC-TCAT-12")
    def test_auto_refresh_requests_token_lists(self, profile, egress):
        profile(auto_refresh_tokens_enabled=True, **REFRESH_INTERVALS)
        egress.wait_for_token_list_request()

    @pytest.mark.spec("SC-TCAT-13")
    def test_no_token_list_request_with_thirdparty_services_off(self, profile, egress):
        backend = profile(auto_refresh_tokens_enabled=True, thirdparty_services_enabled=False, **REFRESH_INTERVALS)
        assert backend.settings_service.thirdparty_services_enabled() is False

        # A loaded catalogue means the token manager has started and would have scheduled a refresh.
        _loaded_catalogue(backend)
        time.sleep(QUIET_WINDOW)
        assert egress.token_list_requests() == []

    @pytest.mark.spec("SC-TCAT-14")
    def test_no_token_list_request_after_auto_refresh_is_turned_off_and_relogin(self, profile, egress):
        backend = profile(auto_refresh_tokens_enabled=True, **REFRESH_INTERVALS)
        egress.wait_for_token_list_request()

        backend.settings_service.save_setting("auto-refresh-tokens-enabled", False)
        backend.logout()
        seen = egress.settled_count()
        _login(backend, **REFRESH_INTERVALS)

        _loaded_catalogue(backend)
        time.sleep(QUIET_WINDOW)
        assert egress.token_list_requests(since=seen) == []
