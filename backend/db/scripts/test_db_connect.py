# Copyright The Linux Foundation and each contributor to LFX.
# SPDX-License-Identifier: MIT
"""
Tests for db_connect.connect(). No database needed: psycopg2.connect is stubbed and the tests check
the parameters it would be called with.

    pip install pytest psycopg2-binary
    python3 -m pytest backend/db/scripts/test_db_connect.py
"""

import argparse

import pytest

import db_connect


class FakeInfo:
    def __init__(self, ssl_in_use):
        self.ssl_in_use = ssl_in_use


class FakeConn:
    def __init__(self, ssl_in_use=True):
        self.info = FakeInfo(ssl_in_use)
        self.closed = False

    def close(self):
        self.closed = True


@pytest.fixture
def calls(monkeypatch, tmp_path):
    for var in ("PGHOST", "PGHOSTADDR", "PGSSLMODE", "PGSSLROOTCERT", "PGSERVICE"):
        # setenv first so teardown restores (removes) the variable even if a test sets it later
        monkeypatch.setenv(var, "")
        monkeypatch.delenv(var)
    monkeypatch.setenv("HOME", str(tmp_path))  # no ~/.postgresql/root.crt
    recorded = []

    def fake_connect(dsn, **kwargs):
        recorded.append((dsn, kwargs))
        return FakeConn(ssl_in_use=kwargs.get("sslmode") == "verify-full")

    monkeypatch.setattr(db_connect.psycopg2, "connect", fake_connect)
    return recorded


@pytest.fixture
def ca(tmp_path, monkeypatch):
    path = tmp_path / "ca.pem"
    path.write_text("test")
    monkeypatch.setenv("PGSSLROOTCERT", str(path))
    return path


REMOTE = [
    ("postgres://u@db.example.com:5432/d", {}, {}),
    ("postgres://u@db.example.com:5432/d?sslmode=disable", {}, {}),
    ("host=db.example.com sslmode=disable dbname=d", {}, {}),
    ("host=db.example.com dbname=d", {}, {"PGSSLMODE": "disable"}),
    ("", {"host": "10.0.0.5", "port": 5432, "dbname": "d"}, {}),
    ("dbname=d", {}, {"PGHOST": "db.example.com"}),
    ("host=localhost dbname=d", {}, {"PGHOSTADDR": "10.0.0.5"}),
    ("host=localhost hostaddr=10.0.0.5 dbname=d", {}, {}),
    ("host=127.0.0.1,db.example.com dbname=d", {}, {}),
    # empty hostaddr entry: libpq uses the matching host entry
    (
        "host=localhost,db.example.com hostaddr=127.0.0.1, sslmode=disable dbname=d",
        {},
        {},
    ),
    ("host=db.example.com hostaddr=127.0.0.1,10.0.0.5 dbname=d", {}, {}),
    # an explicit empty hostaddr/host keeps libpq from reading PGHOSTADDR/PGHOST
    (
        "host=db.example.com hostaddr='' sslmode=disable dbname=d",
        {},
        {"PGHOSTADDR": "127.0.0.1"},
    ),
    (
        "",
        {"host": "db.example.com", "hostaddr": "", "dbname": "d"},
        {"PGHOSTADDR": "127.0.0.1"},
    ),
    ("service=prod dbname=d", {}, {}),
    ("dbname=d", {}, {"PGSERVICE": "prod"}),
    ("host=localhost dbname=d", {}, {"PGSERVICE": "prod"}),
]


@pytest.mark.parametrize("dsn,kwargs,env", REMOTE)
def test_remote_targets_are_verified(calls, ca, monkeypatch, dsn, kwargs, env):
    for k, v in env.items():
        monkeypatch.setenv(k, v)
    conn = db_connect.connect(dsn, **kwargs)
    assert not conn.closed
    assert len(calls) == 1
    passed = calls[0][1]
    assert passed["sslmode"] == "verify-full"
    assert passed["gssencmode"] == "disable"


@pytest.mark.parametrize("dsn,kwargs,env", REMOTE)
def test_remote_targets_need_a_ca_bundle(calls, monkeypatch, dsn, kwargs, env):
    for k, v in env.items():
        monkeypatch.setenv(k, v)
    with pytest.raises(SystemExit, match="no CA bundle"):
        db_connect.connect(dsn, **kwargs)
    assert calls == []  # refused before any connection attempt


LOCAL = [
    ("postgres://u@127.0.0.1:15432/d", {}),
    ("postgres://u@localhost:15432/d", {}),
    ("host=::1 dbname=d", {}),
    ("host=/tmp dbname=d", {}),
    ("dbname=d", {}),
    (
        "",
        {
            "host": "127.0.0.1",
            "port": 15432,
            "dbname": "d",
            "options": "-c search_path=x",
        },
    ),
    # hostaddr is what libpq connects to; host only names the certificate
    ("host=db.example.com hostaddr=127.0.0.1 dbname=d", {}),
    ("host=localhost,127.0.0.2 dbname=d", {}),
]


@pytest.mark.parametrize("dsn,kwargs", LOCAL)
def test_loopback_targets_are_unchanged(calls, dsn, kwargs):
    db_connect.connect(dsn, **kwargs)
    assert calls == [(dsn, kwargs)]


def test_explicit_empty_host_ignores_pghost(calls, monkeypatch):
    # host='' means the default unix socket; libpq doesn't fall back to PGHOST then
    monkeypatch.setenv("PGHOST", "db.example.com")
    db_connect.connect("host='' dbname=d")
    assert calls == [("host='' dbname=d", {})]


def test_sslrootcert_in_dsn_counts_as_a_bundle(calls, tmp_path):
    ca = tmp_path / "bundle.pem"
    ca.write_text("test")
    db_connect.connect(f"host=db.example.com sslrootcert={ca} dbname=d")
    assert calls[0][1]["sslmode"] == "verify-full"


def test_system_trust_store_counts_as_a_bundle(calls):
    db_connect.connect("host=db.example.com sslrootcert=system dbname=d")
    assert calls[0][1]["sslmode"] == "verify-full"


def test_connection_without_tls_is_closed_and_refused(ca, monkeypatch):
    conn = FakeConn(ssl_in_use=False)
    monkeypatch.setattr(db_connect.psycopg2, "connect", lambda dsn, **kw: conn)
    with pytest.raises(SystemExit, match="not using TLS"):
        db_connect.connect("host=db.example.com dbname=d")
    assert conn.closed


def test_ssl_root_cert_flag_sets_pgsslrootcert(calls, monkeypatch, tmp_path):
    parser = argparse.ArgumentParser()
    db_connect.add_tls_args(parser)
    db_connect.apply_tls_args(
        parser.parse_args(["--ssl-root-cert", str(tmp_path / "x.pem")])
    )
    assert db_connect.os.environ["PGSSLROOTCERT"] == str(tmp_path / "x.pem")
