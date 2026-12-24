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

A Homelab Runtime you [run yourself](#run-homelab-runtime-yourself) shows its own
command under "Connect server". It installs what the server needs, so StackKits need
not be there before, and it needs no kombify account.

## Run Homelab Runtime yourself

Homelab Runtime is open source and keeps runtime data, identity, credentials and
infrastructure authority with the operator. The self-hosted edition runs with
`KOMBIFY_EDITION=selfhost-oss` and needs no kombify account and no hosted
kombify service. The compose file sets it; set it yourself when you start
Homelab Runtime another way, or the buttons that restart, stop and start an app
are refused.

You need a computer with Docker Engine and Docker Compose. Get the two files of
the latest release and check them; the file `default.env.example` becomes `.env`:

```bash
mkdir homelab && cd homelab
release=https://github.com/kombifyio/Homelab/releases/latest/download
curl -fL --proto '=https' -O "$release/docker-compose.yml" -O "$release/default.env.example" -O "$release/SHA256SUMS.txt" &&
grep docker-compose.yml SHA256SUMS.txt | sha256sum --check &&
grep default.env.example SHA256SUMS.txt | sha256sum --check &&
cp default.env.example .env
```

Both files have to answer `OK`. Otherwise do not go on; download them again.

(In a source checkout both files are in `deploy/selfhosted`, the second one as
`.env.example`; set `IMAGE_TAG` to a published `vX.Y.Z` tag there.)

Open `.env` in an editor and fill in five generated values:

```bash
# One value each for HOMELAB_V2_SESSION_SECRET, POSTGRES_PASSWORD,
# HOMELAB_DATABASE_PASSWORD and HOMELAB_WORKER_TOKEN_SECRET:
openssl rand -hex 32
# HOMELAB_ENCRYPTION_KEY (exactly 32 text bytes):
openssl rand -base64 24
```

Then give Homelab its address as described next, and start it:

```bash
docker compose up -d
```

### Give Homelab an HTTPS address

A server you connect receives its commands from Homelab and proves who it is
there. It does that only over HTTPS with a certificate it trusts, never over plain
HTTP. Without an address Homelab opens at `http://localhost:5260` on its own
computer only and shows no command to connect a server.

The compose file brings the HTTPS part. It needs the ports 80 and 443 of the
computer that runs Homelab. Choose one of the two ways and set both lines in `.env`,
the address without a port.

**In your home network, without a domain of your own.** Use the IP address of the
computer that runs Homelab, and let your router always give it the same one:

```bash
HOMELAB_PUBLIC_ORIGIN=https://192.168.178.20
COMPOSE_PROFILES=https
```

Homelab then makes its own certificate authority, which other devices do not know
yet. After `docker compose up -d` write its certificate to a file:

```bash
docker compose cp https:/data/caddy/pki/authorities/local/root.crt homelab-ca.crt
```

Copy `homelab-ca.crt` to every server you want to connect and make it trusted
there **before** you run the command Homelab shows. On Debian and Ubuntu:

```bash
sudo install -m 644 homelab-ca.crt /usr/local/share/ca-certificates/
sudo update-ca-certificates
```

Import the same file as a trusted certificate authority on the devices you open
Homelab with; until then the browser warns. The directory `https` next to
`docker-compose.yml` holds the authority and its private key: keep it private and
keep it with your backups. With a new authority every server has to trust it again.

**With a domain.** Let the name point to the computer that runs Homelab, and make its
ports 80 and 443 reachable from the internet. The certificate comes from Let's Encrypt
by itself, and servers and browsers trust it already:

```bash
HOMELAB_PUBLIC_ORIGIN=https://homelab.your-domain.net
COMPOSE_PROFILES=https
```

If you already run a reverse proxy with a trusted certificate, leave
`COMPOSE_PROFILES` empty, set only `HOMELAB_PUBLIC_ORIGIN` and let the proxy forward to
`http://127.0.0.1:5260`. Never publish that port itself: it speaks plain HTTP.

After a change in `.env` run `docker compose up -d` again and open Homelab at the
new address.

### First start

Keep the five generated secrets in `.env` stable and preserve them alongside
your data backups. `HOMELAB_ENCRYPTION_KEY` protects Wallet credentials and
the installation's Advanced signing key; replacing it makes retained secrets
unreadable. Runtime identity and monitoring data live in `homelab-data`, and
control-plane state lives in `homelab-postgres-18-data`.

Homelab runs with a restricted database login that cannot change the schema or
its own rights. Before every start the service `homelab-database` prepares that
login, applies the migrations of the release and ends; only this service gets the
database administrator password (`POSTGRES_PASSWORD`). If Homelab does not start,
read `docker compose logs homelab-database` first.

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

### Update

These steps update an installation of 0.51 or later. Homelab is not available
until the last step ends. Run them one after the other in the same terminal, in
the directory that holds your `docker-compose.yml` and `.env`.

An installation of 0.49 or earlier (then named Techstack) uses other names for
its settings and volumes and cannot be updated this way. Leave it as it is and
install this release in another directory.

#### 1. Stop Homelab

The backup and the move to a newer PostgreSQL need a stopped database.

```bash
docker compose down
```

#### 2. Make a backup

This copies the settings, the runtime data and the database into a new directory.
It holds your secrets, so keep it private. Go on only when the last line is
`Backup complete`.

```bash
backup="backup-$(date +%Y%m%d-%H%M%S)"
mkdir -m 700 "$backup" &&
cp -a docker-compose*.yml .env "$backup/" &&
docker compose run --rm --no-deps -T --entrypoint tar homelab -czf - -C /data . > "$backup/homelab-data.tar.gz" &&
docker compose run --rm --no-deps -T --entrypoint tar postgres -czf - -C /var/lib/postgresql . > "$backup/database.tar.gz" &&
echo "Backup complete: $backup"
```

#### 3. Take over the new release

Name the release you update to in the first line. The other lines replace
`docker-compose.yml`, set the new `IMAGE_TAG` and add the two secrets that
installations before 0.63 do not have yet.

```bash
release=vX.Y.Z
files="https://github.com/kombifyio/Homelab/releases/download/$release"
curl -fL --proto '=https' -O "$files/docker-compose.yml" -O "$files/SHA256SUMS.txt" &&
grep docker-compose.yml SHA256SUMS.txt | sha256sum --check &&
sed -i "s/^IMAGE_TAG=.*/IMAGE_TAG=$release/" .env &&
for name in HOMELAB_DATABASE_PASSWORD HOMELAB_WORKER_TOKEN_SECRET; do
  grep -q "^$name=." .env || printf '\n%s=%s\n' "$name" "$(openssl rand -hex 32)" >> .env
done
```

The file has to answer `OK`. Otherwise do not start Homelab; run the lines again,
or take `docker-compose.yml` back from the backup.

If you had changed `docker-compose.yml`, make your changes again in the new file.
Leave out what you had added, there or in a `docker-compose.override.yml`, only
to make 0.51 to 0.57.3 start: the new file contains it.

#### 4. Start Homelab

```bash
docker compose pull
docker compose up -d
```

The restricted database login is created by this start, also in a database that an
earlier release filled; its tables and data stay and need no manual SQL.

The database is PostgreSQL 18. An installation that still has PostgreSQL 17 is
moved by this start: it exports a copy of the old database, imports the export
into the new volume `homelab-postgres-18-data` and compares every table before
the new database opens. Until it is finished this needs free disk space of about
twice the size of the database. Follow it with:

```bash
docker compose logs postgres-17-export postgres-18-import
```

If a step fails, Homelab does not start and the reason is in these logs. The old
volume `homelab-postgres-data` is mounted read-only and never changed. Correct
the cause and run `docker compose up -d` again, or go back to the release before
as described below.

- `HOMELAB_EXPECTED_DATABASE_IDENTITY`, if you set it, needs the new value that
  the import prints. Homelab refuses to start with the old one.
- Roles, passwords, `ALTER SYSTEM` settings and `pg_hba.conf` move along. Changes
  made by hand in `postgresql.conf` do not; repeat them in the new volume.
- When PostgreSQL 17 ran again after the move, both volumes hold different data
  and the next update stops. Run `docker compose down`, then remove the volume you
  do not want to keep with `docker volume rm`: the 18 volume to move the
  PostgreSQL 17 data again, the 17 volume to stay on 18.

Keep the old volume until you have checked the installation and made a new
backup. Then `docker compose down`, remove it with `docker volume rm` (its name
ends in `_homelab-postgres-data`) and start again.

#### If 0.51 to 0.57.3 never started

The `docker-compose.yml` of these releases misses a setting. PostgreSQL starts,
but `homelab` restarts again and again and logs
`hosted runtime requires HOMELAB_DATABASE_MIGRATION_MODE=verify`. Do the same four
steps with the same `.env`; the database is still empty and nothing is lost. Then
set up the owner as after a new installation, starting with
`docker compose exec --user 10001:10001 homelab /app/homelab owner bootstrap`.

#### Go back

To return everything to the state of the backup, name its directory in the first
line. `docker compose down --volumes` deletes the present data of this installation;
it runs only when both archives of the backup are there.

```bash
backup=backup-YYYYMMDD-HHMMSS
tar -tzf "$backup/homelab-data.tar.gz" > /dev/null &&
tar -tzf "$backup/database.tar.gz" > /dev/null &&
docker compose down --volumes &&
cp -a "$backup"/docker-compose*.yml "$backup"/.env . &&
docker compose run --rm --no-deps -T --entrypoint tar homelab -xzf - -C /data < "$backup/homelab-data.tar.gz" &&
docker compose run --rm --no-deps -T --entrypoint tar postgres -xzf - -C /var/lib/postgresql < "$backup/database.tar.gz" &&
docker compose up -d
```

## Windows local client

Download `kombify-Homelab-Setup.exe` from the
[latest release](https://github.com/kombifyio/Homelab/releases/latest) and
compare its SHA-256 with `SHA256SUMS.txt` from the same release. The
installer contains the server, the operator UI, and the database runtime; no
kombify account is required. The setup is signed: Windows names
`MARCEL KOMBAECHER, Softwaredevelopkment` as its publisher. A release whose
Windows files are not signed says so in its text and carries
`UNSIGNED-WINDOWS-RELEASE.txt`; Windows then names the publisher as unknown.

## Contributing and building from source

Local development, building from source (with no private registry, token, or
account required) and pull request rules live in
[CONTRIBUTING.md](CONTRIBUTING.md). See `BUNDLED-PACKAGES.md` for the
licenses of the bundled packages.

## Support, security, and license

- Documentation: [docs.kombify.io](https://docs.kombify.io)
- Support: `SUPPORT.md`
- Security reports: `SECURITY.md` (private vulnerability reporting or e-mail, never a public issue)
- License: `LICENSING.md` (dual Apache 2.0 / GPLv3, at your choice); the bundled
  Go source and npm release tarballs are listed with their licenses in
  `BUNDLED-PACKAGES.md`.

Public releases below `1.0.0` are development releases. Functional findings
are reported after publication; `1.0.0` and later require the stable release
gates before publication.
