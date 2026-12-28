# Cuelight

Cuelight is an open-source control plane and player runtime for sending media to physical screens.

The first supported path is a Raspberry Pi-class Linux player controlled through a stable HTTP API. Cuelight publishes immutable signed releases, assigns them to players, streams or caches content-addressed media, supervises playback, and reports what is actually running.

## Status

Early foundation work. No stable release or API compatibility guarantee yet.

## Versions and releases

`VERSION` at the repository root is the release version (currently `0.2.0`). Change it
only with `node scripts/set-version.mjs X.Y.Z`, which also rewrites every workspace
`package.json` (the Android build reads `VERSION` directly); `node scripts/check-version.mjs
[--expect vX.Y.Z]` fails CI when they disagree. Go binaries get it at link time
(`-X github.com/selfdrivingjazz/cuelight/internal/buildinfo.Version=…`, unstamped builds say
`0.0.0-dev`) and print it with `--version`; `cuelight-control` logs it at startup and
reports it in `GET /health` (`{"status":"ok","version":"0.2.0"}`). Vite builds see it as
`__CUELIGHT_VERSION__`.

`scripts/build-release.sh 0.2.0 OUTDIR` builds controller-web and website-node, embeds
them into `cuelight-control`, and runs GoReleaser (`.goreleaser.yaml`, local snapshot
mode, nothing published) to produce:

- `cuelight-control_<v>_{linux,darwin}_{amd64,arm64}.tar.gz` and `cuelight-control_<v>_{amd64,arm64}.deb`
- `cuelight_<v>_{linux,darwin}_{amd64,arm64}.tar.gz` (operator CLI)
- `cuelight-player_<v>_linux_{amd64,arm64}.tar.gz` (appliance bundle: `cuelight-player`,
  `cuelight-minimal-node`, `install.sh`, `systemd/`) and `cuelight-player_<v>_{amd64,arm64}.deb`

Sign them with `go run ./cmd/cuelight-release manifest --version <v> --dir OUTDIR --out
OUTDIR/cuelight-release.json --key-file <release key>` and check with `cuelight-release
verify --manifest OUTDIR/cuelight-release.json --dir OUTDIR`. Published releases are built,
signed, and uploaded by `.github/workflows/release.yml`; see [RELEASING.md](RELEASING.md).

## Install a server

A server is one `cuelight-control` binary (API, controller web UI at `/`, browser-node app
at `/node/`, migrations — all embedded) plus PostgreSQL (17 is tested). `cuelight-control
init` generates everything else once:

```sh
cuelight-control init --dir DIR --hostname NAME [--hostname …] [--ip ADDR …] \
  --public-url https://NAME:8443 [--network-name "Name"] [--database-url postgres://…] \
  [--listen :8443] [--tls-cert chain.pem --tls-key key.pem] [--trusted-network CIDR …] \
  [--error-reporting off|on --error-reporting-endpoint URL]
```

It writes `DIR/cuelight-control.env` (every `CUELIGHT_CONTROL_*` path), the node-client CA
(`DIR/pki/node-ca*.pem`), the release publisher key and seal key (`DIR/pki/`), `DIR/cas`,
`DIR/tmp`, and — unless `--tls-cert/--tls-key` point at an existing chain such as
`tailscale cert` output — a TLS server certificate: an ECDSA P-256 root valid 10 years
(`DIR/tls/server-root.pem`) and an ECDSA P-256 leaf for the given names/IPs and the
public URL host, valid 825 days, stored with the root as the chain `DIR/tls/server.pem`.
Files are `0600`, directories `0700`. It refuses to overwrite existing material
(`--exists-ok` turns "already initialized" into a no-op). Browsers and operator machines
must trust `server-root.pem`; screens get it through `cuelight-player provision --ca-file`
or a join link's `ca=sha256:` pin. Smart-TV browsers usually cannot add roots, so a
browser-node TV needs a publicly trusted certificate (`--tls-cert`).

Start with `set -a; . DIR/cuelight-control.env; set +a; cuelight-control serve`, then mint
the first operator token with `cuelight-control admin token create --scopes …` (same
environment; prints the secret once) and paste it into the controller at `/` — or skip
tokens on a private network (see "Operator access"). The env file records
`CUELIGHT_CONTROL_ERROR_REPORTING=off` unless you opted in; see "Error reporting".

**Docker Compose** (PostgreSQL 17 + control, built from this checkout):

```sh
cd deploy/compose
cp .env.example .env    # set POSTGRES_PASSWORD, CUELIGHT_HOSTNAME, CUELIGHT_IPS, CUELIGHT_PORT (CUELIGHT_ERROR_REPORTING stays off unless you choose)
docker compose up -d --build --wait
docker compose run --rm admin-token
docker compose cp control:/var/lib/cuelight-control/tls/server-root.pem .
```

The one-shot `init` service fills the `control` volume on first start. The image
(`Dockerfile`) includes FFmpeg for video processing. Web thumbnail capture
requires Chromium, which isn't included.

**Debian/Ubuntu package** (`cuelight-control_<v>_<arch>.deb`: `/usr/bin/cuelight-control`,
user `cuelight-control`, state `/var/lib/cuelight-control`, unit `cuelight-control.service`
that starts once the env file exists):

```sh
sudo apt install ./cuelight-control_0.2.0_amd64.deb postgresql
sudo -u postgres psql -c "CREATE ROLE cuelight LOGIN PASSWORD 'PW'" -c "CREATE DATABASE cuelight OWNER cuelight"
sudo -u cuelight-control cuelight-control init --dir /var/lib/cuelight-control \
  --hostname NAME --ip ADDR --public-url https://ADDR:8443 --network-name "Name" \
  --database-url 'postgres://cuelight:PW@127.0.0.1:5432/cuelight?sslmode=disable'
sudo systemctl start cuelight-control
sudo -u cuelight-control sh -c 'set -a; . /var/lib/cuelight-control/cuelight-control.env; exec cuelight-control admin token create --scopes security_admin,node_enroll,node_read,node_write,assignment_read,assignment_write,media_read,media_write,local_media_read,release_read,release_write'
```

**Tarball** (`cuelight-control_<v>_<os>_<arch>.tar.gz`, also macOS): unpack anywhere, run
`init` as the account that will run the server, and supervise `cuelight-control serve`
with the env file loaded (`systemd/cuelight-control.service` is the reference unit).

### Install a screen

