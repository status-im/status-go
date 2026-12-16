# push-notification-server

Wakes up Status mobile apps when a message arrives for them.

The server is a regular Waku node with a fixed identity key. A Status client
registers its device token with the server over Waku. When someone sends that
client a message, the sender asks the server to notify it, and the server forwards
the notification to [gorush](https://github.com/appleboy/gorush), which delivers
it through Apple (APNs) and Google (FCM).

The server holds no Apple or Google credentials: those live in gorush.

## How clients find it

Clients don't use an IP address or a domain name. They know the server only by
its **public key** and reach it through the Waku network.

- The app ships the public keys of the default servers in
  [`params/cluster.go`](../../params/cluster.go) (`defaultPushNotificationServers`).
- A client registers with up to 3 of them.
- A client can add a server by key with the `wakuext_addPushNotificationsServer` RPC.

A server is identified by its key, not by the machine it runs on: moving the key
to another machine moves the server.

## Status's own servers

Status runs its servers with Ansible in
[status-im/infra-push-notify](https://github.com/status-im/infra-push-notify): one
host per data center, each with its own gorush and push server, keys in Vault. The
[docker compose project](#deploy-with-docker-compose) below is for anyone else
running a server, and for checking a build locally.

## Build

```sh
make push-notification-server   # -> build/bin/push-notification-server
```

The repository's `Dockerfile` builds it too: the image contains
`/usr/local/bin/push-notification-server`. The image's default command is
`status-backend`, so give the command explicitly (see [Run](#run)).

## Identity key

Each server needs its own secp256k1 private key, 64 hex characters, no `0x`.
The server refuses to start without one.

Generate a key pair with openssl:

```sh
pem=$(openssl ecparam -name secp256k1 -genkey -noout)
txt=$(printf '%s\n' "$pem" | openssl ec -text -noout 2>/dev/null)
priv=$(printf '%s\n' "$txt" | sed -n '/^priv:/,/^pub:/p' | grep '^ ' | tr -d ' :\n')
priv=$(printf '%064s' "$priv" | tr ' ' 0 | tail -c 64)
pub=$(printf '%s\n' "$txt" | sed -n '/^pub:/,/^ASN1/p' | grep '^ ' | tr -d ' :\n')
echo "private: $priv"
echo "public:  $pub"
```

- **Private key**: a secret. Keep it in your secret store and pass it to the
  server. Anyone holding it can act as this server.
- **Public key**: 130 hex characters starting with `04`. This is what goes into
  the app.

On start the server logs its public key, so you can check it is the expected one:

```
started push notification server {"identity": "0x04..."}
```

Despite the name, `STATUS_GO_NODE_KEY` is the server's Status identity, not its
Waku (libp2p) key. The libp2p key is generated anew on every start, so the
server's peer ID changes with each restart; only the identity key is stable.

## Run

```sh
STATUS_GO_NODE_KEY=<private key> push-notification-server -data-dir /data
```

With Docker:

```sh
docker run -d --name push-01 \
  -e STATUS_GO_NODE_KEY=<private key> \
  -v push-01-data:/data \
  -p 30303:30303/tcp -p 30303:30303/udp -p 30304:30304/udp \
  --stop-signal SIGINT \
  <status-go image> push-notification-server -data-dir /data
```

Pass the key through `STATUS_GO_NODE_KEY` rather than `-identity`, so it does not
show in the process list.

The image has no `/data` directory: without a volume there the server exits with
code 7.

| Flag | Default | Meaning |
|---|---|---|
| `-identity` | — | Private key in hex. `STATUS_GO_NODE_KEY` is used when empty. |
| `-data-dir` | current directory | Where the databases are kept. |
| `-gorush-url` | `https://gorush.infra.status.im/` | gorush server; the server posts to `<url>/api/push`. |
| `-waku-fleet` | `status.prod` | Waku fleet to join: `status.prod` or `status.staging`. |
| `-waku-fleet-config` | — | JSON file that replaces the built-in fleet definitions. |
| `-tcp-port` | `30303` | libp2p TCP port. |
| `-udp-port` | `30303` | discv5 UDP port. |
| `-quic-port` | `30304` | libp2p QUIC (UDP) port. |
| `-log-level` | `INFO` | `ERROR`, `WARN`, `INFO` or `DEBUG`. |
| `-log-no-color` | `false` | Plain log output. |
| `-sentry` | `false` | Report panics to Sentry, at the DSN in `SENTRY_DSN_STATUS_GO`. |

The server must join the same fleet as the clients it serves.

With `-sentry` and no `SENTRY_DSN_STATUS_GO`, Sentry stays off and the server runs
normally; a malformed DSN makes it panic at start.

## Deploy with docker compose

[`deploy/`](deploy) runs one server with the settings above. Per host:

```sh
cd deploy
cp .env.example .env    # fill in the image, the key pair and the fleet
docker compose up -d
```

`.env` holds the private key: keep it readable only by the deploy user.

### gorush

The push servers need a gorush that holds the Apple and Google credentials. If
there is none, run it with the `gorush` profile on **one** host:

```sh
mkdir gorush-keys
cp AuthKey_XXXXXXXXXX.p8 gorush-keys/apns.p8      # Apple push key (.p8)
cp firebase-service-account.json gorush-keys/firebase.json
# .env: APNS_KEY_ID, APNS_TEAM_ID, and GORUSH_URL=http://gorush:8088
docker compose --profile gorush up -d
```

- `apns.p8`, `APNS_KEY_ID` and `APNS_TEAM_ID` come from the Apple Developer account
  that publishes the app (Certificates, Identifiers & Profiles → Keys).
- `firebase.json` is a service account key of the Firebase project of the Android app.
- gorush 1.23 has no authentication on `/api/push`, and the push servers send none.
  Its port is published on `GORUSH_BIND` (default `127.0.0.1`). For push servers on
  other hosts, set it to a private address and let only those hosts reach it; they
  use `GORUSH_URL=http://<that address>:8088`.
- `GORUSH_IOS_ENABLED` / `GORUSH_ANDROID_ENABLED` turn a platform off when its key
  is missing; gorush refuses to start with both off.
- `http://<gorush>:8088/healthz` answers 200 when gorush is up.
- gorush keeps no state and uses about 10 MB of memory, so running one per host for
  redundancy works too; the cost is a copy of the Apple and Google keys on every host.
- One gorush can serve several push servers, for example an old and a new key on
  the same host during a [rotation](#rotating-keys). Each push server needs its own
  key, data volume and port.

#### Development builds

Apple has two gateways: production, for App Store, TestFlight and ad-hoc builds,
and sandbox, for builds installed from Xcode. A device token works with one of them
only, and a gorush instance sends to one only (`APNS_PRODUCTION`). So production
servers cannot notify an app installed from Xcode; that needs a separate push server
whose gorush has `APNS_PRODUCTION=false`.

The bundle ID is not a reason for a separate server. The app registers with its
bundle ID as the topic, gorush passes it on, and one `.p8` key covers every app of
the team. On Android, one service account covers every app of its Firebase project.

The app has no way yet to point a development build at such a server: it uses the
list in `params/cluster.go` and does not pass `pushFleetsConfigFilePath`.

### Checking a deployment

```sh
docker compose --profile smoke run --rm smoke
```

This starts a throwaway Status client (`status-backend` from the same image) on the
same fleet, registers a fake device token with the server, waits until the server
confirms it over Waku, then unregisters. It exits with 0 on success and 1 on
failure, so it can run as the last deploy step. It takes about a minute.

A pass shows that the key in `PUSH_SERVER_PUBLIC_KEY` belongs to the running
server, that the server is connected to the fleet, and that it stores
registrations. It does not send anything to gorush, so it does not check the Apple
and Google credentials either.

## Data

`-data-dir` holds two SQLite files named after the key, so the same key always
opens the same files:

- `<installation-id>-app.db`: device registrations (device tokens, hashed client
  keys, access tokens);
- `<installation-id>-wallet.db`: an unused wallet database the messenger requires.

Keep the directory on a persistent volume. If it is lost, the server starts empty
with the same key. The app registers again on every login and when its device token
changes, so the database fills up again as users open the app; until then they get
no notifications. Backups are optional.

The databases are **not encrypted** (empty password), so restrict access to the
volume: it holds every registered device token.

## Network

Open the TCP port and both UDP ports (discv5 and QUIC). No inbound HTTP port is needed; the only
outgoing HTTP call is to gorush.

## Stopping

The server shuts down cleanly only on `SIGINT`, logging
`push-notification-server finished` and exiting with 0. Docker's default `SIGTERM`
kills it without closing the node and databases, with exit code 2; hence
`--stop-signal SIGINT` above.

## Monitoring

There are no metrics yet, only logs. Useful lines:

- `started push notification server` — the server is up, with its public key;
- `Sent gorush request` — one per batch of notifications sent to gorush.

## Security

### What is sensitive

- **The private key.** Whoever holds it is the server: clients send it their
  registrations, and senders send it their notification requests.
- **The data volume.** It holds every registered device token, unencrypted.
  Restrict access to it and to its backups.
- **Access to gorush.** The server calls `<gorush-url>/api/push` without any
  authentication, so anyone who can reach that endpoint can send notifications to
  device tokens they know. Allow only the push servers to reach gorush (for
  example by source IP), and add every new server to that list.

`.env`, the data volume and the gorush allowlist are the only places that need
protection; the compose file and the image hold no secrets.

### If a key leaks

Replacing the server does not revoke the old key:

- clients store the servers they registered with and keep using them;
- registrations have no expiry;
- a client moves to new servers only when a new app version tells it to.

So a leaked key stays a working server identity for every client that registered
with it, until those clients update. To contain a leak:

1. Rotate to new keys as described below, as an urgent release.
2. If the server's machine itself was compromised, remove it from the gorush
   allowlist, so it cannot send notifications.
3. Shut the old server down and destroy its data volume once clients have updated.

## Rotating keys

A new key is a new server: it starts with an empty database, and clients learn
its public key only from a release.

1. Generate new keys and start the new servers **next to** the old ones, with the
   same gorush.
2. In status-go, put the new public keys into `defaultPushNotificationServers` in
   [`params/cluster.go`](../../params/cluster.go).
3. In the same release, move existing installations to the new servers. A client
   falls back to the default list only when it has no servers stored, so without
   this step everyone who already registered stays on the old servers. status-go
   does not do this yet.
4. Ship the app with that status-go. The app does not pass a push server list of
   its own (`pushFleetsConfigFilePath`), so `params/cluster.go` is the only source.
5. Keep the old servers running while clients still use them: without step 3 that
   includes every installation made before the release, updated or not. During
   this time old and new clients still reach each other: a sender queries a topic
   derived from the recipient's key, and whichever server holds the recipient's
   registration answers.
6. Shut the old servers down once their traffic is low.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | Stopped normally |
| 1 | Invalid `-waku-fleet-config` |
| 2 | Missing or invalid identity key; also the exit code when killed by `SIGTERM` |
| 4 | Messaging failed to start |
| 5 | Database migration failed |
| 6 | Messenger could not be created |
| 7 | Database could not be created, for example a missing `-data-dir` |
| 8 | Push notification server failed to start |
| 9 | Messenger failed to start |
