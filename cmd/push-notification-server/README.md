# push-notification-server

Wakes up Status mobile apps when a message arrives for them.

## How it works

```mermaid
sequenceDiagram
    participant R as Recipient app
    participant S as Sender app
    participant P as push-notification-server
    participant G as gorush
    participant A as APNs / FCM

    R->>P: register device token (Waku)
    S->>P: notify the recipient (Waku)
    P->>G: POST /api/push
    G->>A: send
    A->>R: push
```

- The server is a Status node with a fixed **identity key**. Clients know it only
  by its public key and reach it through the Waku fleet: no IP address or domain.
- A client registers its device token with the server.
- When someone messages that client, the sender asks the server to notify it, and
  the server passes the notification to [gorush](https://github.com/appleboy/gorush),
  which delivers it through Apple (APNs) and Google (FCM).
- The app ships the public keys of the default servers in
  [`params/cluster.go`](../../params/cluster.go) and registers with up to 3 of them.
  It stores the servers it registered with and keeps using them.

The server holds no Apple or Google credentials; gorush does. Moving the key to
another machine moves the server.

Status runs its own servers with Ansible in
[status-im/infra-push-notify](https://github.com/status-im/infra-push-notify). The
[compose project](#docker-compose) here is for anyone else, and for local checks.

## Key

Each server needs its own secp256k1 key pair:

```sh
pem=$(openssl ecparam -name secp256k1 -genkey -noout)
txt=$(printf '%s\n' "$pem" | openssl ec -text -noout 2>/dev/null)
priv=$(printf '%s\n' "$txt" | sed -n '/^priv:/,/^pub:/p' | grep '^ ' | tr -d ' :\n')
priv=$(printf '%064s' "$priv" | tr ' ' 0 | tail -c 64)
pub=$(printf '%s\n' "$txt" | sed -n '/^pub:/,/^ASN1/p' | grep '^ ' | tr -d ' :\n')
echo "private: $priv"
echo "public:  $pub"
```

- **Private** (64 hex characters, no `0x`): a secret, passed to the server as
  `STATUS_GO_NODE_KEY`. Whoever holds it is the server.
- **Public** (130 hex characters, starts with `04`): goes into the app. The server
  logs it on start: `started push notification server {"identity": "0x04..."}`.

`STATUS_GO_NODE_KEY` is the Status identity, not the libp2p key: that one is new on
every start.

## Run

The status-go image built from the repository's `Dockerfile` contains the binary
(or `make push-notification-server`):

```sh
docker run -d --name push-01 \
  -e STATUS_GO_NODE_KEY=<private key> \
  -v push-01-data:/data \
  -p 30303:30303/tcp -p 30303:30303/udp -p 30304:30304/udp \
  --stop-signal SIGINT \
  <status-go image> push-notification-server -data-dir /data
```

- **Volume:** the image has no `/data`; without the volume the server exits with 7.
- **Ports:** TCP and UDP 30303 (libp2p, discv5) and UDP 30304 (QUIC) inbound. No
  inbound HTTP; the only outgoing HTTP call is to gorush.
- **Stopping:** only `SIGINT` closes the node and databases cleanly (exit 0). Docker's
  default `SIGTERM` exits with 2.
- **Monitoring:** no metrics, only logs; `Sent gorush request` is logged per batch
  sent to gorush.

| Flag | Default | |
|---|---|---|
| `-identity` | `STATUS_GO_NODE_KEY` | Private key; prefer the variable, it stays out of `ps`. |
| `-data-dir` | current directory | Databases. |
| `-gorush-url` | `https://gorush.infra.status.im/` | The server posts to `<url>/api/push`. |
| `-waku-fleet` | `status.prod` | Must be the fleet of the clients it serves. |
| `-waku-fleet-config` | — | JSON that replaces the built-in fleets. |
| `-tcp-port` / `-udp-port` / `-quic-port` | `30303` / `30303` / `30304` | |
| `-log-level` | `INFO` | `ERROR`, `WARN`, `INFO`, `DEBUG`. |
| `-log-no-color` | `false` | |
| `-sentry` | `false` | Report panics to the DSN in `SENTRY_DSN_STATUS_GO`; with no DSN Sentry stays off, a malformed one panics at start. |

## Docker compose

[`deploy/`](deploy) runs one server:

```sh
cd deploy
cp .env.example .env        # image, key pair, fleet; keep it readable by the deploy user only
docker compose up -d
docker compose --profile smoke run --rm smoke     # optional check, about a minute
```

The smoke check starts a throwaway client from the same image, registers a fake
device token with the server over the fleet, waits for the confirmation and
unregisters. Exit 0 means the key belongs to the running server, the server is on
the fleet and stores registrations. It sends nothing to gorush.

### gorush

The servers need a gorush with the Apple and Google credentials. To run one with the
`gorush` profile:

```sh
mkdir gorush-keys
cp AuthKey_XXXXXXXXXX.p8 gorush-keys/apns.p8                # Apple push key
cp firebase-service-account.json gorush-keys/firebase.json  # Firebase service account
# .env: APNS_KEY_ID, APNS_TEAM_ID, GORUSH_URL=http://gorush:8088
docker compose --profile gorush up -d
```

- gorush has no authentication, so its port is published on `GORUSH_BIND`
  (`127.0.0.1`). Servers on other hosts need a private address only they can reach.
- One gorush can serve several servers, e.g. an old and a new key during a
  rotation; each server needs its own key, volume and port.
- gorush is stateless and takes about 10 MB, so one per host works too, at the cost
  of a copy of the Apple and Google keys on each.
- `GORUSH_IOS_ENABLED` / `GORUSH_ANDROID_ENABLED` turn off a platform without a key.

## Data

`-data-dir` holds `<installation-id>-app.db` (registrations: device tokens, access
tokens) and `<installation-id>-wallet.db` (unused, required by the messenger). The
installation ID comes from the key, so a key always opens the same files.

If the data is lost, the server starts empty. The app registers again on every
login and when its device token changes, so the database fills up as users open the
app. Backups are optional.

## Security

- **The private key** makes its holder the server.
- **The data volume** holds every device token, unencrypted.
- **gorush** accepts anyone who reaches it: allow only the push servers.

A leaked key cannot be revoked: clients keep using the servers they stored and
registrations don't expire. To contain a leak, rotate keys as an urgent release, cut
the compromised machine off gorush, and destroy the old volume once clients have
moved.

## Rotating keys

A new key is a new server with an empty database.

1. Start servers with new keys **next to** the old ones, on the same gorush.
2. Put the new public keys into `defaultPushNotificationServers` in
   [`params/cluster.go`](../../params/cluster.go) and release.
3. Keep the old servers up. New installations use the new keys; existing ones,
   updated or not, stay on the old servers, because status-go does not move stored
   servers yet. Old and new clients still reach each other: a sender queries a
   topic derived from the recipient's key, and whichever server holds the
   registration answers.
4. Shut the old servers down once their registrations are near zero, which needs
   that move first.

## Finding servers without a release

The keys being hardcoded is what makes rotation slow. The Waku fleet avoids this
with an ENRTree: a DNS list of nodes, signed by a key the app pins, that can change
without a release.

An ENRTree as is doesn't fit: it lists nodes by network address, and a push server
is found by its identity key. The same idea does:

- the app pins a **list-signing key** instead of server keys;
- it fetches a list of push server keys signed with it (DNS like ENRTree, HTTPS, or
  a Waku topic);
- it drops stored default servers that left the list, unregisters from them and
  registers with the new ones.

```mermaid
sequenceDiagram
    participant O as Operators
    participant L as Signed list (DNS / HTTPS / Waku)
    participant A as App (pins the list key)
    participant X as Removed server
    participant N as New server

    O->>L: publish server keys, signed
    A->>L: fetch
    A->>A: check the signature
    A->>X: unregister
    A->>N: register
```

Then a rotation, or a leak, is a new signed list, not a release. None of this is
implemented yet.

## Development builds

Apple has two gateways: production (App Store, TestFlight, ad-hoc) and sandbox
(installed from Xcode). A device token works with one only, and a gorush sends to
one only (`APNS_PRODUCTION`). So builds from Xcode need a separate server whose
gorush has `APNS_PRODUCTION=false`, and the app has no way yet to point at it: it
does not pass `pushFleetsConfigFilePath`.

A different bundle ID does not need a separate server: it goes to gorush as the
topic, and one `.p8` key covers every app of the team. On Android, one service
account covers every app of its Firebase project.

## Exit codes

| Code | |
|---|---|
| 0 | Stopped by `SIGINT` |
| 1 | Invalid `-waku-fleet-config` |
| 2 | Missing or invalid key; also killed by `SIGTERM` |
| 4 | Messaging failed to start |
| 5 | Database migration failed |
| 6 | Messenger could not be created |
| 7 | Database could not be created, e.g. no `-data-dir` |
| 8 | Push notification server failed to start |
| 9 | Messenger failed to start |
