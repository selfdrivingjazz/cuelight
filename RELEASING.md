# Releasing Cuelight

A release is a GitHub release `v<version>` on `selfdrivingjazz/cuelight` holding every
artifact plus `cuelight-release.json`, the manifest signed with the vendor release key.
Control servers, appliances, the desktop app, and the Android shell trust only manifests
that verify against the keys compiled into `internal/updates`.

**One-time app-ID migration:** desktop and Android 0.2.x installs from before the switch to `com.selfdrivingjazz.cuelight` / `com.selfdrivingjazz.cuelight.node` must be reinstalled manually once rather than self-updated. On Mac, delete the old `Cuelight.app` and install the new DMG; the unchanged Cuelight user-data directory keeps networks and settings. On Android, uninstall the old app first, install the new APK, then set up and pair the screen again.

**Upgrading control to 0.7.0:** deploy and verify Cuelight control 0.7.0 before Cable 0.4.0. Cable sends `frameOrigin` when importing a web page so control can check whether the site permits embedding in the guide. Older controllers reject this argument. Back up both services first. If reverting both, restore Cable before control.

**Upgrading control to 0.5.2:** back up the PostgreSQL database and controller state together before starting the new binary. Running Cuelight apps briefly reload the same content so their players can obtain assignment-bound credentials.

**Migrating older installations to program signals:** complete this migration before the 0.7.0 upgrade. Deploy a Cable version supporting both protocols first. Back up the database, controller state and grants. In the Cable bridge grant replace `tune` with `node_signal`, `program_state` and `launch_program`, rename `cableMediaId` to `programMediaId`, and set `nodeIds` to the permitted screen IDs (or `["*"]` for all) and `signalTypes` to `["cable.tune.v1"]`. Restart control with the new binary and grants together. Already-open guides use Cable's translator; no assignment refresh is required. Check the guide's state before retrying an in-flight tune. For rollback restore the old grants with the matching binary and database before reverting Cable.

**Rollback:** stop control and record each node’s highest desired and observed generations and placement revision. Restore the matching pre-upgrade database, state and binary. Copy acknowledged events since the backup into the restored database for matching node IDs and event epochs. Before restarting, republish every restored assignment above both the saved and restored generations, carrying the release, delivery mode, remote settings and placements forward. Advance placement revisions above both values as well. Players ignore previously accepted generations and do not resend acknowledged events. Check fresh event acknowledgements, observed generations and original content digests after restart.

## Cut a release

```sh
node scripts/set-version.mjs 0.3.0          # VERSION + every package.json (Android reads VERSION)
node scripts/check-version.mjs
git commit -am "release 0.3.0"
git push origin main                         # wait for ci to go green
git tag v0.3.0 && git push origin v0.3.0     # starts .github/workflows/release.yml
```

A version with a `-` suffix (`0.3.0-rc.1`) is published as a GitHub prerelease.

For an upgrade notice, add a paragraph starting with `**Upgrading control to X.Y.Z:**` above. The release workflow prepends the matching paragraph to GitHub's generated notes.

You can also start a release from the Actions tab or `gh workflow run release.yml -f
version=0.3.0 [-f skip_mac=true]`; it builds the selected branch (default `main`) and
creates the tag on that commit when publishing. `skip_mac=true` leaves out the macOS app
(for when the Apple secrets are unavailable); desktop Macs then cannot update to that
version.

## What CI does

`.github/workflows/ci.yml` (pushes to `main`, pull requests; Linux only): `go build`,
`go vet`, `go test` against a PostgreSQL 17 service (`CUELIGHT_POSTGRES_TEST_DSN`),
`goreleaser check`, `check-version.mjs`, `pnpm install --frozen-lockfile`, the
`@cuelight/api-client` generated-types drift check, `pnpm -r typecheck`, `pnpm -r test`.

`.github/workflows/release.yml` (tags `v*`, or manual):

1. **prepare** — the tag (or `version` input) must equal `VERSION` and every
   package.json (`check-version.mjs --expect`). `scripts/client-builds.sh` then decides
   which macOS, Windows and Android jobs run: a client is rebuilt only when something it is built from
   (the desktop app, the Go packages in its bundled player, `go.mod`/`go.sum`, the
   lockfile; or `apps/node-android`) changed since the newest release that shipped it.
   Version-only `package.json` bumps don't count. Linux desktops ship on every release;
   other screens keep the last compatible build, which control reports as current.
   `-f rebuild_clients=true` forces every client build.
2. **go** — `scripts/build-release.sh`: web apps embedded into `cuelight-control`,
   GoReleaser archives and `.deb`s for control, CLI, and the player appliance bundle.