- **Cable or other web apps on Linux**: [install the desktop kiosk](#raspberry-pi-and-linux-desktop-kiosk)
  for unattended playback, headless pairing and signed updates. Use the smaller
  MPV appliance below only for file playback.
- **Appliance** (Linux + MPV): unpack `cuelight-player_<v>_linux_<arch>.tar.gz` and run
  `sudo ./install.sh node.env`, or install `cuelight-player_<v>_<arch>.deb`; both use
  `/opt/cuelight/versions/<v>` with `/opt/cuelight/current` and take signed updates
  from control (`deploy/minimal-node/`).
- **Desktop app** (macOS/Windows/Linux): see "Desktop app: multiple networks" below.
- **Any browser or smart TV**: open `https://<public origin>/node/` (see "Browser and
  smart-TV nodes").

### Raspberry Pi and Linux desktop kiosk

Use Raspberry Pi OS Desktop 64-bit (Debian 13, Pi 5) or a Linux x64 desktop.
The kiosk uses the full Electron renderer and one network, not a hosted `/node/`
page. Its identity, web profile, cache and two app slots live under the login
user’s `~/.local/share/cuelight-desktop/`. Never clone an enrolled home directory.

**Prepare the screen.** Use a dedicated non-root account with SSH keys and a
working systemd user session. On Pi OS choose desktop autologin into `rpd-labwc`
and disable screen blanking (`sudo raspi-config` → System Options → Boot / Auto
Login; Display Options → Screen Blanking). Use a 1080p display, adequate power,
active cooling and at least 2 GB free **in addition to** the media cache. Keep
unprivileged user namespaces enabled for Chromium’s sandbox. On Debian 13:

```sh
sudo apt-get install python3 squashfs-tools libnss3-tools dbus-daemon dbus-user-session \
  libgtk-3-0t64 libasound2t64 libgbm1 libxss1 libnss3 libnotify4 libxtst6 grim
systemctl --user is-active default.target
timedatectl show -p NTPSynchronized
```

Check DNS, time and HTTPS to **both** control and Cable. Use the controller’s
native TLS listener: a proxy that terminates TLS and drops client certificates
can enroll a screen but cannot carry its authenticated reports. For a private
network, copy the verified public CA certificate(s) to the Pi, not the CA key.
Configure the router or OS to reconnect Wi-Fi after power loss; Cuelight retries
a lost connection but cannot bring up a disabled radio.

**Verify the installer.** From a trusted checkout on the operator workstation,
set `version` to the published version without `v` and `screen` to the SSH
destination. The Pi takes `arm64`; use `amd64` for Linux x64. Use the script
from the corresponding release checkout. It also ships inside each AppImage.

```bash
set -euo pipefail
arch=arm64
stage=$(mktemp -d)
gh release download "v$version" -D "$stage" -p cuelight-release.json
manifest="$stage/cuelight-release.json"
selection=$(go run ./cmd/cuelight-release verify --manifest "$manifest" --linux-appimage "$arch")
read -r image digest signed_version signed_arch <<< "$selection"
[[ "$signed_version" == "$version" && "$signed_arch" == "$arch" ]] || exit 1
gh release download "v$version" -D "$stage" -p "$image"
printf '%s  %s\n' "$digest" "$stage/$image" | sha256sum -c -
ssh "$screen" 'umask 077; mkdir -p ~/cuelight-install'
scp "$stage/$image" apps/node-desktop/scripts/kiosk.py "$screen:cuelight-install/"
```

**Pair without a keyboard.** Create a fresh one-use enrollment token under
**Pair a screen**. Set `control` to the HTTPS origin (no `/api/v1`) and `name`
to the screen name. For a private CA, put `control.pem` and `web.pem` in the
install directory; these can be the same verified root. Omit the corresponding
flag for publicly trusted control or web pages. Pass the token over SSH stdin,
not as a command-line argument or in a service file. The helper checks the
AppImage digest again, enrolls via the bundled player and prints the new node ID.

```bash
printf -v install '%q ' python3 kiosk.py install "$image" --sha256 "$digest" \
  --name "$name" --control-url "$control" --ca-file control.pem --web-ca-file web.pem
systemd-ask-password 'One-use enrollment token:' |
  ssh -T "$screen" "cd cuelight-install && $install"
```

Assign the new ID a Cable **app access** media item with delivery **Stream**.
If migrating a browser kiosk, save its login hook and profile and stop its service
before switching. Run as the desktop user:

```sh
python3 ~/cuelight-install/kiosk.py enable
# Start now on an existing Wayland session (adjust the socket if necessary):
export WAYLAND_DISPLAY=wayland-0
test -S "$XDG_RUNTIME_DIR/$WAYLAND_DISPLAY"
systemctl --user import-environment WAYLAND_DISPLAY
systemctl --user start cuelight-desktop
journalctl --user -u cuelight-desktop -n 30
```

`enable` adds a line to `~/.config/labwc/autostart`. After autologin labwc
passes the display environment to systemd and starts `cuelight-desktop.service`.
No lingering, root service, separate Chromium, FUSE mount or second login item
is needed. For a different desktop, run that line in its session startup instead;
on X11 import `DISPLAY` and `XAUTHORITY`. On reboot require a fresh **desktop**
report, the expected version and **playing**. Check the picture with `grim`
and listen on HDMI. Remove the installer download after that check. To revert
to a browser kiosk, remove the `cuelight-desktop.service` line from
`~/.config/labwc/autostart`, run `systemctl --user stop cuelight-desktop`,
then restore the previous login hook
and service. Keep identities separate; retire the abandoned row in control.

**Updates.** Target one screen in **Software**. The player verifies the signed
manifest, architecture-specific Linux feed and AppImage. The user service
extracts the inactive slot without elevation. A trial gets 120 seconds from
launch for control to accept a fresh report of healthy playback of the assigned
release (including scheduled off-air time), or readiness if unassigned. The
player checks that the assignment is still current. A crash, interrupted trial or timeout
keeps the previous slot active. The restored player reports `software.update.failed`
and remembers the failed version across reboots. Check **Software** and the
journal; ship a newer fix rather than repeatedly targeting that version. A
disconnected screen can only report after reconnecting. This checks renderer
state, not the TV, audio or a web app’s own upstream services.

**Pi 5 video.** Plan for a single H.264 MP4 at 1080p30 using CPU decoding.
GPU composition is enabled by default. The [Pi 5’s HEVC decoder](https://www.raspberrypi.com/products/raspberry-pi-5/)
only helps if the installed Electron build supports the codec and hardware path.
Do not transcode the library to HEVC on that assumption. On the first physical
board, check dropped frames, A/V sync, CPU and `vcgencmd get_throttled` with
a representative full-screen clip before deploying to more boards.

## Operator access

Operators authenticate in one of two ways:

- **Token**: `Authorization: Bearer cuelight_admin_…` from
  `cuelight-control admin token create --scopes …`. Scopes limit what it can do and
  every action is attributed to the token's actor. The controller asks for one at `/`.
- **Trusted network**: with `CUELIGHT_CONTROL_TRUSTED_NETWORKS` (comma-separated CIDRs,
  IPv4 and IPv6; `init --trusted-network CIDR`, repeatable; default empty = off), a
  request with **no** `Authorization` header whose TCP peer address is inside one of
  those ranges is the built-in **Trusted network** operator with every scope. The
  controller then opens straight into the app (Settings → Operator session shows
  `Trusted network (ADDRESS)` and still accepts a token), and `cuelight` CLI commands
  work without `--token`. `GET /api/v1/operator/me` reports `authMethod: token|network`.

A request that carries a token is always judged by that token, even from a trusted
address: a read-only token stays read-only, and a bad one is a 401. Network trust
never applies to screens (mTLS), browser screens, app tokens, or phone-remote links.

Because a trusted browser needs no credential, control refuses network-trusted
requests a third-party page could trigger: 403 when `Sec-Fetch-Site` is present and
not `same-origin`/`none`, or when `Origin` is present and is not the origin of
`CUELIGHT_CONTROL_PUBLIC_URL` (without a public URL: the request's own scheme and
host). Requests without those headers (curl, the CLI) pass. The operator API never
sends CORS headers; only `/api/v1/app/*` and `/api/v1/openapi.yaml` do.

Before enabling it:

- **Everyone in those ranges is a full operator**, including `security_admin`: they
  can mint and revoke tokens, enroll and unregister screens, and change any
  assignment. Anything running in a browser at control's origin on a trusted device —
  including HTML you upload as media — acts as that operator. Trust only networks
  where every device and person is an operator.
- **Trust is the TCP peer address**; `X-Forwarded-For` is ignored. Behind a reverse
  proxy or port forwarder (`tailscale serve`, nginx, Docker's userland proxy) every
  request arrives from the proxy's address, so trusting it trusts whoever can reach
  the proxy. Configure trusted networks only on a listener clients reach directly.

On a dedicated LAN:

```sh
cuelight-control init --dir /var/lib/cuelight-control --hostname cuelight.lan \
  --ip 10.0.0.5 --public-url https://cuelight.lan:8443 --listen 10.0.0.5:8443 \
  --trusted-network 10.0.0.0/8 --trusted-network fd00::/8
```

On a tailnet, listen on the machine's tailnet address and trust
`100.64.0.0/10,fd7a:115c:a1e0::/48`. Existing installs add
`CUELIGHT_CONTROL_TRUSTED_NETWORKS=…` to the env file and restart.

## Operator MCP

Connect a Streamable HTTP client to `https://NAME:8443/mcp` with your operator
bearer. Network trust, placement tokens and screen credentials don't apply.
Use `list_nodes` to find screens. On a screen with a base assignment,
`play` takes an exact screen name in `node` and either `mediaId` or a public
HTTPS `url`. It interrupts that screen until cleared. A new interruption
replaces the last one; a permanent assignment cancels it. `playing: true`
means the player reported the assigned generation and release as playing.
`import_media` saves a video or web page without changing a screen. Imports
require `media_read,media_write`; playback also requires `node_read,assignment_write`.

- **Screens → Now playing → Play now**: choose media and optionally a return
  time. In MCP pass one of `for_seconds`, `until_time` (RFC 3339), or
  `until_end: true`. Current players use a timer for the last option: the
  file's measured duration from first confirmed playback. An offline screen
  picks up the return on reconnect. The limit is four temporary plays per
  screen or requester in ten seconds. Permanent assignments (`override: false`)
  do not count toward this limit.
- **Back to TV** (`clear_override` with `node`, `node_read,assignment_write`)
  restores the original signed content, delivery settings and any unexpired
  placements. A pinned tune to the base app also ends the interruption.
  Use `now_playing` with `node` (`node_read,assignment_read`) to check the
  return policy, base and observed state.
- A screen's `choiceRevision` also changes when someone tunes within the
  current guide. For generated media, save the screen's name, `nodeId`,
  `desiredGeneration` and `choiceRevision` before uploading. Pass them to
  `play` as `node`, `nodeId`, `expectedGeneration` and `expectedChoiceRevision`
  alongside `mediaId`. If the screen changed, leave the newer choice in place.
  URL plays capture the revision before importing. For direct assignment
  requests, include `expectedChoiceRevision` alongside `expectedGeneration`.
  Phone channel keys, keyboard navigation and Back to TV use the revision
  from the displayed controls.
- Tuning within a temporary Cable guide keeps that guide on screen and
  cancels its return timer. If another app interrupts Cable, a phone channel
  key restores Cable and tunes there. Already-open Cable 0.4.5 guides keep
  receiving ordinary phone keys. An app or phone cannot discard active zone
  placements.
- A non-looping video reports `ended` when it finishes. This ends its playback
  record, not its interruption; the selected return policy still applies.
- **Library → Uploads** lists completed uploads and imports. **Screens →
  Events** shows what played on that screen. Open a media item to see where
  it played. Control keeps both histories indefinitely.
- Playback history includes direct plays and programmes reported by apps.
  It starts with a playing report, not a booking or an assignment. Repeated
  reports of the same programme stay together. After 25 seconds without
  an app report, history shows the last observation instead of “Playing”.
  Matching reports up to ten minutes apart stay in one entry with the
  missing time marked. Longer gaps and app restarts end the entry at its
  last observation. A failed start has no start time.
- Operators with `assignment_read` can use `GET /api/v1/playback-history`;
  organizers with that scope can use MCP `list_playback_history`. Supply
  `nodeId`, `mediaId` or both. Use `from` (inclusive) and `until` (exclusive)
  with timezone offsets to find plays overlapping a date range. Pass
  `page.nextCursor` as `cursor` for older results.
- To convert an existing direct assignment without changing what is on
  screen, an operator with `security_admin` can POST `baseMediaId`,
  `expectedGeneration` and `expectedChoiceRevision` to
  `/api/v1/nodes/{nodeId}/override/adopt`. The base
  must be an app previously assigned to that screen.

If a site blocks the page check with HTTP 401 or 403, the result includes
a `warning`. The screen browser still has to load the page. `import_media`
and browser screens reject pages that forbid embedding. Pass the parent
origin (for example, `frameOrigin: "https://guide.example.org"`) to check
an allowlist. Native screens open the page directly.

URL imports require Linux with Landlock ABI 4 or later. Set absolute paths
for `CUELIGHT_CONTROL_YT_DLP` (standalone executable),
`CUELIGHT_CONTROL_FFMPEG`, `CUELIGHT_CONTROL_FFPROBE` and
`CUELIGHT_CONTROL_VIDEO_SCRATCH` (a private, writable directory). Control
accepts two simultaneous imports. Videos must fit 900 seconds and 256 MiB.
Allow 250 seconds for a call, including playback confirmation.

Other tools use the operator API's parameter names, `body` for JSON, `data`
for base64 upload chunks (up to 750,000 decoded bytes), `ifMatch` for a
quoted `etag`, and `idempotencyKey` for retry-safe writes. For a screen
without an assignment use `"generation:0"` and `expectedGeneration: 0`.
Continue lists with `cursor` set to `page.nextCursor`. Use `audit_events`
with `security_admin` to review recent changes.

For delegated access, set `CUELIGHT_CONTROL_MCP_GRANTS` to a JSON array.
Each entry needs `tokenSha256` (hex digest of an independent random bearer),
`issuer`, `audience` (the HTTPS `/mcp` URL), `publicKey` (base64url Ed25519
SPKI), `role` (`member` or `organizer`, the maximum role) and `scopes`
(selected from `node_read`, `node_write`, `assignment_read`,
`assignment_write`, `media_read`, `media_write`, `release_read`, `import`,
`node_signal`, `program_state`, `launch_program`). An `import`-only
grant cannot list the library or control screens. These bearers do not work
on REST. Restart control after rotating or removing a grant.

To let a trusted generator register static pages on a private HTTPS server,
set `pageService` (for example `service:generator`) and `pagePrefix` (for
example `https://screens.example/pages/`) on its `media_write` grant.
Only that signed service can register `<prefix><64 lowercase hex digits>/index.html`
as `chiba-generated` web media with a generation UUID and `appAccess: false`.
Serve the prefix with `Content-Security-Policy: sandbox allow-scripts`.
This grant does not permit private URL imports.

To allow a signed kiosk, pin its `kioskSubject` (for example `kiosk:lobby`)
on the delegate. The `kiosk` role requires a matching `sub` and `via:
service:NAME`. On the gateway's `node_read` grant it can list screens.
Adding `assignment_write` also allows `clear_override`, never `play`.
On a separate program grant without `node_read`, it may only import media,
signal the pinned program or read its state, within the grant's existing
scopes and screen restrictions. Never use this subject for a member.

`node_signal` sends a message to one assigned program by screen name or ID.
Use the `node_signal` scope and a fresh UUID for `requestId`. For example:
`{"node":"left 1","type":"slides.next","payload":{"count":1},"requestId":"724f9394-a443-4398-bff1-b4b9c2917d63"}`.
Reuse the same arguments on retry. `expectedGeneration` rejects a changed
assignment. Each screen and requester can send four signals in ten seconds.
A new signal supersedes the previous one. The call waits up to six seconds
for an acknowledgement; `pending` can still be delivered for up to 45 seconds
from dispatch. `accepted` means the program accepted the request, not that
playback started.

`get_program_state` requires `program_state`. Give `node` and optionally
`signalId` to include the receipt. `afterSeq` and `waitMs` (up to 6000) wait
for a newer report. `expectedMediaId` filters to one assigned media item.
Reports older than 25 seconds are omitted. Only the program can say what
its `state` and `ack.status` mean. Check `causedBy` before attributing the
current state to a signal.

Operator tokens can send and read on any assigned screen with the respective
scopes. Delegated grants must also specify `programMediaId`, `nodeIds` (UUIDs
or `["*"]` for all screens) and, for sending, `signalTypes` (exact names).
Only a delegated sender with `launch_program` may request `ensureMediaId`.
This replaces other content with the pinned app-access web item in stream
mode and sends to the resulting assignment. Without this option a signal
never switches programs.

Programs exchange signals separately from phone input. An app-access page
uses its launch bearer at `POST /api/v1/app/signals:exchange`; otherwise
the player uses `/api/v1/player/signals:exchange` (mTLS) or
`/api/v1/browser-node/player/signals:exchange` (browser bearer) and supplies
its current generation. Publish `state` with increasing `seq`, repeating
both unchanged for heartbeats. Return `ack` with the signal ID and `accepted`,
`ignored`, `unsupported` or `failed`. Stop polling on reassignment. Discard
expired signals and deduplicate by ID before applying them. The exchange
body is limited to 16 KiB, state to 8 KiB and payload and status to 4 KiB
each, measured as UTF-8 JSON.

Send the grant bearer on every request. Each tool call also needs
`X-MCP-Delegation`: base64url JSON, a dot, then the base64url Ed25519
signature over the encoded JSON. Include `type: mcp-delegation-v1`, `iss`,
`aud`, `sub` (stable subject), `name`, `role`, `via` (`oauth`, `member-agent`,
`service:NAME` or `eval`), `op` (tool name), `hash` (hex SHA-256 of
the exact JSON arguments), `iat` and `exp` (Unix seconds, up to 60 seconds
apart) and `jti` (fresh UUID). Identity is the issuer and subject together.

Members can collaborate on playlists and compositions, change preferences
and assign one screen. They can remove only their own items and cannot
clear placements or replace multiple items at once. Organizers can remove
others' items within their scopes. Web pages added by members get neither
app access nor server-side browser capture.

Use `list_assets`, `get_media_usage` and `get_resource_usage` to inspect the
library. For file bytes, call `head_media_content`, then `get_media_content`
with `range: "bytes=0-65535"` and `ifRange` set to the returned ETag. A call
returns up to 512 KiB as base64 `data`. `get_media_thumbnail` has the same
limit. Larger posters require the operator API.

Members can read saved screen assignments and content release summaries.
Only organizers with `node_read` can inspect browser screen, software, event
and capture metadata. Members get media types, features and output state from
`get_node_capabilities`; software and platform details require an organizer.
`list_node_events` uses `page.nextCursor` because sequences restart on recovery.
`get_media_usage` counts distinct signed control releases by direct assignment,
asset, file digest or URL. `scheduleCount` is the subset of schedule releases,
not individual plays or schedules stored outside Cuelight. `get_media_thumbnail`
excludes posters adopted from screens. `create_screenshot` needs organizer access and
`node_write`; use `get_screenshot` for status. Images stay in the operator
API because they may include phone links. Profile changes and activation,
software updates, release publication, host access, pairing, revocation and
credential management also require the native API. Player, browser, app,
placement and phone credentials never authorize MCP.

### Library editor links

To enable private editor links, set `CUELIGHT_CONTROL_EDITOR_ORIGIN` to the
public-facing editor origin (no trailing slash), and `CUELIGHT_CONTROL_EDITOR_INGRESS`
to a random secret of at least 32 characters shared only with the local reverse
proxy. Restrict `/control/` to the intended network; the proxy must replace
`X-Cuelight-Editor-Ingress`, disable logging of headers and URLs, and verify the
controller's TLS certificate. Use HTTPS for the browser whenever possible:
HTTP exposes the bearer to observers on the network.

Give only the trusted mount `editor_mint` and `editorService: "service:<id>"`.
`create_editor_link` requires a signed Discord requester through that service.
Deliver the URL privately. The linked playlist is the starting page, not an
ownership boundary: members can edit shared media and playlists, not screens
or compositions. Links expire after 12 hours (five issues per member per hour).
Use `cuelight token list` for the inventory, then
`cuelight editor-links revoke --id TOKEN_ID` or `cuelight editor-links revoke --all`
with `security_admin`. Removing the grant stops new links, not existing ones.

See [endpoint coverage](internal/control/mcpapi/coverage.md) for each route,
minimum role and scope. After changing `api/openapi.yaml`, run
`go generate ./internal/control/mcpapi`. CI checks route registrations,
policy coverage, unique names, handler bindings and generated output.

## Development

Requires Go 1.27.

```sh
go fmt ./...
go vet ./...
go test ./...
./scripts/check.sh
```

## Control application

The React control application lives in `apps/controller-web`; its shared layout,
navigation, theme tokens, and UI primitives live in `packages/controller-ui`.

Sections (left rail; `⌘K`/`Ctrl+K` jumps to any screen, media, playlist, or
profile by name; every entity has its own URL and the top bar shows its breadcrumb):

- **Overview** (`/`): controller health, on-air/attention counts, a screen wall, recent events.
- **Screens** (`/screens`): every display with its expected/captured picture. A screen
  (`/screens/{id}`) has **Now playing** (screenshot capture), **Assignment** (one media
  picker over files, web pages, and playlists; remote-control and QR toggles), **Remote** (phone link +
  QR), **Events**, and **System** (capabilities, revoke/unregister). **Pair a screen**
  (`/pair`) claims a browser screen's code or mints a desktop join link.
- **Library**: media (`/library/media`, sortable by date added, name, size, or type via
  `?sort=`/`?order=`, cursor-paginated server-side), playlists (`/api/v1/playlists`,
  `media_read`/`media_write`; ordered file or web media items with per-item durations),
  and raw files/uploads.
  Every image or video gets a persisted 640px JPEG poster (`media.thumbnail`, served from
  `GET /media/{id}/thumbnail?v={digest}` as immutable): the controller generates it for
  PNG/JPEG/GIF at ingest and for video in the background with FFmpeg. Existing uploads
  are backfilled automatically. If a poster is missing, the operator UI can capture
  one from the original and upload it with `PUT /media/{id}/thumbnail`.
- **Profiles** (`/profiles`, under Operate): a profile is a saved set of screen
  assignments (screen → media + delivery, remote control, QR; `settings` holds future
  per-screen options). **Activate** (`POST /profiles/{id}/activate`) assigns every
  screen in the profile at once and leaves other screens untouched;
  `GET /profiles/active` reports the last-activated profile and which of its screens
  have drifted (`assignment_changed`, `unassigned`, `node_missing`).
- **Releases** (`/releases`, read-only audit of the signed releases control publishes per
  assignment), **Activity**, and **Settings** (theme, operator session).

Frontend checks, from the repository root:

```sh
pnpm --filter @cuelight/controller-web typecheck
pnpm --filter @cuelight/controller-web test
pnpm --filter @cuelight/controller-web build
pnpm --filter @cuelight/controller-web e2e
```

## Web pages and phone remote

Web pages are media items (`kind: web`) in the one media library
(**Library → Media**, `POST /media {kind:"web", url}` or
`cuelight media add-web --url URL`). Assign any media by `mediaId`
(`PUT /nodes/{id}/assignment`, `cuelight assignment set --media-id`); control
publishes or reuses the signed release itself (file → `media`, web → `web`,
playlist → `media-schedule`). A `web` release shows a live website on a desktop
(Electron) node or a browser node (in an iframe); appliance nodes reject it.
Playlists may hold web media too; such schedules require the `web` feature.
Web thumbnails are 1920×1080 viewport captures taken by the controller with
headless Chromium on create, on `POST /media/{id}/refresh`, and every 6 hours
(`CUELIGHT_CONTROL_WEB_CAPTURE_BROWSER`, otherwise the first `chromium`/`google-chrome`
on `PATH`; without one only node captures are used). A node screenshot taken
while a screen shows the page replaces the thumbnail when newer, unless **Show QR** is on.

With **Allow remote control** on, the node opens a remote session for `web`
presentations and for any assignment with **Show QR**. The phone page at `/remote/{session}` has a **Trackpad**
mode with a relative cursor, tap to click, two-finger tap for right click,
hold-then-drag, two-finger or strip scrolling, a keyboard, and
Back/Forward/Reload. On `web` releases the player forwards these events to the
desktop renderer, which injects them as native input. Get a phone link for a
node's active session on the screen's **Remote** tab (`/screens/{id}/remote`) or with
`cuelight node remote-link NODE_ID`. **Show QR** keeps a code labeled **Remote** in the
bottom-right corner above apps, channels and media. The available controls depend on the player and content.

If phones use a different route to control, set `CUELIGHT_CONTROL_REMOTE_PUBLIC_URL`
to a trusted HTTPS origin such as `https://remote.example.org:8443` and restart
control. It defaults to `CUELIGHT_CONTROL_PUBLIC_URL` and changes only phone links
and QR codes. Serve only `/remote/{session}`, `/remote/assets/…` and the two
phone endpoints (`GET /api/v1/remote/sessions/{session}/controls` and
`POST /api/v1/remote/sessions/{session}/events`) from that origin. Forward
Authorization on the API calls and keep request headers and URLs out of logs.
On a private LAN without trusted TLS, `CUELIGHT_CONTROL_REMOTE_ALLOW_HTTP=on`
permits an HTTP phone origin. This exposes screen control to anyone who can
observe or modify that traffic. The controller itself still requires HTTPS.
Keep phone links and screenshots showing the code private. The player refreshes
the QR before the 12-hour session expires.

Remote settings stick to the screen: an assignment that omits `remoteInput`/`showQr`
(the bulk assign, `cuelight play`, `cuelight assignment set` without remote flags) keeps
the screen's current values, and the remote session — with every phone already
connected — carries over while remote control stays on. Turn it off explicitly with
**Allow remote control** unticked, `remoteInput: false`, or `--no-remote` (which also
ends connected phones; they must scan again after it is turned back on).
Remote sessions live in control's memory, so after a control restart or upgrade a
screen's session is recreated on demand (by its app page, `remote-link`, or the node)
and phones connected before the restart scan the new code once.

## Web apps with app access

A web media item can be given **app access** (`appAccess: true` on `POST /media` or
`PATCH /media/{id}`; web media only, default off; the **Cuelight app** toggle in the
library). Its signed `web` release then carries `appAccess: true` and `mediaId`.
When presenting it, the node mints a 24-hour app token (`POST /api/v1/player/app-tokens`
for desktop/appliance nodes, `POST /api/v1/browser-node/player/app-tokens` for browser
nodes, body `{mediaId}`, allowed only while its assignment targets that item) and opens
the page with `#cuelight-token=<token>&cuelight-api=<encoded API base>` appended to any
existing fragment. If minting fails the presentation fails. Tokens stop working when
the node is reassigned, revoked, or unregistered; the page renews with
`POST /api/v1/app/token:renew`.
The desktop player adds a public `cuelightLaunch` query parameter on each app
launch so reassigning the same page reloads it with the new grant. Ignore this
parameter when routing requests. The grant stays in the fragment.

The page calls the `/api/v1/app/*` endpoints with `Authorization: Bearer
<token>` (CORS `*`, no cookies): `app/context`, `app/media` (+ `/{id}`, `/content`,
`/thumbnail`; the last two also accept `?access_token=`), `app/playlists`, and
`app/remote/events` (long-poll the phone remote's events). The app handles input
itself. When the player draws the QR, `cuelightScreenContext` includes
`remoteQr: { drawnByPlayer: true, corner: "bottom-right", sizePx, heightPx, marginPx }`.
Leave `sizePx + marginPx` CSS pixels across and `heightPx + marginPx` up from the
bottom right for the code and its label. For players without a label, use `sizePx` for both dimensions.
The spec is served at `GET /api/v1/openapi.yaml`. An integration server uses a normal
operator token with `media_read` (plus `media_write` to create its web media item).

Cuelight Cable, the cable-TV guide, now lives in `projects/cuelight-cable` as an
example app built on this contract.

### Cache files for an app

Enabling **app access** alone does not authorize local playback. A
`security_admin` grants the backend of one published web item permission
to nominate ready library files. Use `--ready-files` for a trusted app
whose programming changes: this covers future uploads too. Only native
players that support managed caches receive this bridge. Others stream.
For a narrower grant, replace `--ready-files` with `--media-ids "$VIDEO,$AUDIO"`
using file **media** IDs, not asset IDs. Fixed grants also support desktop
0.7.0, which does not enforce fleet storage settings.

```sh
cuelight --json app-assets grant --app-media-id "$APP" --app-origin "$ORIGIN" \
  --deployment-id "$DEPLOYMENT" --ready-files
cuelight app-assets list
cuelight app-assets revoke "$GRANT_ID"
```

Store the one-time grant token only on the app server. The backend nominates
files with `POST /api/v1/app-assets/nominations` using the grant as a bearer
and the current screen's app token in `X-Cuelight-App-Token`. Send
`{deploymentId, assets: [{id, priority, sha256}]}` with priority 0 first.
For video, choose one entry from `media.renditions` (720p for smaller displays,
1080p for Full HD when available). Keep the media ID and use that entry's
`digest` for both `sha256` and `/app/media/{id}/content?v={digest}`. Omit
both selectors for the original. A stale digest is never substituted. Only files
covered by both the grant and the active assignment are eligible. Control
signs a short-lived list for that screen. Revoke and replace the grant to
change its allowlist. Reassign the published app after granting access so
the desktop player opens a new session. If the app is unavailable or the
screen's clock differs from Control's by more than 30 seconds, the player
waits and retries without a new assignment. Disconnected screens cannot
learn of revocation until they reconnect, but the list expires within six hours.

In the assigned desktop app's top frame, await
`window.cuelightAssets?.resolveAsset(mediaId, sha256)` for each file. Use
the returned URL directly in the media element. Never store it, log it or
forward it to another page. If absent or expired, use normal authenticated
streaming. A hit requires the exact digest; a replacement cannot reuse old
bytes. Browsers, Android and older players still use streaming.

The bridge belongs to the top document only. Same-origin HTTP frames in an
opted-in desktop app are sandboxed with opaque origins. Host interactive
frames on a separate origin, or check that they work without same-origin
storage, imports or parent access before opting in.

For a managed grant (`window.cuelightAssets?.managed`), the backend
sends `X-Cuelight-Managed-Cache: 2` with nominations. Keep a stable priority
order for up to 4096 files. Mark a file `streaming: true` while a separate
stream is open to prevent duplicate transfers. On the next open,
`joinAsset(mediaId, sha256)` can play a growing file. Fall back to streaming
if the file doesn't fit. A fixed grant instead allows up to 128 files,
each at most 512 MiB, using at most 1 GiB or a quarter of the cache budget.
Downloads are optional and yield to assigned content. Only passive media is cached, not
web pages or scripts. For offline startup use a direct **Cache then play**
file assignment instead.

Use `cuelight --json events "$NODE_ID"` and look for `app_assets_cache`.
`hits` and `misses` count lookups; `bytesFetched` counts downloads and
`bytesServed` counts local reads. These totals reset when the player
restarts. To check reuse, play a file twice and compare the two byte
counts: only `bytesServed` should increase on the second play.

### Custom phone controls

Serve `games/dungeon/` as a static HTTPS site on **its own origin**. Add its URL as web
media, turn on **Cuelight app** and assign it with **Allow remote control**. On the
screen's **Remote** tab, open the phone link. *The Bell Below* puts each room's choices,
health and inventory on the phone. You can also play with arrow keys and Enter, number
keys or a pointer. In Cable, tune a web programme with the same URL; the guide keeps
its app token and proxies just the tuned frame's controls. **Guide** exits the game.

Use `games/dungeon/sdk/controlset.js` as an ES module in your own app:

```js
import { connect } from "./sdk/controlset.js";
const phone = connect({ onControl(id, value) { if (id === "door") enter(value); } });
phone.set({ version: 1, title: "Crossroads", status: "HP 4 / 4", widgets: [
  { type: "choice", id: "door", label: "Which way?", options: [
    { id: "east", label: "Library" }, { id: "west", label: "Tower" }
  ] }
] });
```

Call `set` with a complete replacement whenever state changes, `set(null)` to hide it,
and `close()` when finished. The optional `onInput(event)` receives TV, text, pointer and
wheel events. For older players without `remoteQr`, direct apps can use
`onRemote(remote)` to draw a QR for `remote.url` when `remote?.showQr` is true.
Keep that phone link private.

The SDK renews the app token and registers controls at `POST /api/v1/app/remote/controls`.
The phone reads them with its session bearer at `GET /api/v1/remote/sessions/{sessionId}/controls`.
Actions use the usual event endpoint with type `control`, current `revision`, `controlId`
and a typed `value`. Controls expire after 65 seconds without renewal. The OpenAPI
`ControlWidget` schema lists button, choice, range, select, toggle and text fields.

## Compositions and temporary zones

**Library → Compositions** creates a reusable logical canvas with 1–16 named
layers. Each layer has a rectangle, stacking order, and optional default text,
web page, or library image/video. Empty layers are transparent; overlapping
rectangles are overlays, non-overlapping rectangles are zones. The editor offers
a full-screen page plus bottom-banner template and a numeric layout preview.

Assign by `compositionId` in the screen's content picker, a profile, or
`PUT /api/v1/nodes/{id}/assignment` (exactly one of `mediaId`, `playlistId`, or
`compositionId`). Control publishes an immutable signed `composition` release.
Saving a definition does not change an already-assigned screen: assign it again
to publish the new layout. The screen's **Zones** tab uses its assigned release,
not the latest edited definition.

```sh
cuelight composition create --file layout.json
cuelight composition list
cuelight composition show COMPOSITION_ID
cuelight play --composition COMPOSITION_ID NODE_ID
```

The layout JSON has `name`, optional `description`, integer `width`/`height`
(1–7680), and `layers`. A layer has `id`, `name`, `x`, `y`, `width`, `height`,
integer `zIndex`, optional `content`, `allowPlacements`, `allowedKinds`, and
`maxTtlSeconds`. Layer rectangles must stay inside the canvas. Content is
`{kind:"text",text}`, `{kind:"web",url}`, or `{kind:"media",mediaId}`; optional
literal `color`/`background`, `fontSize`, `fit`, and `muted` control presentation.
Text is never HTML. Media uses JPEG, PNG, WebP, or MP4 originals. The OpenAPI
schema describes bounds and content-specific fields.

### Temporary placements

Enable **Accept temporary content** on a zone and choose its allowed types and
maximum duration. Operators post content or clear it from **Screen → Zones**.
The base stays mounted while placement state arrives through a separate
authenticated long poll; placement writes do not republish a release or advance
the assignment generation. Desktop web zones have isolated persistent browser
storage, separate from ordinary web outputs and other zones.

```http
POST /api/v1/nodes/{nodeId}/zones/banner/placements
Authorization: Bearer <restricted-placement-token>
Idempotency-Key: <unique-operation-key>
Content-Type: application/json

{"content":{"kind":"text","text":"Dinner starts in ten minutes"},"ttlSeconds":120}
```

The response includes `id`, `assignmentId`, `zoneId`, and absolute `expiresAt`.
There is one current placement per zone: the newest accepted post permanently
supersedes the previous one, with no queue or later resurrection. Expiry reveals
the default content without reloading it. Players expire placements locally even
offline; unexpired state survives a control restart. Reassignment ends placements.
`DELETE /nodes/{id}/placements/{placementId}` clears that exact placement (404 if
already superseded or expired), never its successor. Operator-only
`DELETE /nodes/{id}/placements` clears all. Both mutations require an
`Idempotency-Key`. `GET /nodes/{id}/placements` returns the current snapshot.

```sh
cuelight placement post --zone banner --ttl 120 --text "Dinner starts in ten minutes" NODE_ID
cuelight placement list NODE_ID
cuelight placement clear --id PLACEMENT_ID NODE_ID
cuelight placement clear --all NODE_ID
```

### Agent credentials

**Screen → Zones → Agent credentials** issues a one-time secret confined to
that screen, selected zone IDs, content types, maximum placement duration, and
credential expiry. Definitions need `media_read`/`media_write`; operator placement
management needs `assignment_read`/`assignment_write`. Credential issuance also
accepts `security_admin`. Placement credentials have only `placement_write` and
cannot reassign screens, edit layouts, create credentials, or use other operator
APIs. Their placement reads are filtered to their granted zones.

```sh
cuelight placement token --zones banner --kinds text --max-ttl 120 --expires-in 3600 NODE_ID
cuelight placement tokens NODE_ID
cuelight placement revoke-token --id TOKEN_ID NODE_ID
```

API equivalents are `POST`/`GET /nodes/{id}/placement-tokens` and
`DELETE /nodes/{id}/placement-tokens/{tokenId}`. Only issuance returns the secret;
revocation prevents future writes. Clear an existing placement separately or let
its TTL expire. A placement cannot outlast the credential that posted it.

### TV and app compatibility

Browser nodes (including Fire TV Silk) and the Android TV/Google TV/Fire TV shell
render compositions; desktop nodes use native Chromium views. mpv-only/appliance
nodes reject the `composition` capability. All scale the logical canvas uniformly
to fit the display. Desktop captures include every composed layer; browser nodes
still cannot capture arbitrary cross-origin pages themselves.

Script-capable web placements additionally require `web-placements`. Ordinary
browsers and the isolated Android bridge advertise it; older Android shells do
not, so control rejects web placements and web-enabled agent credentials with
409 until the APK is upgraded. Text and media placements remain available there.
Decorative browser web layers are sandboxed without top navigation, popups, or
dialogs. Operator-selected base pages remain trusted content.
Native composition views use isolated sessions and deny web/device permission
requests, including camera, location, and notifications. Posting a web zone does
not grant device access.

For Skylight, use `https://skylight.edgecity.live/stream`, not its signed-in root
page. Browser/WebView embedding needs Skylight's deployment to allow the exact
composition host and every enclosing ancestor via its frame policy. The separate
Skylight change provides `SKYLIGHT_STREAM_EMBED_ORIGINS`; CueLight cannot override
those headers. Native desktop web layers are top-level views and do not need an
iframe grant. Skylight still requires working WebGL on the actual TV/player.

## Media delivery and caching

Set fleet defaults under **Settings → Saved files on screens**, or override
them on a screen's **System → Saved files** card. Automatic saving starts on
with an 8 GiB limit, 2 GiB minimum free and 2 Mbit/s for background transfers
(0 means unlimited). Playback takes priority. A screen without enough room
streams the overflow. To free space, turn saving off before **Clear saved files**;
otherwise the next programme can fill the cache again. Clears wait for an
offline screen to reconnect and keep files still needed for playback or rollback.

Use `GET` or `PUT /api/v1/cache-policy` for fleet defaults, or
`GET` or `PUT /api/v1/nodes/{nodeId}/cache` for one screen. Supply `enabled`,
`maxBytes`, `minFreeBytes` and `backgroundBytesPerSec` for the fleet; omitted
screen fields inherit the fleet setting. `POST /api/v1/nodes/{nodeId}/cache/clear`
queues a clear. Reads require `node_read`, writes `node_write`. Organizers can
read the same information through MCP `get_cache_policy` and `get_node_cache`.

- **Native players:** `stream` reads through a loopback proxy. A seek requests
  just the needed byte range; the server seeks directly into the file.
  `cache_then_play` verifies the signed release's files before playback and
  reuses local copies by SHA-256. An explicit `CUELIGHT_PLAYER_CACHE_MAX_BYTES`
  remains a hard local ceiling (positive byte count). Allow room for the
  current and incoming schedule windows together. The player evicts the
  oldest unpinned files first, protecting playback, rollback, active
  placements and in-flight downloads. If the batch cannot fit, the player
  streams media or schedules when the signed release allows it. It rejects
  cache-only releases rather than evicting live content.
- **Hosted browsers, smart TVs and Android WebView:** use online playback.
  Each media URL expires within two hours. Rotating or revoking the parent
  credential invalidates it immediately for new requests. The page refreshes
  URLs and resumes the same video at its previous position. Browser media
  responses prohibit storage. There is no persistent offline mode:
  a disconnected browser cannot check revocation. Use a native player with
  `cache_then_play` for offline files.
- **Replacing files:** upload the new bytes and publish the updated selection.
  Artifact URLs and ETags identify the bytes, not the filename or login.
  Cable can pass `?v=<SHA-256>` on media content requests; a stale revision
  returns 404. Native players and Cable revalidate cached responses.

**Before deploying on Saturn:** strip query strings, authorization headers
and referrers at the first ingress and in every downstream access log, trace
and error collector. Verify redaction before allowing media traffic. Rotate
any browser credentials used in older media URLs and reload those players.
The full node credential is accepted only as a bearer header.

For fast MP4 startup and joining in progress, move the `moov` index ahead
of the video data **before** upload or local registration. This remux copies
the tracks without re-encoding. Cuelight preserves the submitted bytes.

```sh
ffmpeg -i source.mp4 -map 0 -c copy -movflags +faststart ready.mp4
cuelight media upload ready.mp4
```

Reuse `cuelight media upload --idempotency-key KEY FILE` with the same key
and file to resume an interrupted upload.
To enable `cuelight media register-local`, set `CUELIGHT_CONTROL_MEDIA_ROOTS`
to a comma-separated list of absolute directories on the control host.

Control records source duration, video dimensions, and codecs from `ffprobe`
(or `ffmpeg` if `ffprobe` is not installed). The server uses the tools configured
for URL imports or finds them on `PATH`. Override either with
`CUELIGHT_CONTROL_FFPROBE_PATH` or `CUELIGHT_CONTROL_FFMPEG_PATH`. Unprobeable files remain usable, with
unknown duration.

Install FFmpeg with libx264 on the control host for video posters and seekable
H.264 MP4 renditions (up to 30 fps, 720p at about 2 Mb/s and 1080p at about
4 Mb/s). Control processes one file at a time, prioritizing posters. Uploads
can play from the original while processing. `get_media` and `list_media`
include ready renditions; pass their digest as `v` to `head_media_content`
or `get_media_content`. File duration and authored playback settings stay
on the original. Allow space in the temporary directory and CAS for encodes.

After starting the upgraded control, backfill existing files' metadata with
`cuelight-control media probe --missing` on the control host, using the same
`CUELIGHT_CONTROL_DATABASE_URL` and `CUELIGHT_CONTROL_CAS_PATH` as `serve`.

## Browser and smart-TV nodes

Any modern browser can be a node: control serves the `apps/website-node` build embedded
in its binary at `https://<public origin>/node/`. Local builds embed whatever
`pnpm build:web` (or `node scripts/embed-web.mjs` after building an app) copied into
`internal/control/webui/assets/`; a binary built without it serves a "web assets not
built" page there. The dev stack rebuilds and embeds it on `sdj cuelight-dev apply`.

1. On the TV (Samsung Tizen/LG webOS browser, Fire TV Silk, or any desktop
   browser), open `https://<public origin>/node/` (the TV must reach that origin with a
   certificate it trusts). Bookmark it or set it
   as the browser home page.
2. The screen shows a code such as `K7QM-4XPD` and a QR code for
   `/pair?code=…`. Enter the code and a name on the controller's **Pair a screen** page
   (or `POST /api/v1/browser-nodes/claims {"code","name"}`).
3. The TV saves a 30-day bearer credential in `localStorage`, renews it after 15
   days, and appears in node lists with `nodeClass: "browser"`. Assign media to
   it like any other node. Revoke it with `POST /api/v1/browser-nodes/{id}/revoke`
   or by unregistering the node. The TV notices within one assignment poll (about
   25 s) and shows a new code.

Press any remote button or tap once after loading to go full screen and turn on
sound. Browsers block both until the user interacts; until then video plays muted.
The screen wake lock is used where the browser supports it.

| Presentation | Browser node |
| --- | --- |
| `media`, `media-schedule` | `<video>`/`<img>`; formats depend on the browser's codecs |
| `web` | iframe; sites that send `X-Frame-Options`/`frame-ancestors` stay blank |
| app-access `web` | iframe with `#cuelight-token=…`; the page handles remote events itself |
| `composition` | Persistent clipped layers with independent expiring text, media, and web placements |

Remote input: media keys (Enter/Space, volume, mute) control playback. The Android
WebView shell injects native input. Plain browsers send `cuelight:input` messages
only to the assigned web origin; use the SDK's `onInput` callback to receive them.
Browsers cannot inject input into an arbitrary cross-origin page.
The build targets ES2019 with ES modules, which means Chromium 61+ or Safari 11+
(roughly Tizen 5+/2019 and webOS 5+/2020 TVs).

**Android shell:** see [Cuelight for Android](apps/node-android/README.md); 0.2.x installs from before the app-ID change need a one-time manual reinstall: uninstall the old app first, install the new APK, then set up and pair again.

## Desktop app: multiple networks

The Electron app (`apps/node-desktop`, macOS/Windows/Linux) turns a computer into a
node, and one app can belong to several Cuelight networks at once — e.g. a laptop on
both a home tailnet control and a venue LAN control.

**One-time reinstall:** desktop 0.2.x installs from before the app-ID change need a manual reinstall (Mac: delete the old `Cuelight.app`, then install the new DMG); the unchanged Cuelight user-data directory preserves networks and settings.

**Joining.** On a controller's **Pair a screen** page, *Create join link* mints a
one-time enrollment token and shows `cuelight://join?v=1&url=…&token=…[&ca=sha256:…]&name=…`
(copy button + QR). Opening the link launches (or focuses) Cuelight, which asks for
confirmation and this computer's name on that network, then runs
`cuelight-player provision --control-url … [--ca-sha256 …]` with the token in the
environment. You can also paste the link into the app. Control needs
`CUELIGHT_CONTROL_PUBLIC_URL` to emit links; `CUELIGHT_CONTROL_NETWORK_NAME` names the
network (default: the public URL host). `ca` is included when the last certificate in
`CUELIGHT_CONTROL_TLS_CERT_PATH` is self-signed — serve the full chain (leaf + root)
so the player can pin it; publicly trusted chains (e.g. `tailscale cert`) omit it and
the player uses system roots. Recovery tokens have no link: use *Advanced: recover or
enroll with a token* (control URL, token, optional CA SHA-256 fingerprint).

**Layout.** `settings.json` in the app's user-data directory holds preferences and the
membership list (`{id, name, controlUrl, displayBinding, pinned?, enabled}`); each membership
has `networks/<id>/{identity,state,logs}` and its own `cuelight-player` sidecar with its
own loopback renderer endpoint and token. A pre-multi-network install migrates its
`identity/`, `state/`, `logs/` into `networks/default` on first launch. Removing a
network stops its sidecar and deletes its directory (after confirmation).

**Local HTTPS tunnels.** For an existing SSH forward, add `tunnel` to just that
network in `settings.json` and restart the app. Set `host` to the original DNS name,
`port` to the HTTPS port, `localPort` to the port on `127.0.0.1`, and `spkiSha256`
to the standard base64 SHA-256 digest of the verified leaf certificate's DER
SubjectPublicKeyInfo. This preserves the site's origin on each launch, including
installer restarts. Only that network's web views use the forward and host pin.
Explicit Chromium `--host-resolver-rules` and `--ignore-certificate-errors-spki-list`
flags override the corresponding settings app-wide. Keep the forward running separately.

**Desired state.** `enabled` records whether a network should run: Start/Stop in the
setup window toggle it, newly joined networks are enabled, and every app launch —
including the restart after an update — starts all enabled networks. *Open Cuelight at
login* (`launchAtLogin`) is a single login entry for the app. Settings from builds with the
old `autoStart` flag migrate once: `autoStart: true` becomes `launchAtLogin: true` with every
network enabled; `false` leaves networks disabled until started.

**Displays and arbitration.** Each membership binds to `shared` (the primary display)
or a specific display; bindings to a disconnected display fall back to the primary.
Cuelight opens one output window per display in use. When several networks share a
display, the one whose sidecar most recently reported an assignment change
(`POST /v1/assignment`, ordered by its `changedAt`) is on air; the others are on
standby — their views stay loaded but hidden and muted, so switching is instant. A
**pin** (tray menu or setup window) keeps a network on its display regardless of newer
assignments elsewhere. Sidecars poll `GET /v1/output` and report `outputStandby` in their
capability report, so each controller can see when its screen is showing another
network. Esc on an output hides it until something new goes on air.

**Updates.** When control targets a newer version, the sidecar downloads and verifies the
platform's `latest*.yml` and referenced files into its state directory and calls
`POST /v1/software-update {version, feedDir}`. The [Linux kiosk](#raspberry-pi-and-linux-desktop-kiosk)
uses the supervised trial above. Interactive desktop installs serve that directory on loopback
to electron-updater (generic provider), which downloads it. Because an operator targeted that
version, a staged update installs after a 10 s countdown ("Updating to X — restarting in
N s" in the setup window and tray) whether or not something is on air; the restart takes a
few seconds and enabled networks start again in the new version. Requests not newer than
the running or already-staged version, or arriving during the countdown, are ignored.

**Packaging.** `pnpm --filter @cuelight/node-desktop dist` cross-compiles every sidecar
and runs electron-builder: macOS `zip` + `dmg` per architecture (arm64 and x64 rather than
universal: half the download, and electron-updater picks the matching zip from
`latest-mac.yml`), hardened runtime with `build/entitlements.mac.plist`, the bundled
`cuelight-player` signed with the app, notarization when `APPLE_API_KEY`/`APPLE_ID`/
`APPLE_KEYCHAIN_PROFILE` credentials are present (unsigned local builds still work);
Windows NSIS; Linux AppImage + deb. The placeholder `generic` publish URL only makes
electron-builder emit `latest*.yml`; the app sets its feed at runtime.

## Software updates

Every Cuelight release is a set of artifacts plus `cuelight-release.json`, a manifest
signed with the vendor release key. Control mirrors releases and decides which version
each screen should run; screens verify the signature themselves, so a control server can
choose among signed versions but never supply code.

**Getting releases onto control** (all three verify against the keys compiled into
`cuelight-control`; an artifact is stored in CAS only when its sha256 and size match):

- *Feed*: control fetches `CUELIGHT_CONTROL_UPDATE_FEED_URL` (default: the latest GitHub
  release's `cuelight-release.json`) 30 s after start and every
  `CUELIGHT_CONTROL_UPDATE_CHECK_INTERVAL` (default `6h`), downloading the artifacts from
  the same base URL. `CUELIGHT_CONTROL_UPDATE_CHECK=off` disables it. Failures never stop
  control; the last error shows on the **Software** page (and *Check now* retries).
- *Offline / CLI*: `cuelight-control updates import DIR` on the server (same env file as
  `serve`; needs `CUELIGHT_CONTROL_DATABASE_URL` and `CUELIGHT_CONTROL_CAS_PATH`), where DIR
  holds `cuelight-release.json` and any of its artifacts. Re-running is idempotent and fills
  in missing files; it exits non-zero if a file does not match the manifest.
- *Upload*: **Software → Import a release** in the controller (choose
  `cuelight-release.json` plus the release files), i.e. `POST /api/v1/software/releases`
  as streamed `multipart/form-data` with the envelope as the first part.

**Rolling out.** The Software page lists every screen's running version, newest installable
release, target, and status (`current`, `outdated`, `updating`, `failed`, `unknown`,
`unsupported`); screen tiles and screen pages show *Out of date*, *Updating*, *Update failed*,
and *Standby* (the screen's display is showing another network) badges. *Update* /
*Cancel* per screen, or *Update all outdated*, set targets (`PUT|DELETE
/api/v1/software/nodes/{id}/target`, `POST /api/v1/software/rollouts`, scope `node_write`).
Control refuses a target below the version a screen runs. A target reaches the screen as
`Assignment.software` (even without content assigned); appliances and the desktop app
download the signed envelope and artifacts from `/api/v1/player/software/*` over mTLS.
Browser nodes load the website-node build control serves and reload when control's
`X-Cuelight-Version` response header differs from their build (once per version, never
while showing a pairing code); in the Android shell they also hand a newer signed APK to
`CuelightAndroid.installUpdate`. Desktop and Android installer errors appear under
**Software** for the targeted version. A banner on every controller page announces an imported
release newer than the server itself.

**Pi maintenance windows.** Set `CUELIGHT_CONTROL_PI_UPDATE_WINDOW=America/Los_Angeles,10:00-11:00`
on control to schedule Linux arm64 desktop and appliance updates. Choose a local interval
of at least ten minutes within one day when the screens have power and can restart.
Leave it unset for immediate rollout. Targets persist outside the window. One online
screen downloads at a time, with two minutes between transfers to different screens.
Downloads pause three minutes before closing for the install and health check.
Interrupted transfers resume on a later turn. The controller shares a 512 KiB/s limit
across these updates and manual arm64 AppImage downloads.

**Get the app.** `/updates/{version}/{name}` serves imported artifacts and their signed
`cuelight-release.json` without authentication. New screens can verify and install the
mirrored release before enrollment. Linux arm64 and kiosk players only accept updates
from the enrolled controller, without redirects.

## Error reporting

Optional and **off by default**. Cuelight runs fully offline with no account, has no
built-in collector or project-owned reporting destination, and includes no usage analytics
in control, the controller, players, or browser nodes. An installation can explicitly
choose to send privacy-bounded error and panic reports to an OpenTelemetry collector
(OTLP/HTTP, e.g. Grafana Alloy, an OpenTelemetry Collector, or Grafana Cloud's OTLP
gateway):

| Variable (control: `CUELIGHT_CONTROL_…`, screen: `CUELIGHT_PLAYER_…`) | Meaning |
| --- | --- |
| `…ERROR_REPORTING` | `off` (default, also when unset) or `on` |
| `…ERROR_REPORTING_ENDPOINT` | Collector OTLP/HTTP base URL; reports are POSTed to `<URL>/v1/logs`. Required for `on` (startup fails with a configuration error otherwise). No credentials, query, or fragment in the URL. |
| `…ERROR_REPORTING_HEADERS` | Optional credentials in `OTEL_EXPORTER_OTLP_HEADERS` format, e.g. `Authorization=Basic%20BASE64`. Requires `https://` unless the collector is on loopback. Never printed. |
| `DO_NOT_TRACK=1` | Forces reporting off for that process, whatever the settings above say. |

- **Control**: `init --error-reporting on --error-reporting-endpoint URL`, or edit
  `DIR/cuelight-control.env` and restart. Compose: set `CUELIGHT_ERROR_REPORTING`,
  `CUELIGHT_ERROR_REPORTING_ENDPOINT`, `CUELIGHT_ERROR_REPORTING_HEADERS` in `.env`, then
  `docker compose up -d` (they replace the env file's choice).
- **Appliance screen**: add the `CUELIGHT_PLAYER_ERROR_REPORTING*` lines to
  `/etc/cuelight/minimal-node.env` and `systemctl restart cuelight-minimal-node`. The
  desktop app's player inherits the environment the app was started with.
- **Revoke** by setting `…ERROR_REPORTING=off` (endpoint and headers are then ignored) and
  restarting. `cuelight-control error-reporting status` / `cuelight-player error-reporting
  status` (with the service's environment loaded) prints the effective choice with
  credentials redacted; `… error-reporting test` sends one test record and reports whether
  the collector accepted it. A request already in flight can finish before shutdown;
  disabling does not erase reports already received.

A report is one OTLP log record with `service.name`, `service.version`, `os.type`,
`host.arch`, `error.type` (a fixed category such as `network`, `timeout`, `tls`,
`database`, `io.not_found`, `panic`, `other`), `app.diagnostics.kind` (`error`, `panic`,
`test`), `app.component`, and `app.operation` (fixed names). Panics add `exception.type`
(the Go type of the panic value) and `exception.stacktrace` (up to 32 `function:line`
frames). Not included in the log payload: error or panic messages, media or library
content, file paths, URLs, IP addresses, hostnames, tokens, node/user/installation IDs.
The chosen collector still sees transport metadata such as source IP and any
authentication headers you configure. Its operator controls retention and deletion.

What is covered: control's `serve` failures (exit 1), panics in the main serve path, HTTP
handlers, the release feed, web capture, and thumbnail backfill; the player's fatal run
error, and panics in its reconciler, update manager, desktop output watcher, and stream
proxy. Other goroutines (renderer schedules, per-request helpers), Go runtime fatal errors
(out of memory, concurrent map writes, deadlock), and external kills (`SIGKILL`, OOM killer,
power loss) are **not** captured; the journal still has them. Configuration errors at
startup (exit 2) are not reported. Reporting never changes behaviour: panics are re-raised
with the original value and stack, exit codes stay the same, and a slow or failing
collector is logged as a warning only. Limits: 3 s per request (2 s connect), no redirects
followed, at most 2 reports in flight, at most 10 per rolling hour (persisted in
`error-reporting.rate` next to control's `cas/` or the player's state file, so crash loops
cannot flood the collector), at most 16 KiB per report; extra reports are dropped, never
queued.

## License

Apache-2.0.
