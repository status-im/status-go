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
| `-sentry` | `false` | Report panics to Sentry. |

The server must join the same fleet as the clients it serves.

## Deploy with docker compose

[`deploy/`](deploy) runs one server with the settings above. Per host:

```sh
cd deploy
cp .env.example .env    # fill in the image, the key pair and the fleet
docker compose up -d
```

`.env` holds the private key: keep it readable only by the deploy user.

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
registrations. It does not send anything to gorush.

## Data

`-data-dir` holds two SQLite files named after the key, so the same key always
opens the same files:

- `<installation-id>-app.db`: device registrations (device tokens, hashed client
  keys, access tokens);
- `<installation-id>-wallet.db`: an unused wallet database the messenger requires.

Keep the directory on a persistent volume. If it is lost, registered devices stop
getting notifications until each client registers again.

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

## Rotating keys

A new key is a new server: it starts with an empty database, and clients must be
told its public key in a release.

1. Generate new keys and start the new servers **next to** the old ones.
2. Put the new public keys into `defaultPushNotificationServers` in
   [`params/cluster.go`](../../params/cluster.go) and ship a release.
   Note that a client falls back to the default list only when it has no servers
   stored, so the release must also replace the default servers already stored by
   existing installations.
3. Keep the old servers running while old app versions are in use. During this
   time old and new clients still reach each other: a sender queries a topic
   derived from the recipient's key, and whichever server holds the recipient's
   registration answers.
4. Shut the old servers down once their traffic is low.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | Stopped normally |
| 1 | Invalid `-waku-fleet-config` |
| 2 | Missing or invalid identity key; also the exit code when killed by `SIGTERM` |
| 4 | Messaging failed to start |
| 5 | Database migration failed |
| 6 | Messenger could not be created |
| 7 | Database could not be created |
| 8 | Push notification server failed to start |
| 9 | Messenger failed to start |
