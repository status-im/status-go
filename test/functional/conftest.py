import logging
import os
import zlib
from typing import Iterator

from utils.config import Config


def pytest_addoption(parser):
    parser.addoption(
        "--status_backend_url",
        action="append",
        help="",
        default=None,
    )
    parser.addoption(
        "--anvil-url", action="store", help="URL of the Anvil node to use. Default: http://anvil:8545 (docker container)", default="http://anvil:8545"
    )
    parser.addoption(
        "--password",
        action="store",
        help="",
        default="Strong12345",
    )
    parser.addoption(
        "--docker_project_name",
        action="store",
        help="",
        default="functional",
    )
    parser.addoption(
        "--docker-image",
        action="store",
        help="status-go docker image name to use, defaults to current git commit",
        default="",
    )
    parser.addoption(
        "--peer-docker-image",
        action="append",
        help="status-go image for the OTHER (peer) chat participant in cross-version "
        "compatibility tests. Repeatable; each value adds one peer version to run against. "
        "Empty => use --docker-image (vut<->vut).",
        default=None,
    )
    parser.addoption(
        "--coverage_dir",
        action="store",
        help="",
        default=None,
    )
    parser.addoption(
        "--logs-dir",
        action="store",
        help="Path to a directory where containers logs will be saved",
        default="",
    )
    parser.addoption(
        "--benchmark-results-dir",
        action="store",
        help="Path to a directory where benchmarks results will be saved",
        default="./.results/benchmarks/",
    )
    parser.addoption(
        "--logout",
        action="store_true",
        help="When set, will automatically call Logout() before InitializeApplication()",
        default=False,
    )
    parser.addoption(
        "--waku-fleets-config",
        action="store",
        help="Path to a local JSON file with Waku fleets configuration. Default value is a path to config in Docker to run 2 local waku nodes",
        default="/usr/status-user/config/wakufleetconfig.json",
    )
    parser.addoption(
        "--waku-fleet",
        action="store",
        help="Waku fleet to be used. Default: --waku-fleet=status-go.test",
        default="status-go.test",
    )
    parser.addoption(
        "--push-fleets-config",
        action="store",
        help="Path to a local JSON file with Push Notifications fleets configuration. Default value is a path to config in Docker to run 1 pn-server",
        default="/static/configs/pushfleetconfig.json",
    )
    parser.addoption(
        "--disable-override-networks",
        action="store_true",
        help="When set, will disable overriding the networks to use Anvil and use default status-backend networks",
        default=False,
    )
    parser.addoption(
        "--light-client-full-peers",
        action="store",
        type=int,
        help="Filter peers (full clients or boot nodes) a light client needs in test_discovery. Default: all full clients",
        default=os.environ.get("FUNCTIONAL_TESTS_LIGHT_CLIENT_FULL_PEERS") or None,
    )
    parser.addoption(
        "--messaging-backend",
        action="store",
        choices=["", "go-waku", "logos-delivery"],
        help="Messaging backend passed to InitializeApplication. Default: the backend of the build",
        default=os.environ.get("FUNCTIONAL_TESTS_MESSAGING_BACKEND", ""),
    )


def _status_backend_url_generator(urls) -> Iterator[str]:
    for url in urls:
        yield url


def pytest_configure(config):
    status_backend_urls = config.getoption("--status_backend_url")
    Config.status_backend_urls = _status_backend_url_generator(status_backend_urls) if status_backend_urls else None
    Config.anvil_url = config.getoption("--anvil-url")
    Config.password = config.getoption("--password")
    Config.docker_project_name = config.getoption("--docker_project_name")
    Config.docker_image = config.getoption("--docker-image")
    Config.peer_docker_images = config.getoption("--peer-docker-image") or []
    Config.coverage_dir = config.getoption("--coverage_dir")
    Config.logs_dir = config.getoption("--logs-dir")
    Config.benchmark_results_dir = config.getoption("--benchmark-results-dir")
    Config.logout = config.getoption("--logout")
    Config.waku_fleets_config = config.getoption("--waku-fleets-config")
    Config.waku_fleet = config.getoption("--waku-fleet")
    Config.push_fleets_config = config.getoption("--push-fleets-config")
    Config.disable_override_networks = config.getoption("--disable-override-networks")
    Config.light_client_full_peers = config.getoption("--light-client-full-peers")
    Config.messaging_backend = config.getoption("--messaging-backend")
    Config.base_dir = os.path.dirname(os.path.abspath(__file__))  # schemas directory


def pytest_collection_modifyitems(config, items):
    """FUNCTIONAL_TESTS_SHARD=<i>/<n> keeps one n-th of the tests, so CI can spread a run over machines."""
    shard = os.environ.get("FUNCTIONAL_TESTS_SHARD")
    if not shard:
        return
    index, total = (int(part) for part in shard.split("/"))
    if not 1 <= index <= total:
        raise ValueError(f"FUNCTIONAL_TESTS_SHARD={shard}: expected <i>/<n> with 1 <= i <= n")
    selected, deselected = [], []
    for item in items:
        # crc32 is the same in every process, unlike hash(), so all xdist workers agree.
        mine = zlib.crc32(item.nodeid.encode()) % total == index - 1
        (selected if mine else deselected).append(item)
    config.hook.pytest_deselected(items=deselected)
    items[:] = selected


def pytest_report_header(config):
    return [
        f"docker image: {Config.docker_image}",
        f"peer docker images: {Config.peer_docker_images or '(same as docker image)'}",
        f"waku fleets config file: {config.option.waku_fleets_config}",
        f"waku fleet: {config.option.waku_fleet}",
        f"push fleets config file: {config.option.push_fleets_config}",
        f"disable override networks: {config.option.disable_override_networks}",
    ]


class SecretRedactingFilter(logging.Filter):
    secrets = []
    placeholder = "***"

    def __init__(self):
        env_vars = [
            "STATUS_BUILD_PROXY_USER",
            "STATUS_BUILD_PROXY_PASSWORD",
            "STATUS_BUILD_INFURA_TOKEN",
            "STATUS_BUILD_INFURA_SECRET",
            "STATUS_BUILD_POKT_TOKEN",
        ]
        for env_var in env_vars:
            if env_var in os.environ:
                self.secrets.append(os.environ[env_var])
        super().__init__()

    def redact(self, message):
        for secret in self.secrets:
            if secret:
                message = message.replace(secret, self.placeholder)
        return message

    def filter(self, record):
        if isinstance(record.msg, str):
            if record.args:
                record.msg = self.redact(record.getMessage())
                record.args = ()
            else:
                record.msg = self.redact(record.msg)

        return True


logging.basicConfig(level=logging.DEBUG)
logger = logging.getLogger()
logger.addFilter(SecretRedactingFilter())

logging.getLogger("websocket").setLevel(logging.ERROR)