3. **desktop-mac** (`macos-15`) — sidecars for arm64 and x64, then one electron-builder run
   producing `zip` + `dmg` for both architectures and a single `latest-mac.yml`, signed
   with the Developer ID certificate and notarized. Fails if any Apple secret is missing
   unless `skip_mac`.
4. **desktop-windows** — NSIS x64 installer + `latest.yml` (unsigned: SmartScreen warns on
   first install).
5. **desktop-linux** — AppImage + deb on `ubuntu-24.04` (x64, `latest-linux.yml`) and
   `ubuntu-24.04-arm` (arm64, `latest-linux-arm64.yml`). The shared Linux workflow
   extracts both AppImages on native runners and checks the feed, kiosk installer
   and stamped player before publishing. All six files are signed as `desktop`
   artifacts; no separate kiosk feed or signing key is needed.
6. **android** — `assembleRelease` signed with the release keystore →
   `Cuelight-<v>-android.apk`.
7. **publish** — collects every artifact into one flat `dist/`, removes electron-builder
   by-products, signs `dist/cuelight-release.json` (`cuelight-release manifest`, which
   refuses unknown file names), verifies it against the files, and runs `gh release
   create v<v>` with everything.

**Linux arm64 kiosks.** The publish job downloads the signed manifests and
AppImages of the last two stable releases. `cuelight-release manifest --pi-bases DIR`
expects one previous release per subdirectory; it verifies the signature and
image before using `zstd --patch-from` and checks reconstruction before signing.
A patch saving less than 10% is omitted. The signed release still contains
the full AppImage; older clients ignore the extra `pi-delta-*.cpb` assets.
Mirror the patches where available. An absent patch is optional; a present
one must verify. The Pi checks its exact local base,
patch signature, chunks and final AppImage before the normal A/B trial.

An operator can place a **separately signed** `pi-setup.cpb` alongside the
stable release before `cuelight-control updates import DIR`. It contains
site-specific setup files, not credentials. Keep it off GitHub. Import verifies
the header against the release's Linux arm64 image and checks every chunk
before replacing `/updates/<version>/pi-setup.cpb`. Importing a different
setup for that version replaces the site profile, not the software release.
The setup route has the same access and Pi bandwidth budget as the installer.

Upgrade control before using the setup route. Back up its state and database
together, restart only control, check health and import the signed release.
A range request for bytes 0–3 of the setup must return 206 and four bytes.
Check existing assignments and playback before targeting any kiosk. Players
on 0.6 and 0.7.0 use the full installer; patches take effect on a later upgrade
from a patch-capable player. To revert control, use the rollback procedure
above. The older controller will not serve the setup archive.

Check a published release locally:

```sh
gh release download v0.3.0 -R selfdrivingjazz/cuelight -D /tmp/cuelight-0.3.0
go run ./cmd/cuelight-release verify --manifest /tmp/cuelight-0.3.0/cuelight-release.json --dir /tmp/cuelight-0.3.0
```

**Actions minutes.** The repo is private, so macOS minutes bill at 10× and Windows at 2×.
A release that rebuilds clients costs roughly one macOS job (signing + notarization,
~15–25 min → 150–250 billed minutes) plus one Windows job; server-only releases skip
both. CI stays on Linux for that reason. Use `skip_mac=true` for test releases.

**Actions storage.** Each job hands its files to `publish` as a run artifact (up to ~1 GB per
release, mostly the mac zip+dmg). The published GitHub release holds the files, so `publish`
deletes the run's artifacts as its last step, and every upload sets `retention-days: 1` so a
failed run's artifacts expire the next day. Release assets do not count against Actions
storage; the pnpm/Go caches have their own free 10 GB per-repo limit.

## GitHub secrets

| Secret | Contents |
| --- | --- |
| `CUELIGHT_RELEASE_SIGNING_KEY` | PKCS#8 PEM of the Ed25519 release key |
| `CUELIGHT_ANDROID_KEYSTORE_BASE64` | `base64` of the Android release keystore (`.jks`, alias `cuelight`) |
| `CUELIGHT_ANDROID_KEYSTORE_PASSWORD` | store and key password of that keystore |
| `CSC_LINK` | `base64` of the Developer ID Application certificate + private key (`.p12`) |
| `CSC_KEY_PASSWORD` | password of that `.p12` |
| `APPLE_API_KEY` | text of the App Store Connect API key (`AuthKey_<id>.p8`) |
| `APPLE_API_KEY_ID` | that key's Key ID |
| `APPLE_API_ISSUER` | the App Store Connect Issuer ID (UUID) |

### Apple (macOS signing and notarization)

