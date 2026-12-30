"""Create quick links: one, or many at once from a file, filed in groups.

    # one link
    python3 generateLinks.py add --title "Thesis QR (printed)" --host qr \\
        --to https://example.com --used-on "QR code inside printed master thesis" \\
        --group "Thesis"

    # many links (see links.example.txt), straight into the database
    python3 generateLinks.py batch applications/mistral.txt --apply

    # file existing links in a group
    python3 generateLinks.py move --group "Business cards" q9vpA x6W5s --apply

Without --apply each command prints the SQL instead (pipe it into psql
yourself). --apply runs it in one transaction through
`kubectl exec -n quicklinks deploy/db` (kubectl and the cluster's kubeconfig
needed; $KUBECTL names another kubectl).

A batch can be run again: a line whose title already exists in its group is
kept as it is (same link, same destination), so you can add lines to a file
and re-run it. The result lists every link of the file, new and kept.

Groups are paths: "Applications/Mistral" is the subgroup Mistral of
Applications; missing levels are created (db function link_group(),
db/migrations/2026-12-30_link_groups.sql).

Paths: the default is a cryptographically secure, unguessable path
(generate_secure_path: 22 chars from `secrets`, about 129 bits). Only letters
and digits, without the look-alikes 0 O I l (the Base58 alphabet) and without
- or _, so a link can be read out or typed without doubt. --path
(or a fourth field in a batch line) registers a short vanity link instead:
guessable by design, so not secret. generate_unique_link() is the old short
generator (the `random` module, NOT secure): vanity use only.

The service looks links up by sha256(path) only (see db/init_db.sql); the plain
path is stored alongside for the dashboard.
"""

import argparse
import hashlib
import os
import random
import re
import secrets
import subprocess
import sys

HOSTS = {"goto": "goto.conrad-klaus.de", "qr": "qr.conrad-klaus.de"}
BASE_URL = f"https://{HOSTS['goto']}"
PSQL = 'psql -v ON_ERROR_STOP=1 -X -q -tA -F "\t" -U "$POSTGRES_USER" -d "$POSTGRES_DB"'


def generate_random_string(length=5):
    characters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
    random_string = ''.join(random.choice(characters) for _ in range(length))
    return random_string


def generate_unique_link(base_url=BASE_URL, length=8):
    # Short, guessable, NOT cryptographically secure. Vanity use only.
    random_string = generate_random_string(length)
    return f"{base_url}/{random_string}"


# Base58: digits and letters without 0 O I l, which are easy to mix up.
SECURE_ALPHABET = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"


def generate_secure_path(length=22):
    # 22 chars from a 58-letter alphabet = 22 * log2(58) = 128.9 bits of CSPRNG
    # entropy (secrets.choice), as much as the former 128-bit base64url paths.
    return "".join(secrets.choice(SECURE_ALPHABET) for _ in range(length))


def quote(s):
    return "NULL" if s is None else "'" + s.replace("'", "''") + "'"


def group_sql(group):
    return f"link_group({quote(group)})" if group else "NULL"


def check_group(group):
    if group is None:
        return None
    parts = [p.strip() for p in group.split("/") if p.strip()]
    return "/".join(parts) or None


def check_url(url):
    if url and not re.match(r"^https?://\S+$", url):
        raise ValueError(f"not an http(s) URL: {url!r}")
    return url or None


def sql_for(path, redirect_url, label=None, description=None, display_host=HOSTS["goto"], group=None):
    """Return the INSERT that registers `path` -> `redirect_url`.

    The app looks the link up by sha256(path); the plain path is stored too, for
    the dashboard only. `label` is the link's human title (defaults to NULL).
    `display_host` is the domain the link is handed out on (display only — every
    link works on both goto. and qr.).
    `description` records where the link is physically deployed (e.g.
    'BusinessCard v1') — internal-only, shown in the gated Grafana dashboard.
    `redirect_url` may be None to register a "parked" link with no live
    destination yet (the app 404s but counts the scan as a hit).
    `group` files it in a group ("Applications/Mistral", created if missing).

    With a title, nothing is inserted when its group already holds a link of
    that title (so a batch can be re-run). A path another link has makes the
    database refuse the whole transaction.
    """
    path_hash = hashlib.sha256(path.encode()).hexdigest()
    g = group_sql(group)
    return (
        "INSERT INTO redirects (path_hash, path, display_host, redirect_url, label, description, group_id) "
        f"SELECT '{path_hash}', {quote(path)}, {quote(display_host)}, {quote(redirect_url)}, "
        f"{quote(label)}, {quote(description)}, {g} "
        + (f"WHERE NOT EXISTS (SELECT 1 FROM redirects WHERE label = {quote(label)} "
           f"AND group_id IS NOT DISTINCT FROM {g})" if label else "")
        + ";"
    )


