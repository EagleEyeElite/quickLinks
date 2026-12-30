# Quick Links 🔗
Quick Links is a dynamic backend service that efficiently manages and redirects URL paths.

## Prerequisites
Before you begin, ensure you have the following installed on your system:
- [Docker](https://docs.docker.com/get-docker/)
- optional: [Make](https://www.gnu.org/software/make/)

## Getting Started

### Quick Start
- To start up the application on port 80:
  ```bash
  cp .env.example .env
  docker compose --profile production up
  ```

### pgAdmin Access

**Production (k8s):** Login via Authelia OAuth2 at https://pgadmin.gated.conrad-klaus.de (Tailscale-only).
- Authentication: Authelia SSO (internal email/password login is disabled)
- Master password: `test`
- OAuth2 config: [`pgadmin/config_local.py`](pgadmin/config_local.py)
- Authelia OIDC client `pgadmin` is registered in the Authelia config (`authelia.configuration.yml`)

**Local development:** [Database](http://localhost:8082/) default credentials:
  - user: `admin@example.com`
  - pw: `admin`

  
  or with make
  ```bash
  make production
  ```

### Deploy to Kubernetes (Helm)

The whole stack — app, Postgres, and pgAdmin — is one Helm chart under `chart/`
(mirrors the `hanna` chart). Deploy/upgrade to the k3s cluster:

```bash
helm upgrade --install quick-links ./chart -n quicklinks
```

The read-only Grafana DB password is not in this repo: personal-infrastructure
owns it (Pulumi config `quicklinks:grafanaRoPassword` → Secret
`quicklinks-grafana-ro`), and the chart reads that Secret at deploy time. Render
without a cluster with `--set grafana.offlineRender=true`.

#### Rotating the Grafana password

```bash
NEW=$(openssl rand -base64 24)
# in personal-infrastructure:
pulumi config set --secret quicklinks:grafanaRoPassword "$NEW" && pulumi up
# then here:
kubectl exec -i -n quicklinks deploy/db -- sh -c \
  'psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
  <<< "ALTER ROLE grafana_ro PASSWORD '$NEW';"
helm upgrade --install quick-links ./chart -n quicklinks
```

The datasource Secret updates and Grafana's sidecar reloads it.

The image must be built for the cluster's arch and pushed first:

```bash
docker buildx build --platform linux/arm64 \
  -t registry.k8s.gated.conrad-klaus.de/quick-links:latest --push .
kubectl rollout restart deployment/quick-links   # pull the new :latest
```

Config lives in [`chart/values.yaml`](chart/values.yaml) (image tags, hosts,
rate limit, resources). The Postgres/pgAdmin PVCs carry `helm.sh/resource-policy:
keep`, so `helm uninstall` never deletes your data.

### Development
- To start up the development environment with hot-reload (port `8080`):
  ```bash
  make dev
  ```

### Debugging
- To start the debugging environment with remote debugging tools (application on port `8080`, debugging on port `8083`):
  ```bash
  make debug
  ```

### Management Commands
- To stop all containers but keep volumes:
  ```bash
  make down
  ```

- To stop all containers and remove all volumes (full cleanup):
  ```bash
  make clean
  ```

### Creating secure (unguessable) links

The app looks links up by `sha256(path)` only (uniform timing, see below). The
plain path is stored next to the hash so the Grafana dashboard can show real
links; a `CHECK` constraint keeps the two consistent (`db/init_db.sql`).

Mint a random link (22 characters, about 129 bits: letters and digits without
the look-alikes 0 O I l, no `-` or `_`) and register it (`--apply` writes it to the
database through `kubectl exec -n quicklinks deploy/db`; without it the
script prints the SQL):

```bash
python3 generateLinks.py add --title "Thesis QR (printed)" --host qr \
    --to https://example.com --used-on "QR code inside printed master thesis" \
    --group "Thesis" --apply
```

`--host` (`goto`/`qr`) only sets which domain the dashboard shows; every link
works on both. Omit `--to` for a *parked* link (404 until it gets a
destination, scans still counted). `--path home` registers a short vanity link
instead — guessable by design, so not secret.

#### Many links at once, in groups

Links can be filed in groups and subgroups, any depth, e.g. one group per
application: `Applications/Mistral`, `Applications/Mistral/Printed`. The
Grafana dashboard's **Group** filter then shows all links of a group (its
subgroups included), which of them were clicked and when; links never clicked
are listed with 0.

Write one file per application (format: [`links.example.txt`](links.example.txt)):

```text
[Applications/Mistral]
CV        | https://portfolio.conrad-klaus.de/cv | CV PDF, page 1
Portfolio | https://portfolio.conrad-klaus.de    | cover letter
host: qr
QR code   |                                      | printed letter (parked)
```

and create them all in one transaction:

```bash
python3 generateLinks.py batch applications/mistral.txt --apply
```

It prints every link of the file with its URL, `+` for new ones. Re-running is
safe: a title already in its group is kept as it is, so add lines and run it
again. To file existing links in a group (by path):

```bash
python3 generateLinks.py move --group "Business cards" q9vpA x6W5s --apply
```

In SQL (pgAdmin), `link_group('Applications/Mistral')` returns a group's id,
creating missing levels, and the view `link_group_tree` lists every group with
its full name ([`db/migrations/2026-12-30_link_groups.sql`](db/migrations/2026-12-30_link_groups.sql)).

The SQL by hand, if needed:

```bash
kubectl exec -i -n quicklinks deploy/db -- sh -c \
  'psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"'
```

### Security model (short version)

- **Unguessability, not secrecy of existence.** A redirector must answer
  "does this resolve?" (303 vs 404), so existence can't be hidden — instead
  paths are random (about 129 bits), making enumeration infeasible.
- **Uniform lookups.** Every request hashes the path and does one exact-match
  lookup on a fixed-length key, so hit/miss timing is indistinguishable.
- **Not leak-proof, on purpose.** Paths and destinations are stored in plain
  text (for the dashboard, and because the app must send the destination). A
  copy of the database reveals working links; keep backups protected.
- **Rate limiting.** A per-client Traefik `rateLimit` middleware
  (`chart/templates/app.yaml`) throttles probing, keyed on the real client IP via
  `Cf-Connecting-IP` (trustworthy behind the `cloudflare-only` allowlist).
- **No secret in logs.** The path is never logged.

### Tips for generating QR Codes

- [QR Generator](https://www.qrcode-monkey.com/)