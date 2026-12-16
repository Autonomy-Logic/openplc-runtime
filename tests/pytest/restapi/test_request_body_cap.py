# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Request body cap of the served app: 1 MiB by default, larger for the program upload."""

import io

from conftest import auth
from flask import request

from webserver import restapi


def _body(size: int) -> bytes:
    return b"a" * size


def _install_reader_callback(monkeypatch):
    """Register a POST handler that reads `request.files`, so the body is parsed."""

    def _reader(command: str, data: dict) -> dict:
        _ = request.files
        return {"ok": True}

    monkeypatch.setattr(restapi, "_handler_callback_post", _reader)


def test_oversized_login_is_refused_with_413_without_any_account(client):
    over = _body(restapi.GENERAL_MAX_CONTENT_LENGTH + 1)

    resp = client.post(
        "/api/login",
        data=over,
        headers={"Content-Type": "application/json"},
    )

    assert resp.status_code == 413
    assert resp.is_json
    assert resp.get_json() == {"error": "Request body is too large"}


def test_login_within_the_cap_still_reaches_the_handler(client):
    resp = client.post("/api/login", json={"username": "nobody", "password": "x"})

    assert resp.status_code == 401


def test_the_app_keeps_serving_after_an_oversized_login(client):
    over = _body(restapi.GENERAL_MAX_CONTENT_LENGTH + 1)
    client.post("/api/login", data=over, headers={"Content-Type": "application/json"})

    resp = client.get("/api/version")

    assert resp.status_code == 200


def test_the_served_app_carries_the_cap_not_the_unserved_one(client):
    assert restapi.app_restapi.config["MAX_CONTENT_LENGTH"] == restapi.GENERAL_MAX_CONTENT_LENGTH


def test_upload_accepts_a_body_larger_than_the_general_cap(client, admin_token, monkeypatch):
    _install_reader_callback(monkeypatch)
    over_general = restapi.GENERAL_MAX_CONTENT_LENGTH + (512 * 1024)
    assert over_general < restapi.UPLOAD_MAX_CONTENT_LENGTH

    payload = {"file": (io.BytesIO(_body(over_general)), "program.zip")}
    resp = client.post(
        "/api/upload-file",
        data=payload,
        headers=auth(admin_token),
        content_type="multipart/form-data",
    )

    assert resp.status_code == 200


def test_upload_over_its_own_cap_is_refused_with_413_not_500(client, admin_token, monkeypatch):
    _install_reader_callback(monkeypatch)
    monkeypatch.setattr(restapi, "UPLOAD_MAX_CONTENT_LENGTH", 256 * 1024)
    over_upload = _body(256 * 1024 + 1)

    payload = {"file": (io.BytesIO(over_upload), "program.zip")}
    resp = client.post(
        "/api/upload-file",
        data=payload,
        headers=auth(admin_token),
        content_type="multipart/form-data",
    )

    assert resp.status_code == 413
    assert resp.is_json


def test_an_unauthenticated_upload_is_refused_before_the_body_matters(client):
    payload = {"file": (io.BytesIO(_body(restapi.GENERAL_MAX_CONTENT_LENGTH + 1)), "program.zip")}
    resp = client.post(
        "/api/upload-file",
        data=payload,
        content_type="multipart/form-data",
    )

    assert resp.status_code == 401