def report_sql(links):
    """SELECT listing the given (group, title) links: group, title, URL,
    destination, and whether this run created it."""
    rows = ", ".join(f"({quote(title)}, {group_sql(group)}::int)" for group, title in links)
    return (
        "SELECT coalesce(t.path, '(no group)'), r.label, 'https://' || r.display_host || '/' || r.path, "
        "coalesce(r.redirect_url, '(parked)'), CASE WHEN r.created_at = now() THEN 'new' ELSE 'kept' END "
        f"FROM redirects r JOIN (VALUES {rows}) AS want(label, gid) "
        "ON r.label = want.label AND r.group_id IS NOT DISTINCT FROM want.gid "
        "LEFT JOIN link_group_tree t ON t.id = r.group_id ORDER BY 1, r.created_at, 2;"
    )


def parse_batch(text, group=None, host="goto"):
    """Parse a batch file. Lines:

        # a comment
        [Applications/Mistral]                      <- group for the lines below
        host: qr                                    <- domain for the lines below
        Title | https://destination | used on | vanity-path

    Only the title is needed: no destination = a parked link, no path = a
    secure random one. Returns a list of dicts.
    """
    links, seen = [], set()
    for n, raw in enumerate(text.splitlines(), 1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        try:
            if line.startswith("[") and line.endswith("]"):
                group = check_group(line[1:-1])
                continue
            m = re.match(r"^host:\s*(\S+)$", line)
            if m:
                if m.group(1) not in HOSTS:
                    raise ValueError(f"host must be one of {', '.join(HOSTS)}")
                host = m.group(1)
                continue
            fields = [f.strip() for f in line.split("|")]
            if len(fields) > 4:
                raise ValueError("at most 4 fields: title | destination | used on | path")
            fields += [""] * (4 - len(fields))
            title, url, used_on, path = fields
            if not title:
                raise ValueError("a title is needed")
            if (group, title) in seen:
                raise ValueError(f"title {title!r} twice in group {group or '(no group)'}")
            if path and not re.match(r"^[A-Za-z0-9._~-]+$", path):
                raise ValueError(f"path {path!r}: letters, digits and . _ ~ - only")
            seen.add((group, title))
            links.append({"group": group, "title": title, "url": check_url(url), "used_on": used_on or None,
                          "path": path or None, "host": HOSTS[host]})
        except ValueError as e:
            sys.exit(f"line {n}: {e}")
    if not links:
        sys.exit("no links in the file")
    return links


def apply_sql(sql):
    kubectl = os.environ.get("KUBECTL", "kubectl")
    cmd = [kubectl, "exec", "-i", "-n", "quicklinks", "deploy/db", "--", "sh", "-c", PSQL]
    r = subprocess.run(cmd, input=sql, capture_output=True, text=True)
    if r.returncode != 0:
        if "redirects_pkey" in r.stderr:
            sys.exit("a path is already taken by another link (a vanity path?): nothing changed")
        sys.exit(f"database refused it, nothing changed:\n{r.stderr.strip()}")
    return r.stdout


def print_report(out, summary=True):
    rows = [l.split("\t") for l in out.splitlines() if l.strip()]
    if not rows:
        return rows
    width = max(len(r[1]) for r in rows)
    group = None
    for g, title, url, to, state in rows:
        if g != group:
            print(f"\n{g}")
            group = g
        print(f"  {'+' if state == 'new' else ' '} {title.ljust(width)}  {url}  -> {to}")
    if summary:
        new = sum(r[4] == "new" for r in rows)
        print(f"\n{new} new, {len(rows) - new} kept (+ = new)")
    return rows


def run(statements, links, apply):
    body = "\n".join(statements)
    if apply:
        rows = print_report(apply_sql(f"BEGIN;\n{body}\n{report_sql(links)}\nCOMMIT;\n"))
        done = {(r[0], r[1]) for r in rows}
        name = lambda g: " / ".join(g.split("/")) if g else "(no group)"
        missing = [t for g, t in links if (name(g), t) not in done]
        if missing:
            print("not created, their path is taken by another link: " + ", ".join(missing))
            sys.exit(1)
    else:
        print(f"BEGIN;\n{body}\nCOMMIT;")


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0], epilog=__doc__.split("\n\n", 1)[1],
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd")
    add = sub.add_parser("add", help="one link")
    add.add_argument("--title", required=True, help="human title shown in the dashboard")
    add.add_argument("--host", choices=HOSTS, default="goto", help="domain it is handed out on")
    add.add_argument("--to", dest="url", help="destination URL (omit for a parked link)")
    add.add_argument("--used-on", help="where the link is used")
    add.add_argument("--path", help="use this path instead of a random one (vanity link)")
    add.add_argument("--group", help='group, e.g. "Applications/Mistral"')
    add.add_argument("--apply", action="store_true", help="write it to the database")
    batch = sub.add_parser("batch", help="many links from a file (see links.example.txt)")
    batch.add_argument("file", help="the file, or - for stdin")
    batch.add_argument("--group", help="group for lines before any [group] line")
    batch.add_argument("--host", choices=HOSTS, default="goto", help="domain, until a host: line")
    batch.add_argument("--apply", action="store_true", help="write them to the database")
    move = sub.add_parser("move", help="file existing links in a group (by path)")
    move.add_argument("--group", required=True, help='group, e.g. "Business cards"; "" = no group')
    move.add_argument("paths", nargs="+", help="the links' paths (what follows goto.conrad-klaus.de/)")
    move.add_argument("--apply", action="store_true", help="write it to the database")
    args = ap.parse_args()

    if args.cmd == "add":
        try:
            url = check_url(args.url)
        except ValueError as e:
            sys.exit(str(e))
        links = [{"group": check_group(args.group), "title": args.title, "url": url, "used_on": args.used_on,
                  "path": args.path, "host": HOSTS[args.host]}]
    elif args.cmd == "batch":
        text = sys.stdin.read() if args.file == "-" else open(args.file, encoding="utf-8").read()
        links = parse_batch(text, check_group(args.group), args.host)
    elif args.cmd == "move":
        g = group_sql(check_group(args.group))
        stmt = f"UPDATE redirects SET group_id = {g} WHERE path IN ({', '.join(quote(p) for p in args.paths)});"
        if not args.apply:
            print(f"BEGIN;\n{stmt}\nCOMMIT;")
            return
        out = apply_sql(
            f"BEGIN;\n{stmt}\nSELECT coalesce(t.path, '(no group)'), coalesce(r.label, r.path), "
            f"'https://' || r.display_host || '/' || r.path, coalesce(r.redirect_url, '(parked)'), 'kept' "
            f"FROM redirects r LEFT JOIN link_group_tree t ON t.id = r.group_id "
            f"WHERE r.path IN ({', '.join(quote(p) for p in args.paths)}) ORDER BY 2;\nCOMMIT;\n")
        if not out.strip():
            sys.exit("no link has any of these paths")
        print_report(out, summary=False)
        found = {l.split('\t')[2].rsplit('/', 1)[1] for l in out.splitlines() if l.strip()}
        missing = [p for p in args.paths if p not in found]
        if missing:
            print(f"not found: {' '.join(missing)}")
        return
    else:
        ap.print_help()
        return

    statements = []
    for l in links:
        path = l["path"] or generate_secure_path()
        if not args.apply:
            statements.append(f"-- https://{l['host']}/{path}  ({l['group'] or 'no group'}: {l['title']})")
        statements.append(sql_for(path, l["url"], l["title"], l["used_on"], l["host"], l["group"]))
    run(statements, [(l["group"], l["title"]) for l in links], args.apply)


if __name__ == "__main__":
    main()
