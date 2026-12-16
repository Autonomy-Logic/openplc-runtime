# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""The served app bounds every request body before it is read.

The cap lives on the application `socketio.run` serves (`app_restapi`), not on
the unserved `webserver.app.app`. Its reason to exist is an unauthenticated
route: `POST /api/login` reads its JSON body before it can check anything, so
without a bound any client that reaches the port can make the process buffer an
arbitrary body and be OOM-killed, taking the PLC process down with it.

The one route that legitimately carries a large body, the program upload,
raises the limit for itself after authenticating. These tests pin both halves:
small routes stay capped, the upload does not, and an over-limit body is
refused with 413 rather than masked as a 500.
"""

import io

from conftest import auth
from flask import request

from webserver import restapi


def _body(size: int) -> bytes:
    return b"a" * size


def _install_reader_callback(monkeypatch):
    """Register a POST handler that forces the multipart body to be read.

    The real upload callback is wired only in `run_https`, which the test
    harness never calls, so without this an upload POST returns 500 before the
    body is touched and the cap is never exercised. Reading `request.files` is
    what makes Werkzeug parse the body and enforce the limit.
    """

    def _reader(command: str, data: dict) -> dict:
        _ = request.files
        return {"ok": True}

    monkeypatch.setattr(restapi, "_handler_callback_post", _reader)


def test_oversized_login_is_refused_with_413_without_any_account(client):
    # No Authorization header: this is the unauthenticated denial-of-service
    # path. The body is one byte over the general cap.
    over = _body(restapi.GENERAL_MAX_CONTENT_LENGTH + 1)

    resp = client.post(
        "/api/login",
        data=over,
        headers={"Content-Type": "application/json"},
    )

    assert resp.status_code == 413


def test_login_within_the_cap_still_reaches_the_handler(client):
    # A real, small login body is well under the cap and must be processed
    # normally (wrong credentials -> 401, not 413).
    resp = client.post("/api/login", json={"username": "nobody", "password": "x"})

    assert resp.status_code == 401


def test_the_app_keeps_serving_after_an_oversized_login(client):
    # The refusal must not wedge the app: an ordinary request right after the
    # attack is answered normally. In-process this proves the cap raises and is
    # handled rather than crashing the worker.
    over = _body(restapi.GENERAL_MAX_CONTENT_LENGTH + 1)
    client.post("/api/login", data=over, headers={"Content-Type": "application/json"})

    resp = client.get("/api/version")

    assert resp.status_code == 200


def test_the_served_app_carries_the_cap_not_the_unserved_one(client):
    # Guards against the original defect: the cap was set on webserver.app.app,
    # which socketio.run never serves. It must be on app_restapi.
    assert restapi.app_restapi.config["MAX_CONTENT_LENGTH"] == restapi.GENERAL_MAX_CONTENT_LENGTH


def test_upload_accepts_a_body_larger_than_the_general_cap(client, admin_token, monkeypatch):
    # The upload route raises its own limit, so a body above the general cap is
    # not rejected at the HTTP layer -- it reaches the handler (200), never 413.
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
    # Lower the upload cap so the test need not send hundreds of MB. The route
    # must answer 413, proving the HTTPException is re-raised and not swallowed
    # into the generic 500 handler.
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


def test_an_unauthenticated_upload_is_refused_before_the_body_matters(client):
    # The authenticated routes are not the DoS vector: the JWT check runs before
    # the body is read, so a token-less upload is 401 regardless of its size.
    payload = {"file": (io.BytesIO(_body(restapi.GENERAL_MAX_CONTENT_LENGTH + 1)), "program.zip")}
    resp = client.post(
        "/api/upload-file",
        data=payload,
        content_type="multipart/form-data",
    )

    assert resp.status_code == 401
