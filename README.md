# Beeper MCP

Beeper MCP is a self-hosted Model Context Protocol server for one Beeper
account. Run it on a machine you leave on, such as a Mac mini or a home lab
server. Your agent connects over HTTPS and can use the same server across
sessions.

The server connects to Beeper as a Matrix device and saves its chat cache
and drafts on disk. Your agent can read chats, search cached messages, and
draft replies for you to approve.

## Build

Use Go 1.27.4 and a C compiler.

```sh
CGO_ENABLED=1 go build -mod=readonly -tags goolm -trimpath -o beeper-mcp .
```

## Set up

You need credentials for a verified Beeper Matrix device. The server sees
[Beeper Cloud chats available to that device](https://help.beeper.com/en_US/troubleshooting/beeper-on-device-vs-beeper-cloud-what-goes-to-beeper-servers).
On-device chats stay on the device where you connected them.

1. Run `umask 077`. Create credentials and state directories outside the repo
   with mode `0700`. The state directory stores chat text, drafts, OAuth
   records, and Matrix keys.
2. Fill in [`matrix.json.example`](matrix.json.example) and save it as
   `matrix.json` in the credentials directory. Put at least 32 random printable
   characters in a file named `pickle-key` beside it.
3. Copy [`bridge.env.example`](bridge.env.example) to a private file. Set
   `CREDENTIALS_DIRECTORY` and `STATE_DIRECTORY` to the private directories.
   Set `OAUTH_REDIRECT_HOSTS` to your client's OAuth callback hosts. Keep the
   credentials and env files at mode `0600`.
4. Generate an owner key. Pipe it into `./beeper-mcp hash-owner-key` and save
   the output under `OWNER_KEY_SHA256` in the env file. Keep the original key
   for client setup.
5. Keep `BIND` on loopback. Put an HTTPS reverse proxy in front of the server
   and set `PUBLIC_BASE_URL` to that HTTPS origin.

```sh
set -a
. /path/to/private/bridge.env
set +a
./beeper-mcp serve
```

When `/health` reports `"synced": true`, add the HTTPS `/mcp` URL to your agent's
MCP client and authorize it with the owner key.

For an always-on setup, use your host's service manager to start the server at
boot and restart it after a failure.

## Choose networks

The example uses `NETWORKS=*` for every bridged network the device can see.
Set `NETWORKS=whatsapp,linkedin` to limit access to those two networks. An
unset `NETWORKS` also defaults to WhatsApp and LinkedIn. Use the `network`
value returned by `list_chats` to filter chat lists or searches.

## Approve sends

Use a client that asks for confirmation on every send. Check the chat,
recipient, and exact text before approving a draft. The client then calls
`send_draft` with the draft ID. Keep automatic triggers off.

Create `SENDING_DISABLED` in the state directory to pause sending while
keeping reads available. Leave both admin token hashes blank to disable the
admin endpoints.

## Test

The tests use synthetic chats and mock Matrix responses. They run offline once
the Go modules are cached.

```sh
CGO_ENABLED=1 go test -mod=readonly -tags goolm ./...
```
