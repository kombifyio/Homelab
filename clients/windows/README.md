# kombify Homelab Runtime Windows Client

Native Windows shell for kombify Homelab Runtime.

The product is called "Homelab Runtime" wherever a person sees it
(D-2026-12-24-18). There are two installers, both for the person's own computer:
one works without an account, one with the kombify account. Inside the build they
are the MSBuild property `DesktopEdition` with the values `Local` and `Cloud`,
`DesktopEdition.cs` (`local`, `cloud`), the installer file names, the
`windows-cloud-beta` feed and tags, upgrade codes, install folders, state paths
and the registry key; no person reads these words.

Both can stand on one PC. Installed apps then shows "Homelab Runtime" twice and
the publisher tells them apart: "kombify (without an account)" and "kombify
(with account)", in the language of the setup. The Start menu entry is "Homelab
Runtime"; the one installed second says "(without an account)" or "(with your
account)".

The reusable profile-validation and Windows secret-custody boundary lives in
`Kombify.Client.Shell`; Homelab-specific runtime supervision, routes,
branding and UI remain in `Kombify.Homelab.Client`. The shell also carries the
client of the desktop Companion's local interface (Companion AppLink v1,
`Kombify.Client.Shell/README.md`); the Homelab Runtime client references it from
source but has no Companion switch in its settings yet.

- `kombify-homelab-client.exe` is the WinForms/WebView2 desktop app.
- `homelab.exe` remains the runtime/CLI binary.
- The client reads `%LOCALAPPDATA%\kombify\techstack-client\client.json`.
- The Windows taskbar/application icon uses the navy kombify mark.
- Cloud access and refresh tokens are stored only as per-user Generic
  Credentials in Windows Credential Manager. `cloud-session.json` contains
  non-secret connection metadata and credential target names only.
- The local runtime session-signing secret, the local device-session token
  and the runtime encryption key (`HOMELAB_ENCRYPTION_KEY`, 32 bytes, used
  for Wallet, backup and StackKit custody) also live in Windows Credential
  Manager; none is written into the runtime data directory. A present but
  malformed encryption key stops the start instead of being replaced, because
  a new key could not read the retained encrypted data.