Needs an Apple Developer Program membership (Account Holder or Admin for the certificate).

1. **Developer ID Application certificate.** On a Mac, Xcode → Settings → Accounts →
   Manage Certificates → `+` → *Developer ID Application* (or create it at
   developer.apple.com → Certificates with a CSR from Keychain Access). In Keychain
   Access, under *My Certificates*, select "Developer ID Application: … (TEAMID)" together
   with its private key, *Export 2 items…* as `cuelight-developer-id.p12`, and set a strong
   password.
2. **App Store Connect API key** (notarization). App Store Connect → Users and Access →
   Integrations → App Store Connect API → Team Keys → `+`, role *Developer*. Download
   `AuthKey_<KEYID>.p8` (only downloadable once) and note the **Key ID** and the
   **Issuer ID** shown above the key list.
3. Store them:

   ```sh
   R=selfdrivingjazz/cuelight
   base64 -i cuelight-developer-id.p12 | tr -d '\n' | gh secret set CSC_LINK -R $R
   gh secret set CSC_KEY_PASSWORD -R $R          # paste the .p12 password
   gh secret set APPLE_API_KEY -R $R < AuthKey_KEYID.p8
   gh secret set APPLE_API_KEY_ID -R $R --body KEYID
   gh secret set APPLE_API_ISSUER -R $R --body 00000000-0000-0000-0000-000000000000
   ```

   Then delete the local `.p12` export (keep the `.p8` in the password manager with the
   IDs). Re-export and update `CSC_LINK`/`CSC_KEY_PASSWORD` when the certificate expires
   (5 years); revoke and replace the API key if it leaks.

### Release signing key (custody and rotation)

The Ed25519 key signs every `cuelight-release.json`; anyone holding it can ship code to
every screen. It lives offline at `~/.config/sdj/cuelight/release-signing.key` (owner's
machine, `0600`, backed up in the password manager) and in the
`CUELIGHT_RELEASE_SIGNING_KEY` secret. Never commit it or paste it into a log.
Its public half is compiled into `internal/updates` (`trustedKeys`, id `cuelight-2026a`),
and `release.yml` signs with `--key-id cuelight-2026a`.

Clients only accept key ids they were built with, so rotation takes two releases:

1. Generate the new key and its public value:

   ```sh
   openssl genpkey -algorithm ed25519 -out ~/.config/sdj/cuelight/release-signing-2027a.key
   openssl pkey -in ~/.config/sdj/cuelight/release-signing-2027a.key -pubout -outform DER | tail -c 32 | base64
   ```

2. Add `"cuelight-2027a": "<base64>"` to `trustedKeys` next to the old id and ship a
   release still signed with the old key. Wait until the fleet runs it.
3. Switch `CUELIGHT_RELEASE_SIGNING_KEY` (`gh secret set CUELIGHT_RELEASE_SIGNING_KEY -R
   selfdrivingjazz/cuelight < new.key`) and `--key-id` in `release.yml`; release.
4. Once nothing older than step 2 remains, drop the old id from `trustedKeys`.

If the key leaks, do the same immediately and remove the old id in the step 2 release;
nodes that never install it must be updated by hand.

### Android keystore (custody)

`~/.config/sdj/cuelight/android-release.jks` (alias `cuelight`) with its password in
`android-release.password`, backed up in the password manager; CI has it as
`CUELIGHT_ANDROID_KEYSTORE_BASE64` / `CUELIGHT_ANDROID_KEYSTORE_PASSWORD`
(`base64 -w0 android-release.jks | gh secret set CUELIGHT_ANDROID_KEYSTORE_BASE64 -R
selfdrivingjazz/cuelight`). Android only installs updates signed with the same key, so losing
it means every Android screen must uninstall and reinstall. It cannot be rotated in place.

## Offline servers

A control server without internet access cannot poll the GitHub feed. On a connected
machine:

```sh
gh release download v0.3.0 -R selfdrivingjazz/cuelight -D cuelight-0.3.0
```

Copy the directory to the server (it must contain `cuelight-release.json`; include the
artifacts your screens need, or all of them) somewhere the control account can read, then
run the import as that account with the same environment as `serve` (Debian package
layout shown):

```sh
sudo -u cuelight-control sh -c 'set -a; . /var/lib/cuelight-control/cuelight-control.env; exec cuelight-control updates import /srv/cuelight-0.3.0'
```

It verifies the signature against the compiled-in keys and every file against the
manifest, stores the artifacts, and is safe to re-run to add missing files. Set
`CUELIGHT_CONTROL_UPDATE_CHECK=off` on such servers. Alternatively upload the files on the
controller's **Software → Import a release** page.
