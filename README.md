# Homelab Runtime

**Homelab Runtime is the open-core orchestrator and operator UI for
[StackKits](https://github.com/kombifyio/StackKits) — discover your servers,
reconcile drift, and run approved changes from one browser tab, self-hosted or
via <https://homelab.kombify.io>.**

## Install

On a Linux machine:

```bash
curl -fsSL https://raw.githubusercontent.com/kombifyio/Homelab/main/install.sh | sh
```

On Proxmox VE, Homelab creates the guest VM through the node's API and runs the
StackKit inside that guest; the hypervisor host is never the install target. See
[Run kombify on Proxmox VE](https://docs.kombify.io/guides/stackkits/proxmox).

![Photos running in the homelab after setup](https://docs.kombify.io/images/guides/photos/immich/web-01-photo.webp)

## Connect a homelab

Open the Homelab Runtime setup for your server at
<https://app.kombify.io/dashboard/tools/stack/connect>. On the server that
already runs the StackKits public package, run the command the setup shows, as
root:

<!-- public-path:begin connect -->
```sh
sudo stackkit connect --server https://homelab.kombify.io
```
<!-- public-path:end connect -->

Paste the one-time pairing at the hidden prompt. The command prints the result:
the server is bound to your account, and its state shows in kombify Cloud. A free
account is enough; changes beyond that stay with the paid plans.

For a Homelab Runtime you run yourself, copy the complete command and its `--server`
origin from that installation's own-server setup.

## Run Homelab Runtime yourself

Homelab Runtime is open source and keeps runtime data, identity, credentials and
infrastructure authority with the operator. The self-hosted edition runs with
`KOMBIFY_EDITION=selfhost-oss` (the default) and needs no kombify account and no
hosted kombify service.

```bash
cd deploy/selfhosted
cp .env.example .env
# When building from a source checkout, set IMAGE_TAG to a published vX.Y.Z tag.
# The .env.example attached to a GitHub Release already contains that tag.
# Generate one value each for HOMELAB_V2_SESSION_SECRET and POSTGRES_PASSWORD:
openssl rand -hex 32
# Generate HOMELAB_ENCRYPTION_KEY (exactly 32 text bytes):
openssl rand -base64 24
docker compose up -d
```

The default binds the HTTP and gRPC ports to localhost. Configure a trusted
reverse proxy and HTTPS before exposing the service beyond the host.

Keep the three generated secrets in `.env` stable and preserve them alongside
your data backups. `HOMELAB_ENCRYPTION_KEY` protects Wallet credentials and
the installation's Advanced signing key; replacing it makes retained secrets
unreadable. Runtime identity and monitoring data live in `homelab-data`, and
control-plane state lives in `homelab-postgres-data`.

The container starts as root to repair ownership under `HOMELAB_DATA_DIR`
(`/data` by default), then runs Homelab as UID `10001`, GID `10001`.
This also repairs volumes written by older images with IDs `100:101` or
`101:102`. Keep one Homelab container per data volume during the upgrade.
The repair does not follow symlinks or cross filesystem mounts. A mismatched
hard-linked file or a volume that refuses ownership changes stops startup
with an error. For a hard-link error, stop the container, replace the named
link with a separate copy of its contents, and restart. If the volume refuses
ownership changes, grant UID `10001` and GID `10001` access on the host first.
For a container explicitly started as a non-root user, prepare
the volume for that user's IDs before starting it.

`docker compose exec` uses the image's root user. To run an operator command
with Homelab's runtime identity, pass `--user 10001:10001`.

After the service starts, obtain the canonical bootstrap password in
your host terminal:

```bash
docker compose exec --user 10001:10001 homelab /app/homelab owner bootstrap
```

For a source installation, run `homelab owner bootstrap` under the installation's
operator account with its existing database and session configuration. This command
does not start another server or initialize a database. HTTP bootstrap reveal is
disabled. The command consumes an available envelope locally; if it expired or was
already consumed, it explicitly replaces the unclaimed bootstrap credential.
**That replacement immediately invalidates the previous bootstrap password.** It
refuses claimed or locked owners, and never returns a secret after a concurrent
change. Keep the printed value private; redirected output is refused.

Open `/client/local`, enter that bootstrap password and choose the owner's email
and permanent password. Then use that owner's current password when revealing a Wallet
credential; this requires no kombify Cloud account.

If owner creation succeeds but a compatibility profile or setup marker fails,
retry the same chosen email and password. The canonical owner must authenticate
before setup can finish; another email/password cannot replace it. The Windows
local client continues using its automatic OS-custodied device session.

## Windows local client

Download `kombify-Homelab-Setup.exe` from the
[latest release](https://github.com/kombifyio/Homelab/releases/latest) and
compare its SHA-256 with `SHA256SUMS.txt` from the same release. The
installer contains the server, the operator UI, and the database runtime; no
kombify account is required. Windows releases are intentionally unsigned and
include `UNSIGNED-WINDOWS-RELEASE.txt`; Windows SmartScreen may ask for
confirmation. A code-signing certificate is not a release prerequisite.

## Contributing and building from source

Local development, building from source (with no private registry, token, or
account required) and pull request rules live in
[CONTRIBUTING.md](CONTRIBUTING.md). See `BUNDLED-PACKAGES.md` for the
licenses of the bundled packages.

## Support, security, and license

- Documentation: [docs.kombify.io](https://docs.kombify.io)
- Support: `SUPPORT.md`
- Security reports: `SECURITY.md` (private vulnerability reporting or e-mail, never a public issue)
- License: `LICENSE` (dual Apache 2.0 / GPLv3, at your choice); the bundled
  Go source and npm release tarballs are listed with their licenses in
  `BUNDLED-PACKAGES.md`.

Public releases below `1.0.0` are development releases. Functional findings
are reported after publication; `1.0.0` and later require the stable release
gates before publication.