- On first local start the shell creates independent worker signing material in Windows Credential Manager for the installation. Subsequent starts reuse it. A malformed stored value stops startup. The two documented [worker settings](../../docs/CONFIGURATION.md#worker-secrets-proxies-body-bounds) take precedence when explicitly supplied. The offline first-start check expects a fresh profile without either setting. Reset removes the scoped entry with the other local credentials.
- `mode=local` starts the bundled `homelab.exe` when the local runtime is
  not already reachable, then opens `/client/local?client=windows`. That route
  asks where to start on a fresh profile. Choosing this computer uses the
  shell's device session without account creation or interactive login and can
  open the stack creation wizard. Returning local users go to the dashboard.
  Existing configurations pointing at the former default mode picker migrate
  to this local entry. Explicit Cloud and server configurations are preserved.
- Local mode runs the real Postgres-backed control plane against an embedded
  PostgreSQL 16 child process (`HOMELAB_EMBEDDED_POSTGRES=1`,
  `internal/localdb/embedded_postgres.go`). The installer carries the pinned
  PostgreSQL archive in `postgres\`; the shell sets
  `HOMELAB_EMBEDDED_POSTGRES_BUNDLE_DIR` to this directory. Startup extracts
  it into the user runtime directory without downloading binaries or writing
  to the installation directory. A missing bundle requires an installation
  repair. Data remains in the user runtime directory (`postgres\data`).
  There is no separate desktop data backend.
- `mode=cloud` of the Cloud edition signs in once per device
  (`desktop-device-sign-in.v1.md`, `desktop-device-sign-in.v2.md`). When the shared state
  names the account's device record and no session of its own is open, the client proves
  the device key (`kombify-device-v1`) to Homelab Runtime's own server
  (`POST /api/v2/auth/device/sign-in`), which forwards the proof to the Gateway, exchanges
  the assertion at Auth0 and answers with the product session cookies; no browser, loopback
  port or prompt, and no Auth0 refresh token is kept. Without a record the window opens its
  ordinary signed-out page and the person's own sign-in (system browser) is the one login;
  it never opens a browser by itself.
- A session this client already holds can be one from before that binding: its signed
  session cookie names no device, so removing the device could not end it. At start, when
  the shared state names the account's device record, the shell asks `GET /api/v2/whoami`
  what the session is bound to (`deviceId`, absent for a session that names none) and, for
  one that names none, runs the same device-key proof once; the server then answers with a
  session that carries the device, and the window imports it without a browser. A server
  that cannot be asked, or an unconfirmed answer, leaves the session exactly as it was and
  it is tried again at the next start; only a definite removed or unknown device ends the
  session, with the ordinary signed-out page and never a sign-in error (platform-mefvuk.1.1).
- A person's sign-out also takes this device out of the account's device list (v2 §8 step 2): the window reads
  the record the shared state named before `signed_out` is written, and the state is then read back until it says
  `signed_out`: that word queues the record and proves the device key to `DELETE /v1/devices/{id}` with
  `{"reason":"signed_out"}` and no nonce, because a removal only reduces rights; a sign-out that has not landed within
  20 s is queued anyway, and the next start resolves it. A definite answer (a 2xx,
  `device_unknown`, `device_revoked`) clears the queue; anything else (offline, 5xx, 429, a busy key store, a routing
  refusal) keeps it and the next start asks again, so the sign-out never waits for the Gateway, is never undone by it
  and shows no error. The state is read again before every request, so a sign-in another program wrote before the last
  read ends the removal; one that lands between that read and the request itself is the same window the Companion and
  the Workbench have. The record is the whole device's, so a removal ends every kombify program's session on it
  (`CloudDeviceSignIn.cs`).
- The hosted dashboard's Gateway calls need the person's kombify API access token, which the product
  session cookie is not. Inside the window the page never starts the Auth0 login that gets it in a browser
  (every Auth0 navigation would go to the system browser); it asks the shell
  (`kombify.homelab.gateway-token.read.v1`, bound to the document's revision and token like the device-context
  read). The shell proves the device key to `POST /api/v2/auth/device/gateway-token` with the window's
  session, holds the answered access token (at most 900 s, no refresh token) in memory only, reuses it until a
  minute before it expires and forgets it at every session change (sign-out, account change, new sign-in); a
  token of an earlier session is never delivered. Without a device sign-in of the window's account it
  answers "unavailable" (`ClientWindow.GatewayToken.cs`, platform-1fttu5). A status read
  (`kombify.homelab.gateway-token.status.v1`) tells the page that the shell supplies the token without
  minting one.
  Each new token spends one exchange of the device record's shared Gateway budget (12 per hour, 60 per day),
  so the shell mints only on the page's ask, a hidden page asks for none, a "fresh" ask replaces a held token
  at most once per token and only after five minutes, a budget refusal waits its `Retry-After` (one to
  fifteen minutes) and a definite refusal holds until the session changes. A token that says the person's
  e-mail address is not confirmed is replaced at a "fresh" ask up to four times an hour, one Gateway exchange
  window (30 seconds) apart, so a person who confirms it during the setup goes on without a restart.
  Known limit: a Wallet value release that needs a fresh second factor (step-up) stays refused inside the
  client: that step-up is an interactive Auth0 login, which the window does not start (it would complete in
  the system browser). Use the web app for such a release until the client has its own step-up.
- `mode=cloud` opens the Homelab Runtime Cloud web UI in WebView2; the separate
  device-code URL remains available for Cloud tool-token authorization.
- `mode=server` first loads `/.well-known/kombify-client`, rejects unknown
  fields, insecure remote HTTP, and origin mismatches, then persists only the
  public profile as `connection-profile.json`. It never navigates directly to
  an unverified raw server URL.

Cloud Connect registration, listing and confirmation obtain a short-lived access grant for the Windows native registration through `DeviceSignInExchange.PublicAssertionAsync`. The device's CNG key proves itself to the Gateway; the native client exchanges that assertion at Auth0, closes the resulting refresh family and caches only the access token in process memory. This Connect grant is never handed to the product WebView. No separate browser sign-in or Connect refresh token is stored. Prior Connect refresh credentials are retired after the first device grant; account and tenant checks still surround every operation.


The packaging and installer tools require PowerShell 7.5 or newer. This is a
tooling requirement only; the installed client does not depend on PowerShell.

Build and install locally:

```powershell
dotnet tool install --global wix --version 4.0.6
wix extension add WixToolset.Bal.wixext/4.0.6
pwsh -File .\scripts\package-windows-client.ps1
.\dist\windows-client\stage\install-windows-client.ps1 `
  -Launch
```

The same command also produces the public Windows release assets in
`dist\windows-client`:

- `kombify-Homelab-Setup.exe` — the default WiX/Burn installer: per user,
  below `%LOCALAPPDATA%\Programs\kombify\homelab`, no administrator rights
- `kombify-Homelab-x64.msi` — the per-user MSI
- `kombify-Homelab-Machine-Setup.exe` and `kombify-Homelab-Machine-x64.msi` —
  the all-users package for managed or IT deployment (Program Files, one
  elevation at install, no self-update)
- `kombify-homelab-client_<version>_Windows_x86_64.zip` — portable artifact
- `SHA256SUMS.txt`
- `UNSIGNED-WINDOWS-RELEASE.txt` on a local or public self-host build

Private Delivery signs the first-party executables before the zip and WiX
build, then signs the MSI, builds the Burn setup from that signed MSI, and
signs the setup in the order WiX v4 requires for a bundle with an attached
container: `wix burn detach` the engine, sign the engine, `wix burn reattach`
it, then sign the setup (packager phases `Stage`, `Archive`, `Bundle`,
`Reattach`, `Checksums`; platform-o5ul20). Signing the setup in place without
the detach and reattach breaks its container, and the setup then fails with
`Failed to resolve source for payload`. The per-user and the all-users MSI hold
the same files; the second takes the finished cabinets of the first
(`wix build -cabcache`). `scripts/test-windows-setup-install.ps1` installs and
uninstalls one setup quietly on a Windows machine and checks scope, registration
and files. Signed builds omit the unsigned marker. Local packaging and the public
self-host export stay unsigned. Verify the hashes before installing.

Cloud UI smoke:

```powershell
.\dist\windows-client\stage\install-windows-client.ps1 `
  -Mode cloud `
  -CloudUiUrl "https://homelab.kombify.io/login?manual=1&client=windows" `
  -Launch
```

Reset local test state without uninstalling:

```powershell
.\dist\windows-client\stage\reset-windows-client-state.ps1
```

The reset helper moves WebView2/session/runtime data into
`%LOCALAPPDATA%\kombify\techstack-client-backups\<timestamp>` and keeps
`client.json` by default. It deletes the scoped Cloud and local credential targets unless
`-PreserveCredentials` is explicitly supplied (`-PreserveCloudCredentials`
remains a compatibility alias).
Release/local-E2E automation may pass `-Discard` only for an isolated state
directory; normal resets preserve data in a uniquely named timestamped backup.
For a non-default installation, pass its exact `-InstallDir`; process shutdown
is restricted to that installation and the selected state directory.

### Backup scope (public beta Wave 1)

The beta backup is a documented copy of the state directory, not a backup
feature: quit the client, copy `%LOCALAPPDATA%\kombify\techstack-client` (the
database, `client.json` and runtime files) to a safe place, and copy it back to
restore. Credential Manager entries are not part of that copy; they stay with
the Windows account. Do not copy while the client runs. A client that finds
data written by a newer PostgreSQL major refuses to start and leaves the data
untouched. Real backup and restore is follow-on work.

Automated installed-client tests set `HOMELAB_CLIENT_STATE_DIR` to an
isolated random directory below `%LOCALAPPDATA%\kombify`; file state and
Credential Manager targets are both namespaced to that directory. The shell
refuses override paths outside that root. Normal installations keep the stable
default state and credential targets. The smoke refuses the normal product
state and installation without an override.

### Windows device lane (B2)

The `windows-device` lane of `.github/workflows/homelab-node-run-selfhosted.yml`
(`scripts/os-compat/windows-device-lane.sh` + `.ps1`) downloads the signed
`kombify-Homelab-Setup.exe` of one public release `vX.Y.Z` of
`kombifyio/Homelab`, the file people get, checks its
`SHA256SUMS.txt` digest, and runs `scripts/windows-client-installed-smoke.ps1`
with `-RequireSigned` and `-OfflineFirewallGroup` in the logged-on desktop session on
the owned Windows test device, without administrator rights. It checks Authenticode validity on setup, client
and runtime, offline local owner first start, retained identity and encrypted
Wallet state across restart, uninstall and clean residue readback.

Installed local smoke:

The focused PostgreSQL artifact probe is `mise run test:windows:postgres:offline`.
It prepares the pinned archive, then starts the production local store with a
fresh data directory and an unavailable download endpoint, checks SQL state
across restart, and verifies that a missing bundle cannot trigger a download.
It then runs the Wave 1 backup procedure on that store (copy the stopped state
directory, change the state, copy it back, start again) and requires a store
written by a newer PostgreSQL major to be refused with its files unchanged.
This probe does not establish full installed-client acceptance.

```powershell
.\scripts\windows-client-installed-smoke.ps1
```

The smoke packages the client, installs it (`-Installer portable`, the
default, into isolated user directories; `-Installer setup` through the shipped
`kombify-Homelab-Setup.exe` into its product location) and starts the
installed EXE. `-OfflineFirewallGroup` names the firewall group with which the caller
blocks all non-loopback traffic of the client, runtime and WebView2 for the whole run. It verifies the runtime version, full source revision
and PostgreSQL backend, then attaches to the actual installed WebView through
a temporary loopback debugging port (`LocalPort + 10`). The native shell must
open the dashboard using its own device session, without test-injected cookies
or manual account setup. With external browser requests blocked, the smoke
reloads the dashboard and opens Wallet and the Creation Wizard, then repeats
after a restart and checks that the local operator identity and an encrypted
Wallet item written on first start are unchanged. In setup mode it then runs
the shipped uninstaller and checks that the binaries are gone while the local
PostgreSQL data and the device credential remain. `-DiagnosticsDir` receives
the runtime and PostgreSQL logs before the isolated state is discarded.

`-SkipPackage` reuses the existing stage; `-ExpectedRevision` and `-Version`
bind it to the artifact being exercised (both otherwise resolve from `HEAD`).
`-RequireSigned` enforces valid Authenticode signatures on setup, client and
runtime. `-SpecTemplatesPath` passes same-release CI templates to the existing
packager. Provider lifecycle, signed updates and backup/restore remain separate
evidence. The local debugging setting exists only in the smoke process
environment and is restored during cleanup.

Client contracts (both editions, no installer is copied or run):

```powershell
dotnet run --project clients\windows\Kombify.Homelab.Client.ContractTests -c Release -p:DesktopEdition=Local
dotnet run --project clients\windows\Kombify.Homelab.Client.ContractTests -c Release -p:DesktopEdition=Cloud
```

The executable is a console program, not a `dotnet test` project. It needs a
Windows logon with Credential Manager and CNG; each edition runs only its own
contracts (Local: the local device-session entry, the local state root and
rollback recovery; Cloud: Cloud authority, Connect enrollment and the cloud
update feed), prints one PASS or FAIL line per assertion, and exits non-zero
after all of them ran. `scripts\windows-client-contracts-check.ps1` runs both
editions and is what CI's `windows-connect-contracts` scope runs.

Signed updates (DESKTOP-FOUNDATION-STANDARD.md §5.7):

- The shipped per-user installation (Setup.exe/MSI under
  `%LOCALAPPDATA%\Programs\kombify\homelab`, recorded as `InstallFolder` in
  `HKCU\Software\kombify\Homelab\<Local|Cloud>`) checks its channel after the UI is up by running
  `homelab.exe client-update`. The runtime binary embeds the Ed25519
  update key `kombify-desktop-update-2026-v1`, accepts only a manifest signed
  with it (`client-update-manifest.v1`), refuses downgrades and channels below
  `updateMinSupportedVersion`, and stages the installer below
  `<state>\updates\<version>` only after its size and SHA-256 match.
- Before applying an update, the client secures the signed exact installed
  version's recovery package under `<state>\updates\rollback\<version>`, kept once. The removal of the
  program takes these packages along (`--remove-setup-copies`, never during a rollback).
  Both MSI and Setup installations use this package, independent of the Burn
  cache. Missing recovery publication leaves the current installation usable.
  At the next start, the installed Go verifier authenticates both packages
  again before the client snapshots runtime data and starts the per-user
  Setup.exe (`/quiet`, no elevation). The handoff holds verified installer files
  against replacement and checks installer exit codes. Its own small window
  (`UpdateWindow` of `Kombify.Client.Shell`) says what is installed, stands until
  the updated client shows its window and brings it to the front once; a person
  who moved on to another program meanwhile keeps that one in front. If the new runtime
  fails its health check, the recovery cursor and snapshot remain until the
  previous version is reinstalled and its data restored before runtime startup.
  Older recovery cursors are migrated only after signed packages for both
  recorded versions are verified; missing historical manifests retain the
  cursor and snapshot and are retried at the next start.
- A staged update is offered in the app as one small "Restart to update"
  (shell bridge `kombify.homelab.shell.update.v1`, `ClientWindow.Shell.cs`);
  restarting starts the client again with `--restart-after <pid>`, so the new
  start waits for this one and its runtime to end before it applies the
  update. A "check for updates" control stays beside it in every state
  (`check-update.v1`): it asks the feed again, a newer release replaces the
  offer (the older staged package is dropped) and nothing installs by a check.
  The start after an applied update shows a short note once. The
  update also applies by itself at the next ordinary start. Pending recovery
  that cannot finish shows the shell's failure page with "Try again", which
  starts the client again; it is never a message box.
- A home used only at home ("lab.home") answers to names that only the DNS
  server on the home server knows, with certificates only the home's own root
  vouches for. The page offers "Set up this computer" for it
  (`kombify.homelab.shell.open-home.v1`, `HomeNames.cs`): the client reads the
  root certificate from the home server, compares it with the fingerprint
  Homelab received over SSH, starts itself once as administrator (one Windows
  prompt) and adds DNS rules for exactly these names and the certificate to the
  trusted roots of the computer, so every browser on it opens the home.
  Uninstalling the client removes the `homelab.exe` firewall rules (Local
  edition) and, when no other Homelab Runtime edition remains installed, removes
  computer-wide DNS rules (`StackKits <domain>`, including those added via
  `/device/setup`) and home root certificates (`kombify Homelab <domain>`) in a
  single elevated pass (`FirewallRules.cs`, `HomeNames.cs`; checks current-user
  HKCU and machine HKLM installs). Quiet per-user uninstall does not prompt; declining the
  administrator prompt leaves those Windows rules and certificate in place.
- Start, server and sign-in failures are the shell's own page
  (`RenderFailure`): one sentence in the Windows display language
  (`ShellMessages.*.resx`), "Try again", "Get help" (kombify.io/support, no
  account) and the technical reason with the runtime log behind "What
  happened". It follows the Windows light or dark app theme.
- When the product cannot be loaded, the window shows its own page instead of the browser's
  error page (`ClientWindow.Connection.cs`, `ConnectionProblem.cs`, `ConnectionPageMessages.*.resx`
  in all seven languages): what is wrong, "Try again", "Get help" and the reason behind "What
  happened" (with the product's address, never the page's). It tells apart no internet, no
  answer of kombify, of the person's own server or of the local runtime, a network that may
  want a sign-in, and a refused certificate. A refused certificate has no way past it. For a
  network sign-in the page opens a fixed plain address in the system browser; where Windows
  cannot tell (`GetNetworkConnectivityHint`, Windows 10 version 2004 or newer), the page names
  the sign-in as a possibility.
  It appears only when the top-level navigation brought the browser's error page
  (`ContentLoading.IsErrorPage`) with one of these reasons, when a gateway answered 502, 503,
  504 or 520 to 530 in the product's place, or when a redirect away from the product was
  refused and the window has nothing to show. A cancelled navigation, a frame, a download,
  the product's own error pages and a browser error page with another reason stay as they are.
  For as long as the page is shown, one watch asks the product's origin whether it answers,
  with the shell's own HTTP client, which holds none of the window's cookies: after about 2 s,
  then with growing waits up to about 60 s, and about a second after the network changed (at
  most every 30 s). Any HTTP answer except those of a gateway or a network sign-in opens the
  page the person wanted; after a form, a sign-out or a step of a sign-in it is the first page.
  On "Try again" a stopped local runtime is started again first.
  `scripts/preview-windows-client.mjs` shows the pages.
- After a sign-in in the browser was accepted, the window comes back in front
  (`WindowForeground` of `Kombify.Client.Shell`) as far as Windows allows it; otherwise its
  taskbar button asks for attention. The device's own sign-in and token renewals never do.
- `client.json` sets `updateManifestUrl` (default: the public
  `kombifyio/Homelab` latest release asset
  `kombify-homelab-windows-update.json`), `updateChannel` (`stable`) and
  `autoUpdate` (`false` opts out). The trusted key cannot be configured.
  Portable installations never update themselves. With no recovery pending,
  an unreachable update channel does not delay runtime startup. Pending
  recovery keeps the runtime stopped until authenticated recovery is possible.
- The private release publisher signs manifests for checksum-verified public
  release assets with
  `node scripts/new-client-update-manifest.mjs` (Ed25519; the private key is
  read from an environment variable and never printed or supplied to public
  tools). The exact public Go runtime verifies the retained and published
  manifest. An interrupted upload is reconciled by readback, never repeated
  blindly. Historical versions need their own verified recovery manifest;
  publishing a newer manifest does not supply one for an older release.

- An all-users installation (the `-Machine` package) and a portable copy never
  update themselves: the signed feed names the per-user setup, and running it
  over an all-users installation would create a second product. The
  administrator deploys new `-Machine` versions. Switching an all-users
  installation to per-user is an uninstall and a per-user install; the state
  below `%LOCALAPPDATA%\kombify` is kept by the uninstall.
- Cloud edition per-user installations use
  `%LOCALAPPDATA%\Programs\kombify\homelab-cloud` and
  `kombify-homelab-cloud-updater.exe`. The packager builds that helper
  from the same `client_update.go` consumer, without linking the local product
  runtime, database or provider entry point. The embedded update key is unchanged.
  The helper accepts only the `windows-cloud-beta` feed, channel `beta`, and
  the exact `windows-cloud-v<VERSION>/kombify-Homelab-Cloud-Setup.exe` asset.
  Signed Local or foreign-product installers are refused before handoff.
- Cloud edition rollback snapshots the edition/channel's client state, including its
  operator cache, while excluding the updates directory that holds recovery
  packages and the cursor. Recovery restores that state before WebView starts.
  An update is acknowledged after successful navigation to the Cloud product;
  WebView creation alone, an error response or an unavailable service does not
  acknowledge it. A failed WebView process or startup enters signed recovery.
  Portable Cloud installations still opt out, and saved opt-out choices remain.
- Delivery signs `kombify-homelab-windows-cloud-beta.json` for the per-user Cloud setup and
  publishes it with the exact `windows-cloud-v<VERSION>` release (recovery) and last on the
  rolling `windows-cloud-beta` release (the feed installed clients read). Installed
  update/rollback acceptance is separate release evidence.

Private Delivery (`.github/workflows/delivery-windows.yml`, group
`homelab-windows`) makes the edition with the kombify account
(`-DesktopEdition Cloud`, carrying the Companion and the Home Node root
filesystem). It Authenticode-signs the client and the update verifier, then the
MSI, the Burn engine and the Burn setup (above), and publishes them to
`kombifyio/Homelab` as the immutable prerelease
`windows-cloud-v<VERSION>`; the rolling prerelease `windows-cloud-beta` carries
the current per-user `kombify-Homelab-Cloud-Setup.exe` and
`kombify-Homelab-Cloud-x64.msi` (the downloads kombify Cloud links) and the
all-users `kombify-Homelab-Cloud-Machine-Setup.exe` and
`kombify-Homelab-Cloud-Machine-x64.msi`. Both move only forward and are read back
anonymously after the upload. Neither is ever the repository's latest release. The update-manifest
signature still verifies update origin and integrity.

The edition without an account is not part of a Delivery. The public release
builds it from the public source, and the same workflow signs those files with
the profile `public-selfhost` (`docs/RELEASE.md` "Publish the live version").
Local packaging stays unsigned.

Uninstall preserves runtime data, connection configuration and scoped
Credential Manager entries by default:

```powershell
.\uninstall-windows-client.ps1
```

Explicit full removal uses `-RemoveState`; the uninstaller validates that both
install and state paths are strict descendants of the Kombify LocalAppData
roots and refuses reparse-point boundaries. The
`windows-client-uninstall-check.ps1` gate proves retain-by-default and explicit
removal with isolated fixture paths.

## Companion in Settings

The client holds the desktop Companion's on/off switch and all of its settings
in its own Settings (`/settings?tab=companion`); Kubi has no window of its own
(`SETTINGS-CONTRACT`, AppLink v2). The tab exists only here, never in a
browser or the hosted web app, and only while a Companion is installed or this
installer carries one.

- **Page and shell.** The tab is drawn from Homelab Runtime's own settings components
  (`SettingsSection`, `SettingsRow`, `Switch` and the Appearance tab's choice buttons,
  `app/src/lib/components/settings/CompanionSettingsPanel.svelte`), with the labels in
  Homelab Runtime's own seven catalogs (`companion.settings.*`) and the controller, model and
  chord logic of the Brand UI package's unreleased `companion-settings` entry ported
  to `app/src/lib/settings/companion/` (its renderer, stylesheet and theme are not
  used; `app/scripts/check-settings-structure.mjs` fails on them). The adapter is
  the existing WebView2 bridge (`app/src/lib/client/companion-bridge.ts`).
  `ClientWindow.Companion.cs` answers seven fixed messages
  (`kombify.homelab.companion.{read,write,watch,watch-cancel,pick-folder,open-link,panel}.v1`),
  each bound to the current document's revision and token like the device-context
  read. It speaks AppLink v2 through `Kombify.Client.Shell`; no pipe, token,
  registry path or path of another program reaches the page. The folder picker is
  the native dialog, and a folder is written only when it is the one just picked
  or one the Companion itself reported. Only a link of the latest snapshot opens
  in the system browser.
- **In-app Companion** (workspace AppLink v2 "In-app Companion"). The Homelab
  panel has its own switch in the Companion control of the rail head (top bar on
  a phone): a preference kept on this device for this app's origin and browser
  profile, per signed-in owner (`app/src/lib/stores/companionPanel.svelte.ts`,
  default on), in the client, the browser and the hosted web app alike. The
  switch does not change where the panel may render: framed in the Cloud portal
  or in embedded mode the host shows its own Companion and Homelab mounts none,
  whatever the switch says. Switched off, a panel that has started stays
  mounted but minimised, hidden and inert, and takes no question from a screen;
  switched on again it shows the same conversation and unsent draft, local or
  kombify, because the page and the kombify Companion's frame were never
  replaced. Nothing of it is written to storage; a reload, a sign-out or a
  change between local and kombify answers ends it, and a panel that never
  started loads nothing until it is switched on. The same
  control's second switch is the Companion's `enabled` value, written through
  this bridge like the tab's row, and only when the person switches it; both
  can be on at once. The control reads and watches through the same controller
  as the tab, so its read is one of the reads the carried-installer upgrade
  below can answer; it starts no install of its own. The tab shows no
  `apps.showCompanion` row: no current kombify app's in-app panel follows it
  (Homelab and Paperwork have their own switch, the Workbench has no panel).
  The Companion still holds and reports the value, and the window still runs
  one `CompanionSettingsWatcher` from its start to its close and answers
  `panel.v1`, which the page no longer asks.
- **Carried installer.** No Companion version is typed and no digest is written in
  source: the client follows the Companion's releases. kombify-AI-Platform's
  `companion-desktop-carry.mjs` writes the derived record
  `homelab/.kombify/carried-companion-release.json` from it through a
  `fix(companion)` pull request labelled `merge-batch`, which makes Homelab Runtime a
  changed product for the slot; no build reads that record and nobody edits it. The release job `delivery-windows.yml`
  runs `scripts/read-companion-installer.ps1`, which resolves the newest
  published `companion-desktop-v<semver>` release of the private
  kombify-AI-Platform repository (highest version, no draft, tag present) with a
  `contents: read` token that is revoked before any third-party code of the job
  runs, downloads its MSI and the SHA-256 the release publishes with it, and
  verifies size and digest (and an artifact attestation when the release carries
  one). No release, no MSI or digest asset, a mismatch or a failed download
  stops the build with a message naming the release and the asset; there is no
  fallback to an older or cached Companion. It writes the generated
  `companion-carry.json` (version, tag, file, size, SHA-256) beside the MSI;
  `package-windows-client.ps1 -CompanionInstaller` verifies the pair again,
  embeds the file in the client and stages both under `companion\` beside it,
  and the build log and job summary say which Companion the client carries
  (`COMPANION_RESOLVED`, `COMPANION_CARRIED`). Switching on while no Companion is
  installed, or while an older one is, runs `CompanionInstaller.InstallAsync`
  (per user, no elevation, digest checked on the handle msiexec reads); for an
  older one that is the MSI's own `MajorUpgrade` under its fixed UpgradeCode, so
  the person's Companion settings and sign-in stay. The same or a newer installed
  Companion is left alone. Two more triggers use the same path, once per client
  start and never in a loop: the start of the client, when a Companion is
  installed for this Windows user (whichever kombify client recorded it) and is
  older than the carried one, and a settings read the installed Companion
  answers with `unsupported_version` (an AppLink v1 Companion), after which the
  read is repeated once. A failed upgrade leaves what is installed, is logged in
  `companion.log` with msiexec's exit code and is retried at the next start.
  Nothing is upgraded when no Companion is installed. The page has no
  installing state, so a held read answers after the upgrade. A running
  Companion is ended before the MSI runs and started again after it when its
  switch is on (`CompanionInstaller`, Kombify.Client.Shell 0.1.0-alpha.8). The
  client then writes `enabled=true`, which also
  writes its registration under `HKCU\Software\kombify\CompanionDesktop\Clients`.
  A build without the generated file (the public export, a development build)
  has no Companion tab unless one is already installed. Uninstalling the client
  leaves the Companion; it removes itself once no registered client exists.
- **Open in app.** `kombify-homelab://open/?route=%2Fsettings%2Fcompanion`
  (Cloud: `kombify-homelab-cloud`) opens Settings > Companion in the running
  instance, or starts the client there. The client registers its scheme once a
  Companion exists, at start and after a switch-on, as `"<exe>" --activate "%1"`:
  a start with `--activate` reads exactly the one argument after it as the URL and
  loads the configuration as for a start without arguments, so a URL cannot add
  switches. Two more routes are on the closed list for the Companion's plus button:
  `/servers/connect` opens Connect server (install command and pairing code, "Add a
  device") and `/monitoring` the monitoring page ("Server status"). Any other route
  only brings the window to the front.

## Home Node (WSL2)

"Set up Home Node…" in the window's system menu (Alt+Space) provisions the isolated Linux node a Home PC runs Homelab in. It imports a dedicated `kombify-home-node` WSL2 Ubuntu distribution below the client state directory (never the person's own Ubuntu), merges `[boot] systemd=true`, `[interop] enabled=false`, `appendWindowsPath=false` and `[automount] enabled=false`, `mountFsTab=false` into its `/etc/wsl.conf` without dropping other settings, and runs the embedded bootstrap: native Docker Engine (`docker.io` and `docker-compose-v2`; a Docker Desktop CLI or context is refused), then the Guard through the `install.sh` carried in the signed client. The pairing token and the installer reach the node on standard input only; the installer is never fetched from the server, and the node checks its SHA-256 before running it, so a newer installer on the server does not stop an installed client. The token is never written to disk, logged or put on a command line.

Only enabling the WSL2 feature changes Windows, and only when it is missing: `wsl --install --no-distribution` asks for permission once and needs a restart. The Ubuntu WSL root filesystem is staged as `home-node\ubuntu-base-amd64.tar.gz` (with its generated `home-node-rootfs-carry.json`) when the packager receives `-HomeNodeRootfs`; a build without it (the public export, a development build) asks for an installation repair instead of importing. Isolation is proven, not assumed: after the node restarts, a check fails the setup (before the pairing token is sent) unless no Windows drive is mounted in the node (`/proc/self/mounts` shows no `drvfs`, `virtiofs` or 9p `aname=drvfs` outside WSL's own `/usr/lib/wsl`, `/init`, `/mnt/wsl` and `/mnt/wslg` shares) and `WSL_INTEROP` is unset in its login shell, so code in the node can neither read `/mnt/c` nor run Windows programs.

**Carried root filesystem.** The signed build (`delivery-windows.yml`, job `package-and-publish`) runs `scripts/read-home-node-rootfs.ps1`, which pins Canonical's Ubuntu 26.04.1 LTS WSL image (`ubuntu-26.04.1-wsl-amd64.wsl`, the Ubuntu baseline default, ~418 MB) by exact version, size and SHA-256 in source, downloads it from `releases.ubuntu.com` (never from Render), verifies the digest before use, confirms it against Canonical's published `SHA256SUMS` and writes `home-node-rootfs-carry.json` beside it. A digest mismatch, a missing digest or a size difference deletes the file and fails the job. The packager verifies the file against that record again, stages both under `home-node\` and so the zip, the MSI and the Burn setup carry the Home Node. The image is not signed (it is data, not a first-party PE). To move the pin, change the version, size and SHA-256 in the script together, and the notice in `THIRD-PARTY-NOTICES.md`. The image already ships `systemd=true` in `/etc/wsl.conf`, which the bootstrap requires; the Home Node bootstrap has not yet run on 26.04.1 on a real Windows host.

Pairing is one click in the Cloud edition when the window holds the product session and this device's sign-in record names the same account: the dialog shows no token field, and "Set up" asks `POST /api/v2/home-node/pairing` for a ten-minute, single-use token with the session cookies and a fresh DPoP proof of the device key (the server forwards the proof to the Gateway as the device sign-in does and mints only for this device and account); the token stays in memory and goes straight to the provisioner. The Local edition, a Connected window without a session or device record, and a definite refusal keep the pasted token from Homelab (Add a device).

A desktop PC is not a 24/7 host: the node and its apps pause while the PC sleeps or is shut down. The dialog says so and points at moving to a dedicated server. The engine in `Kombify.HomeNode` builds and plans on any host; a real WSL2 provisioning run needs Windows.

Elevation: the Home Node runs unelevated except for one step. The host probe reads, without administrator rights, whether WSL answers (`wsl.exe --status`) and whether Virtual Machine Platform is enabled (`Win32_OptionalFeature` through CIM). Only when either is missing does the plan contain the visible step "Enable WSL2 (Windows asks for permission once)", which starts exactly `wsl.exe --install --no-distribution` with the `runas` verb: one UAC prompt, for that command alone. Windows then needs a restart, and setup continues unelevated afterwards (import, configuration, Guard bootstrap, per-user keep-alive task). When both are already enabled there is no prompt at all. Declining the prompt stops the setup with nothing changed.

Keep-alive: WSL stops a distribution 15 to 20 seconds after its last `wsl.exe` client process exits, and the Guard goes offline with it. The node therefore stays up while the PC is on and you are signed in to Windows, with no `.wslconfig` change, no machine-wide service and no elevation. While the client runs (at start, and right after a successful setup) it holds one hidden `wsl.exe -d kombify-home-node --exec /bin/sleep infinity` child in a Windows job object with kill-on-close, so it ends with the client; the child's standard input is closed and it carries no token. Setup also registers one per-user logon task, `kombify Home Node keep-alive <user tag>` (the tag is a short hash of the Windows user's SID, so users never touch each other's task; the principal is that SID; least privilege, hidden, no time limit, `conhost.exe --headless wsl.exe ...`), and starts it once; running setup again replaces that one task. The task is removed when the node is created again and when the client starts and finds the `kombify-home-node` distribution gone. The Cloud zip installer now copies the carried `home-node\` root filesystem like the MSI does.
