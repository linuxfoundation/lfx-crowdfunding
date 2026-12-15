# Copyright The Linux Foundation and each contributor to LFX.
# SPDX-License-Identifier: MIT
"""
Shared PostgreSQL connection helper for the scripts in this folder.

Connections to a non-loopback host always use sslmode=verify-full: the
connection is encrypted and the server certificate is checked against a CA
bundle, including the hostname. This overrides any sslmode in a DSN or in
PGSSLMODE. Loopback hosts and unix sockets (e.g. a kubectl port-forward
tunnel) are left as they are. A libpq service entry (service= or PGSERVICE) is
always treated as remote, because its host comes from pg_service.conf.

CA bundle for AWS RDS (Ledger DB, LFX v2 shared RDS):
    curl -fsSLo ~/.postgresql/rds-global-bundle.pem \\
      https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem
Point the scripts at it with --ssl-root-cert <file> or PGSSLROOTCERT=<file>.
Without either, libpq looks for ~/.postgresql/root.crt.
"""

import argparse
import ipaddress
import os
from pathlib import Path

import psycopg2
import psycopg2.extensions

RDS_CA_BUNDLE_URL = "https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem"


def add_tls_args(parser: argparse.ArgumentParser) -> None:
    parser.add_argument(
        "--ssl-root-cert",
        metavar="FILE",
        help="CA bundle used to verify non-loopback DB servers (overrides PGSSLROOTCERT). "
        f"For AWS RDS: {RDS_CA_BUNDLE_URL}",
    )


def apply_tls_args(args: argparse.Namespace) -> None:
    # libpq reads PGSSLROOTCERT for every connection that doesn't set sslrootcert itself.
    if getattr(args, "ssl_root_cert", None):
        os.environ["PGSSLROOTCERT"] = args.ssl_root_cert


def _is_loopback(host: str) -> bool:
    if not host or host.startswith(("/", "@")):  # unix socket (or abstract socket)
        return True
    if host.lower() == "localhost":
        return True
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


def _split(value: str) -> list[str]:
    return [v.strip() for v in value.split(",")] if value else [""]


def _param_or_env(params: dict, key: str, env: str) -> str:
    # libpq reads the env var only when the parameter is absent; an explicit empty value wins.
    return str(params[key]) if key in params else os.environ.get(env, "")


def _target_hosts(params: dict) -> list[str]:
    # A service entry (service= or PGSERVICE) can supply host/hostaddr from pg_service.conf, which
    # parse_dsn doesn't read, so its real target is unknown here: treat it as remote.
    service = params.get("service") or os.environ.get("PGSERVICE")
    if service:
        return [f"<service {service}>"]
    # Each list position is one endpoint. hostaddr, when set for a position, is the address libpq
    # connects to; an empty hostaddr entry means "use host" for that position. Both may be
    # comma-separated lists (a single entry applies to every position), and both fall back to the
    # PG* env vars.
    hosts = _split(_param_or_env(params, "host", "PGHOST"))
    addrs = _split(_param_or_env(params, "hostaddr", "PGHOSTADDR"))
    n = max(len(hosts), len(addrs))
    hosts = hosts * n if len(hosts) == 1 else hosts + [""] * (n - len(hosts))
    addrs = addrs * n if len(addrs) == 1 else addrs + [""] * (n - len(addrs))
    return [addr or host for host, addr in zip(hosts, addrs)]


def _root_cert_available(params: dict) -> bool:
    root = params.get("sslrootcert") or os.environ.get("PGSSLROOTCERT")
    if root == "system":
        return True
    return (
        Path(root).expanduser().is_file()
        if root
        else (Path.home() / ".postgresql" / "root.crt").is_file()
    )


def connect(dsn: str = "", **kwargs):
    """
    psycopg2.connect() that refuses an unencrypted or unverified connection to any non-loopback host.
    Takes a DSN (URL or key=value) and/or keyword parameters, like psycopg2.connect().
    """
    params = psycopg2.extensions.parse_dsn(dsn) if dsn else {}
    params.update({k: v for k, v in kwargs.items() if v is not None})
    remote = [h or "<default>" for h in _target_hosts(params) if not _is_loopback(h)]
    if not remote:
        return psycopg2.connect(dsn, **kwargs)

    if not _root_cert_available(params):
        raise SystemExit(
            f"ERROR: {', '.join(remote)} is not a loopback host, so the server certificate must be verified, "
            "but no CA bundle was found. Pass --ssl-root-cert <file> or set PGSSLROOTCERT "
            f"(AWS RDS bundle: {RDS_CA_BUNDLE_URL})."
        )

    # Keyword parameters override the same keys in the DSN and the PG* env vars.
    # GSSAPI encryption would satisfy libpq instead of TLS and skip the certificate check, so turn it off.
    conn = psycopg2.connect(
        dsn, **{**kwargs, "sslmode": "verify-full", "gssencmode": "disable"}
    )
    if not conn.info.ssl_in_use:
        conn.close()
        raise SystemExit(
            f"ERROR: connection to {', '.join(remote)} is not using TLS; refusing to continue."
        )
    return conn
