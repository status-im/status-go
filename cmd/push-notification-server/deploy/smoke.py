#!/usr/bin/env python3
"""Checks that a push notification server accepts registrations.

Starts status-backend, creates a throwaway account on the given Waku fleet with
the server as its only push server, registers a fake device token, waits until
the server confirms the registration over Waku, then unregisters.
Exits with 0 on success and 1 on failure.

Environment:
  PUSH_SERVER_PUBLIC_KEY  server public key, hex, 04...
  WAKU_FLEET              fleet shared with the server (default status.prod)
  SMOKE_TIMEOUT           seconds to wait for the confirmation (default 180)
"""

import json
import os
import secrets
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

BACKEND = "http://127.0.0.1:3333"
APN_TOKEN = 1
APN_TOPIC = "im.status.ethereum"


def log(message):
    print(f"[smoke] {message}", flush=True)


def fail(message):
    log(f"FAIL: {message}")
    sys.exit(1)


def post(path, body, timeout=60):
    request = urllib.request.Request(
        BACKEND + path,
        data=json.dumps(body).encode(),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(request, timeout=timeout) as response:
        raw = response.read()
    return json.loads(raw) if raw else {}


def call(method, body):
    response = post(f"/statusgo/{method}", body)
    if response.get("error"):
        raise RuntimeError(f"{method}: {response['error']}")
    return response


def rpc(method, params=None):
    response = post("/statusgo/CallRPC", {"jsonrpc": "2.0", "id": 1, "method": method, "params": params or []})
    if response.get("error"):
        raise RuntimeError(f"{method}: {response['error']}")
    return response.get("result")


def wait_until(what, check, timeout, interval=2):
    deadline = time.monotonic() + timeout
    last_error = None
    while time.monotonic() < deadline:
        try:
            result = check()
            if result:
                return result
        except (RuntimeError, urllib.error.URLError, ConnectionError) as e:
            last_error = e
        time.sleep(interval)
    fail(f"{what} within {timeout}s" + (f" (last error: {last_error})" if last_error else ""))


def normalize_key(key):
    key = key.strip().lower()
    return key[2:] if key.startswith("0x") else key


def main():
    server_key = normalize_key(os.environ.get("PUSH_SERVER_PUBLIC_KEY", ""))
    if len(server_key) != 130 or not server_key.startswith("04"):
        fail("PUSH_SERVER_PUBLIC_KEY must be 130 hex characters starting with 04")
    fleet = os.environ.get("WAKU_FLEET", "status.prod")
    timeout = int(os.environ.get("SMOKE_TIMEOUT", "180"))

    data_dir = tempfile.mkdtemp(prefix="pn-smoke-")
    push_fleet = os.path.join(data_dir, "push-fleet.json")
    with open(push_fleet, "w") as f:
        json.dump([server_key], f)

    backend = subprocess.Popen(
        ["status-backend", "--address", "127.0.0.1:3333"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    try:
        run(server_key, fleet, timeout, data_dir, push_fleet)
    finally:
        backend.terminate()
        try:
            backend.wait(timeout=10)
        except subprocess.TimeoutExpired:
            backend.kill()


def run(server_key, fleet, timeout, data_dir, push_fleet):
    log(f"server {server_key[:12]}…{server_key[-8:]} on fleet {fleet}")

    wait_until("status-backend did not start", lambda: post("/health", {}, timeout=5) is not None, 30, 1)

    call("InitializeApplication", {"dataDir": data_dir, "pushFleetsConfigFilePath": push_fleet})
    call(
        "CreateAccountAndLogin",
        {
            "rootDataDir": data_dir,
            "displayName": "pn-smoke",
            "password": secrets.token_hex(16),
            "customizationColor": "primary",
            "wakuV2Fleet": fleet,
        },
    )
    log("throwaway account created, waiting for login")

    def messenger_started():
        try:
            rpc("wakuext_startMessenger")
        except RuntimeError as e:
            if "already" not in str(e).lower():
                raise
        return True

    wait_until("messenger did not start", messenger_started, 90)

    servers = rpc("wakuext_getPushNotificationsServers") or []
    if servers:
        fail(f"account already has push servers: {servers}")

    token = "smoke-" + secrets.token_hex(16)
    rpc("wakuext_registerForPushNotifications", [token, APN_TOPIC, APN_TOKEN])
    log("registration sent, waiting for the server to confirm")

    def registered():
        for server in rpc("wakuext_getPushNotificationsServers") or []:
            if normalize_key(server.get("publicKey", "")) == server_key and server.get("registered"):
                return server
        return None

    started = time.monotonic()
    wait_until("the server did not confirm the registration", registered, timeout)
    log(f"server confirmed the registration in {time.monotonic() - started:.0f}s")

    try:
        rpc("wakuext_unregisterFromPushNotifications")
        log("unregistered")
    except RuntimeError as e:
        log(f"warning: unregistering failed: {e}")

    log("OK")


if __name__ == "__main__":
    main()
