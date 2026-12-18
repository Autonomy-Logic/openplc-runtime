# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import base64
import json
import os
import threading
from typing import Callable, ClassVar, Final, Optional

from flask import Blueprint, Flask, Response, current_app, jsonify, request
from flask_jwt_extended import (
    JWTManager,
    create_access_token,
    current_user,
    get_jwt,
    jwt_required,
    verify_jwt_in_request,
)
from sqlalchemy import inspect as sa_inspect
from sqlalchemy import text as sa_text
from sqlalchemy.exc import IntegrityError
from werkzeug.exceptions import HTTPException, RequestEntityTooLarge
from werkzeug.security import check_password_hash, generate_password_hash

import webserver.config
from webserver import hardware_id, project_snapshot, runtime_license, sessions
from webserver.access import (
    ADMIN_ROLE,
    ENGINEER_ROLE,
    LEGACY_USER_ROLE,
    ROLES,
    allow,
    command_key,
    invalid_role_message,
    may,
    refuse,
)
from webserver.database import db
from webserver.logger import get_logger
from webserver.plcapp_management import MAX_FILE_SIZE
from webserver.version import MIN_EDITOR_VERSION, RUNTIME_VERSION

logger, buffer = get_logger("logger", use_buffer=True)

# Read size for streaming the stored project out. A multiple of 3 so every chunk
# encodes to whole base64 quads; 3 MB of source becomes 4 MB of base64, which is
# the actual peak this bounds.
_BASE64_CHUNK_BYTES: int = 3 * 1024 * 1024

env = os.getenv("FLASK_ENV", "development")

app_restapi = Flask(__name__)

if env == "production":
    app_restapi.config.from_object(webserver.config.ProdConfig)
else:
    app_restapi.config.from_object(webserver.config.DevConfig)

# Body cap for every route of the served app, unauthenticated ones included.
# The program upload raises it for itself after its auth and role checks.
GENERAL_MAX_CONTENT_LENGTH: Final[int] = 1 * 1024 * 1024
UPLOAD_MAX_CONTENT_LENGTH: Final[int] = (
    MAX_FILE_SIZE + project_snapshot.MAX_SNAPSHOT_BYTES + (8 * 1024 * 1024)
)
app_restapi.config["MAX_CONTENT_LENGTH"] = GENERAL_MAX_CONTENT_LENGTH


@app_restapi.errorhandler(RequestEntityTooLarge)
def _body_too_large(_error: RequestEntityTooLarge) -> tuple[Response, int]:
    """Answer an over-limit request body as JSON, like every other refusal."""
    return jsonify({"error": "Request body is too large"}), 413


restapi_bp = Blueprint("restapi_blueprint", __name__)
_handler_callback_get: Optional[Callable[[str, dict], dict]] = None
_handler_callback_post: Optional[Callable[[str, dict], dict]] = None


@restapi_bp.after_request
def add_runtime_version_header(response):
    """Add runtime version header to all API responses for version detection.

    Editors gate firmware uploads on this value — the v4.1.x runtime
    ships the STruC++ compile pipeline, which is not wire-compatible
    with the MatIEC pipeline 4.0.x runtimes shipped.
    """
    response.headers["X-OpenPLC-Runtime-Version"] = RUNTIME_VERSION
    return response


@restapi_bp.route("/version", methods=["GET"])
def restapi_version():
    """Return the runtime version.

    Unauthenticated on purpose — editors call this before login to
    decide whether their compile pipeline is compatible.  The string
    is the GitHub release tag baked in at build time (e.g.
    ``v4.1.0-rc.3``); ``dev`` means the image was built from source
    without a CI tag.
    ---
    tags:
      - Runtime
    responses:
      200:
        description: Runtime version retrieved
        schema:
          type: object
          properties:
            version:
              type: string
              description: Runtime version string (GitHub release tag)
    """
    return jsonify({"version": RUNTIME_VERSION}), 200


@restapi_bp.route("/capabilities", methods=["GET"])
def restapi_capabilities():
    """Return what this runtime is and what it requires of an editor.

    Unauthenticated, like ``/version`` — the editor calls this before
    login to decide whether it may talk to this device at all.

    ``minEditorVersion`` is the oldest editor version this runtime
    advertises.  The runtime never checks it: nothing on the upload path
    reads it.  An editor that reads this endpoint compares the value
    against its own version and refuses to upload when it is older.

    Editors that predate this endpoint get a 404 and fall back to
    ``/version``; they see no minimum and refuse nothing.
    ---
    tags:
      - Runtime
    responses:
      200:
        description: Runtime capabilities retrieved
        schema:
          type: object
          properties:
            runtimeVersion:
              type: string
              description: Runtime version string (GitHub release tag)
            minEditorVersion:
              type: string
              description: Oldest OpenPLC Editor version the editor uploads from (advertised only)
            projectSnapshot:
              type: boolean
              description: Uploads may carry a source-project snapshot
            hmi:
              type: boolean
              description: >-
                Uploads may carry an hmi/ folder (docs/HMI.md); runtimes without this
                capability refuse its files
    """
    return (
        jsonify(
            {
                "runtimeVersion": RUNTIME_VERSION,
                "minEditorVersion": MIN_EDITOR_VERSION,
                # Tells a client it may send a source-project snapshot with an
                # upload and retrieve it later. Unauthenticated like the rest of
                # this endpoint, so a client can decide before logging in.
                "projectSnapshot": True,
                "hmi": True,
            }
        ),
        200,
    )


app_restapi.config["JWT_ACCESS_TOKEN_EXPIRES"] = sessions.TOKEN_LIFETIME
jwt = JWTManager(app_restapi)
db.init_app(app_restapi)


@jwt.token_in_blocklist_loader
def check_if_token_revoked(jwt_header, jwt_payload):
    """True when the token is not in force: rotated, signed out, or its session or account ended."""
    user = db.session.get(User, _subject_id(jwt_payload))
    if user is None:
        return True
    refusal = sessions.check_token(jwt_payload, user.sessions_valid_after_ms or 0)
    if refusal is None:
        return False
    if refusal.log:
        logger.warning("Refused a token of account %s: %s", user.username, refusal.reason)
    return True


def _subject_id(jwt_payload: dict) -> int:
    try:
        return int(jwt_payload.get("sub", 0))
    except (TypeError, ValueError):
        return 0


class User(db.Model):  # type: ignore[name-defined]
    __tablename__ = "users"
    # Ids are never reused: a token or cut-off of a deleted account can never name a new one.
    __table_args__: ClassVar[dict[str, bool]] = {"sqlite_autoincrement": True}

    id: int = db.Column(db.Integer, primary_key=True)
    username: str = db.Column(db.Text, nullable=False, unique=True)
    password_hash: str = db.Column(db.Text, nullable=False)
    # RBAC role. Defaults to ``admin`` so that databases predating this column
    # (migrated in place) and any insert that omits the role resolve to the
    # privileged role — the pre-RBAC runtime treated every user as an admin.
    role: str = db.Column(db.Text, nullable=False, default=ADMIN_ROLE, server_default=ADMIN_ROLE)
    # Tokens issued before this time (ms since the epoch) are refused: every session ended here.
    sessions_valid_after_ms: int = db.Column(
        db.Integer, nullable=False, default=0, server_default="0"
    )

    # Use PBKDF2 with SHA256 and 600,000 iterations for password hashing
    derivation_method: str = "pbkdf2:sha256:600000"

    def set_password(self, password: str) -> str:
        password = password + app_restapi.config["PEPPER"]
        self.password_hash = generate_password_hash(password, method=self.derivation_method)
        return self.password_hash

    def check_password(self, password: str) -> bool:
        password = password + app_restapi.config["PEPPER"]
        return check_password_hash(self.password_hash, password)

    def is_admin(self) -> bool:
        return self.role == ADMIN_ROLE

    def to_dict(self):
        return {"id": self.id, "username": self.username, "role": self.role}


class BootstrapMarker(db.Model):  # type: ignore[name-defined]
    """One-row sentinel inserted alongside the first admin.

    Primary key is implicitly ``UNIQUE``, so a second concurrent writer that
    races past ``_bootstrap_lock`` collides on commit and the create-user
    handler catches it as ``IntegrityError``. The row is written in the same
    transaction as the first ``User``, so either both land or neither does.
    """

    __tablename__ = "bootstrap_marker"
    id: int = db.Column(db.Integer, primary_key=True)


# Serializes the unauthenticated bootstrap branch of create-user. Only one
# thread runs the check / hash / commit sequence at a time; the authoritative
# re-check inside the lock closes the window the TOCTOU race opened.
_bootstrap_lock = threading.Lock()


def admin_count() -> int:
    """Number of accounts holding the admin role (used by last-admin guards)."""
    return User.query.filter_by(role=ADMIN_ROLE).count()


def apply_user_schema_migrations():
    """Add the ``role`` column to a pre-RBAC ``users`` table in place.

    ``db.create_all()`` only creates missing tables — it never alters an
    existing one — so a runtime upgraded from a build without RBAC keeps its
    old schema.  Add the column idempotently and backfill existing rows to
    ``admin`` (they were the sole managing account before roles existed).
    Safe to call on every boot; a no-op once the column exists.
    """
    inspector = sa_inspect(db.engine)
    if "users" not in inspector.get_table_names():
        return
    columns = {col["name"] for col in inspector.get_columns("users")}
    with db.engine.begin() as conn:
        if "role" not in columns:
            conn.execute(
                sa_text(f"ALTER TABLE users ADD COLUMN role TEXT NOT NULL DEFAULT '{ADMIN_ROLE}'")
            )
        if "sessions_valid_after_ms" not in columns:
            conn.execute(
                sa_text(
                    "ALTER TABLE users ADD COLUMN sessions_valid_after_ms "
                    "INTEGER NOT NULL DEFAULT 0"
                )
            )
        migrated = conn.execute(
            sa_text(
                "UPDATE users SET role = :engineer "
                "WHERE role IS NULL OR role = '' OR role = :legacy"
            ),
            {"engineer": ENGINEER_ROLE, "legacy": LEGACY_USER_ROLE},
        ).rowcount
    if migrated:
        logger.warning("Migrated %d account(s) from the role 'user' to 'engineer'", migrated)
    _never_reuse_user_ids()


def _never_reuse_user_ids() -> None:
    """Rebuilds a ``users`` table created without AUTOINCREMENT, keeping every row and id."""
    if db.engine.dialect.name != "sqlite":
        return
    with db.engine.begin() as conn:
        sql = conn.execute(
            sa_text("SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'users'")
        ).scalar()
        if not sql or "AUTOINCREMENT" in str(sql).upper():
            return
        conn.execute(sa_text("ALTER TABLE users RENAME TO users_before_autoincrement"))
        User.__table__.create(conn)
        conn.execute(
            sa_text(
                "INSERT INTO users (id, username, password_hash, role, sessions_valid_after_ms) "
                "SELECT id, username, password_hash, role, sessions_valid_after_ms "
                "FROM users_before_autoincrement"
            )
        )
        conn.execute(sa_text("DROP TABLE users_before_autoincrement"))
    logger.warning("Rebuilt the accounts table so account ids are never reused")


def repair_missing_admin() -> bool:
    """Rescue a device whose accounts contain no admin at all.

    That state is a dead end. Once any user exists, ``create-user`` refuses a
    caller who is not an admin and ``update-user`` refuses a role change from
    one, so there is no sequence of API calls that produces an admin. Every
    admin-gated operation is permanently unreachable, and nothing surfaces it
    until someone tries one.

    Devices reach it by upgrading through an early build of the roles feature,
    whose ``role`` column was nullable with no default and whose rows landed on
    ``user``. ``apply_user_schema_migrations`` does not help: it only runs when
    the column is ABSENT, so a database that already has one is left alone
    whatever is in it.

    Exactly one account is promoted, because a single-user device has no
    ambiguity about who the administrator is. With several accounts the runtime
    has no basis for picking a winner, so it refuses to guess and says so
    loudly instead -- that combination should barely exist in the field, since
    multiple accounts only became possible when roles did.

    Returns True when an account was promoted. Safe on every boot: a no-op the
    moment any admin exists.
    """
    if admin_count() > 0:
        return False

    users = User.query.order_by(User.id).all()
    if not users:
        # Fresh device. The bootstrap path already makes the first account an
        # admin, so there is nothing to repair.
        return False

    if len(users) > 1:
        logger.error(
            "No administrator account exists and there are %d accounts (%s). "
            "The runtime will not choose one. Admin-only operations stay "
            "unavailable until an administrator is restored directly in the "
            "user database.",
            len(users),
            ", ".join(user.username for user in users),
        )
        return False

    user = users[0]
    user.role = ADMIN_ROLE
    try:
        db.session.commit()
    except Exception as exc:
        # Log here: the caller's broad `except Exception: pass` would hide a
        # repair failure, and the repair only gets one chance per boot.
        db.session.rollback()
        logger.error("Could not promote '%s' to administrator: %s", user.username, exc)
        return False

    logger.warning(
        "Account '%s' was the only account on this device and held no "
        "administrator role, which leaves admin-only operations permanently "
        "unreachable. Promoted it to administrator.",
        user.username,
    )
    return True


@jwt.user_identity_loader
def user_identity_lookup(user):
    return str(user.id)


@jwt.user_lookup_loader
def user_lookup_callback(_jwt_header, jwt_data):
    identity = jwt_data["sub"]
    return User.query.filter_by(id=identity).one_or_none()


def register_callback_get(callback: Callable[[str, dict], dict]):
    global _handler_callback_get
    _handler_callback_get = callback
    logger.debug("GET Callback registered successfully for rest_blueprint!")


def register_callback_post(callback: Callable[[str, dict], dict]):
    global _handler_callback_post
    _handler_callback_post = callback
    logger.debug("POST Callback registered successfully for rest_blueprint!")


@restapi_bp.route("/create-user", methods=["POST"])
def create_user():
    """
    Create a new user account.
    ---
    tags:
      - Authentication
    parameters:
      - name: body
        in: body
        required: true
        schema:
          type: object
          required:
            - username
            - password
          properties:
            username:
              type: string
              example: admin
            password:
              type: string
              example: openplc
    responses:
      201:
        description: User created successfully
        schema:
          type: object
          properties:
            msg:
              type: string
              example: User created
            id:
              type: integer
              example: 1
      400:
        description: Missing username or password
      401:
        description: User already created or authentication required
      409:
        description: Username already exists
    """
    # check if there are any users in the database
    try:
        users_exist = User.query.first() is not None
    except Exception as e:
        logger.error("Error checking for users: %s", e)
        return jsonify({"msg": f"User creation error: {e}"}), 401

    # First account on an empty DB is created unauthenticated and is always
    # admin. The bootstrap branch is serialized so two racing callers cannot
    # both land as admin. See _bootstrap_first_admin.
    if not users_exist:
        return _bootstrap_first_admin()

    if verify_jwt_in_request(optional=True) is None:
        return jsonify({"msg": "Authentication required"}), 401
    caller_role = current_user.role if current_user else None
    if not may(caller_role, "create-user"):
        return refuse(caller_role, "create-user")
    role = (request.get_json() or {}).get("role", ENGINEER_ROLE)
    if role not in ROLES:
        return jsonify({"msg": invalid_role_message(role)}), 400

    data = request.get_json()
    username = data.get("username")
    password = data.get("password")

    if not username or not password:
        return jsonify({"msg": "Missing username or password"}), 400

    if User.query.filter_by(username=username).first():
        return jsonify({"msg": "Username already exists"}), 409

    # Create a new user
    user = User(username=username, role=role)
    user.set_password(password)
    db.session.add(user)
    db.session.commit()
    logger.warning(
        "Account %s created with role %s by %s", user.username, user.role, current_user.username
    )

    return jsonify({"msg": "User created", "id": user.id, "role": user.role}), 201


def _bootstrap_first_admin():
    """Create the first admin on an empty database, serialized against races.

    Called from ``create_user`` only when the pre-lock check sees no users.
    Inside the lock an authoritative re-check against ``User`` and
    ``BootstrapMarker`` closes the TOCTOU window; the UNIQUE PK on
    ``BootstrapMarker`` catches a lock bypass as ``IntegrityError``.
    """
    with _bootstrap_lock:
        if User.query.first() is not None or BootstrapMarker.query.first() is not None:
            return jsonify({"msg": "Authentication required"}), 401

        data = request.get_json() or {}
        username = data.get("username")
        password = data.get("password")
        if not username or not password:
            return jsonify({"msg": "Missing username or password"}), 400

        user = User(username=username, role=ADMIN_ROLE)
        user.set_password(password)
        db.session.add(user)
        db.session.add(BootstrapMarker(id=1))
        try:
            db.session.commit()
        except IntegrityError:
            db.session.rollback()
            return jsonify({"msg": "Authentication required"}), 401

        return jsonify({"msg": "User created", "id": user.id, "role": user.role}), 201


# verify existing users individually
@restapi_bp.route("/get-user-info/<int:user_id>", methods=["GET"])
@allow("get-user-info")
def get_user_info(user_id):
    """
    Get information about a specific user.
    ---
    tags:
      - Users
    security:
      - BearerAuth: []
    parameters:
      - name: user_id
        in: path
        required: true
        type: integer
        description: The user ID
    responses:
      200:
        description: User information retrieved successfully
        schema:
          type: object
          properties:
            id:
              type: integer
              example: 1
            username:
              type: string
              example: admin
      404:
        description: User not found
      500:
        description: User retrieval error
    """
    try:
        user = User.query.get(user_id)
    except Exception as e:
        logger.error("Error retrieving user: %s", e)
        return jsonify({"msg": f"User retrieval error: {e}"}), 500

    if not user:
        return jsonify({"msg": "User not found"}), 404

    return jsonify(user.to_dict())


@restapi_bp.route("/get-users-info", methods=["GET"])
def get_users_info():
    """
    Get information about all users or check if users exist.
    ---
    tags:
      - Users
    security:
      - BearerAuth: []
    responses:
      200:
        description: Users information retrieved successfully
        schema:
          type: array
          items:
            type: object
            properties:
              id:
                type: integer
              username:
                type: string
      404:
        description: No users found
      500:
        description: User retrieval error
    """
    # If there are no users, we don't need to verify JWT
    try:
        verify_jwt_in_request()
    except Exception:
        # logger.warning(
        #     "No JWT token provided, checking for users without authentication"
        # )
        try:
            users_exist = User.query.first() is not None
        except Exception:
            # logger.error("Error checking for users: %s", e)
            return jsonify({"msg": "User retrieval error"}), 500

        if not users_exist:
            return jsonify({"msg": "No users found"}), 404
        return jsonify({"msg": "Users found"}), 200

    caller_role = current_user.role if current_user else None
    if not may(caller_role, "get-users-info"):
        return refuse(caller_role, "get-users-info")
    try:
        users = User.query.all()
    except Exception as e:
        logger.error("Error retrieving users: %s", e)
        return jsonify({"msg": "User retrieval error"}), 500

    return jsonify([user.to_dict() for user in users]), 200


@restapi_bp.route("/whoami", methods=["GET"])
@allow("whoami")
def whoami():
    """
    Return the currently authenticated user (id, username, role).
    ---
    tags:
      - Users
    security:
      - BearerAuth: []
    responses:
      200:
        description: Current user information
        schema:
          type: object
          properties:
            id:
              type: integer
            username:
              type: string
            role:
              type: string
      401:
        description: Authentication required
    """
    return jsonify(current_user.to_dict()), 200


@restapi_bp.route("/update-user/<int:user_id>", methods=["PUT"])
@allow("update-user")
def update_user(user_id):
    """
    Update a user's username, password and/or role.
    ---
    tags:
      - Users
    security:
      - BearerAuth: []
    parameters:
      - name: user_id
        in: path
        required: true
        type: integer
      - name: body
        in: body
        required: true
        schema:
          type: object
          properties:
            username:
              type: string
            password:
              type: string
            current_password:
              type: string
              description: Required when changing your own password
            role:
              type: string
              enum: [admin, engineer, operator, viewer]
    responses:
      200:
        description: User updated
      400:
        description: Invalid or missing fields
      403:
        description: Not permitted / current password incorrect
      404:
        description: User not found
      409:
        description: Username taken or last-admin protection
    """
    data = request.get_json() or {}
    target = User.query.get(user_id)
    if not target:
        return jsonify({"msg": "User not found"}), 404

    caller = current_user
    caller_is_admin = bool(caller and caller.is_admin())
    is_self = bool(caller and caller.id == target.id)

    if not caller_is_admin and not is_self:
        return jsonify({"msg": "You can only edit your own account"}), 403

    new_username = data.get("username")
    new_password = data.get("password")
    new_role = data.get("role")
    if new_username is not None and not may(caller.role, "rename-account"):
        return refuse(caller.role, "rename-account")

    if new_username is None and new_password is None and new_role is None:
        return jsonify({"msg": "No fields to update"}), 400

    # Role change — admin only, with last-admin protection.
    previous_role = target.role
    if new_role is not None:
        if not caller_is_admin:
            return jsonify({"msg": "Only an admin can change roles"}), 403
        if new_role not in ROLES:
            return jsonify({"msg": invalid_role_message(new_role)}), 400
        if target.is_admin() and new_role != ADMIN_ROLE and admin_count() <= 1:
            return jsonify({"msg": "Cannot demote the last remaining admin"}), 409
        target.role = new_role

    # Username change — must be non-empty and unique.
    if new_username is not None:
        new_username = new_username.strip()
        if not new_username:
            return jsonify({"msg": "Username cannot be empty"}), 400
        clash = User.query.filter_by(username=new_username).first()
        if clash and clash.id != target.id:
            return jsonify({"msg": "Username already exists"}), 409
        target.username = new_username

    # Password change — self-change requires the current password.
    password_changed = False
    if new_password is not None:
        if not new_password:
            return jsonify({"msg": "Password cannot be empty"}), 400
        if is_self:
            current_password = data.get("current_password")
            if not current_password:
                return jsonify({"msg": "Current password is required"}), 400
            key = sessions.throttle_key(request.remote_addr)
            with sessions.throttle_lock(key):
                held = _throttled(key, "password check", target.username)
                if held is not None:
                    return held
                if not target.check_password(current_password):
                    sessions.record_failure(key)
                    logger.warning("Wrong current password for %s", target.username)
                    return jsonify({"msg": "Current password is incorrect"}), 403
        target.set_password(new_password)
        password_changed = True

    db.session.commit()

    role_changed = target.role != previous_role
    if role_changed:
        logger.warning(
            "Role of account %s changed from %s to %s by %s",
            target.username,
            previous_role,
            target.role,
            caller.username,
        )
    if password_changed or role_changed:
        reason = "role changed" if role_changed else "password changed"
        target.sessions_valid_after_ms = sessions.end_account_sessions(target.id, reason)
        db.session.commit()

    return jsonify({"msg": "User updated successfully", "user": target.to_dict()}), 200


# delete a user by ID
@restapi_bp.route("/delete-user/<int:user_id>", methods=["DELETE"])
@allow("delete-user")
def delete_user(user_id):
    """
    Delete a user by ID.
    ---
    tags:
      - Users
    security:
      - BearerAuth: []
    parameters:
      - name: user_id
        in: path
        required: true
        type: integer
        description: The user ID to delete
    responses:
      200:
        description: User deleted successfully
        schema:
          type: object
          properties:
            msg:
              type: string
              example: User admin deleted successfully
      403:
        description: Admin privileges required or cannot delete own account
      404:
        description: User not found
      500:
        description: User retrieval error
    """
    try:
        user = User.query.get(user_id)
    except Exception as e:
        logger.error("Error retrieving user: %s", e)
        return jsonify({"msg": f"User retrieval error: {e}"}), 500

    if not user:
        return jsonify({"msg": "User not found"}), 404

    # Only admins may delete accounts.
    if not (current_user and current_user.is_admin()):
        return jsonify({"msg": "Admin privileges required"}), 403

    # You cannot delete your own account. This also guarantees the "never remove
    # all users" invariant: only an admin can delete, an admin can't delete
    # itself, so the acting admin always survives the operation.
    if current_user.id == user.id:
        return jsonify({"msg": "You cannot delete your own account"}), 403

    sessions.end_account_sessions(user.id, "account deleted")
    db.session.delete(user)
    db.session.commit()
    logger.warning("Account %s deleted by %s", user.username, current_user.username)
    return jsonify({"msg": f"User {user.username} deleted successfully"}), 200


# login endpoint
@restapi_bp.route("/project-snapshot", methods=["GET"])
@allow("project-snapshot")
def get_project_snapshot():
    """Retrieve the stored source project as a base64 ZIP.

    Admin only. The stored project is NOT encrypted on the device -- anyone
    with filesystem access can read it -- so this role check is the whole of
    the access control, not a second layer behind one.

    Base64 inside JSON rather than a binary body on purpose: openplc-web
    reaches devices through the orchestrator agent's HTTP proxy, which decodes
    responses as JSON or falls back to text. A binary body does not survive
    that trip.
    ---
    tags:
      - Programs
    security:
      - BearerAuth: []
    responses:
      200:
        description: The stored project archive
        schema:
          type: object
          properties:
            projectName:
              type: string
            filename:
              type: string
            contentBase64:
              type: string
              description: The project ZIP, base64-encoded
      401:
        description: Authentication required
      403:
        description: Admin privileges required
      404:
        description: No project is stored on this device
    """
    if not (current_user and current_user.is_admin()):
        return jsonify({"msg": "Admin privileges required"}), 403

    record = project_snapshot.read_metadata()
    if record is None or not project_snapshot.blob_path().exists():
        return jsonify({"msg": "No project is stored on this device"}), 404

    # Stream base64 chunks instead of assembling the full JSON in memory;
    # chunk is a multiple of 3 so each one encodes to whole base64 quads.
    def stream():
        head = {
            "projectName": record.get("projectName", ""),
            "formatVersion": record.get("formatVersion"),
            "filename": "project.zip",
        }
        # Everything except the archive, opened for the value to be appended.
        prefix = json.dumps(head)[:-1]
        yield f'{prefix}, "contentBase64": "'.encode("ascii")
        try:
            for chunk in project_snapshot.iter_blob(_BASE64_CHUNK_BYTES):
                yield base64.b64encode(chunk)
        except OSError as exc:
            # The response has already begun, so there is no status code left to
            # change. Truncating mid-value gives the client invalid JSON, which
            # is the honest outcome: it must not read a partial archive as whole.
            logger.error("Streaming the stored project failed: %s", exc)
            return
        yield b'"}'

    return current_app.response_class(stream(), mimetype="application/json")


@restapi_bp.route("/hardware-id", methods=["GET"])
@allow("hardware-id")
def get_hardware_id():
    """Return the hardware ID v2 this runtime is bound to, with its element hashes.

    Every role. ``hardwareId`` is null when no ID can be derived on
    this device. In a vPLC the elements include the host's and an ``instance``
    element placed by orchestrator-agent.
    ---
    tags:
      - Runtime
    security:
      - BearerAuth: []
    responses:
      200:
        description: Hardware ID retrieved
        schema:
          type: object
          properties:
            hardwareId:
              type: string
              description: hw2 followed by 64 lowercase hex characters, or null
            elements:
              type: array
              items:
                type: object
                properties:
                  kind:
                    type: string
                  hash:
                    type: string
      401:
        description: Authentication required
    """
    record = hardware_id.current()
    if record is None:
        return jsonify({"hardwareId": None, "elements": []}), 200
    return (
        jsonify(
            {
                "hardwareId": record.value,
                "elements": [{"kind": e.kind, "hash": e.hash} for e in record.elements],
            }
        ),
        200,
    )


@restapi_bp.route("/runtime-license", methods=["GET"])
def get_runtime_licenses():
    """Return this runtime's hardware ID and the commercial licence it holds, as stored.

    Public: no login. The runtime does not verify the licence; the editor checks
    its signature and hardware ID. ``licenses`` holds the one stored licence, or
    nothing.
    ---
    tags:
      - Runtime
    responses:
      200:
        description: Licence retrieved
        schema:
          type: object
          properties:
            hardwareId:
              type: string
              description: hw2 followed by 64 lowercase hex characters, or null
            licenses:
              type: array
              items:
                type: object
                description: the licence file exactly as Edge issued it
    """
    return jsonify(runtime_license.report()), 200


@restapi_bp.route("/runtime-license", methods=["POST"])
@allow("runtime-license")
def upload_runtime_license():
    """Store a commercial runtime licence issued by Autonomy Edge.

    Admin and engineer accounts. The body is the licence file exactly as Edge serves
    it. Only its shape is checked; the editor verifies it before uploading and
    again when it reads it back. It replaces the stored licence.
    ---
    tags:
      - Runtime
    security:
      - BearerAuth: []
    consumes:
      - application/json
    responses:
      200:
        description: Licence stored
        schema:
          type: object
          properties:
            orderId:
              type: string
      400:
        description: Not a runtime licence
      401:
        description: Authentication required
      413:
        description: Body larger than 4 KiB
      500:
        description: The licence could not be written
    """
    limit = runtime_license.MAX_LICENSE_BYTES
    if request.content_length is not None and request.content_length > limit:
        return jsonify({"error": f"Licence is larger than {limit} bytes"}), 413
    raw = request.stream.read(limit + 1)
    if len(raw) > limit:
        return jsonify({"error": f"Licence is larger than {limit} bytes"}), 413
    result = runtime_license.store(raw)
    if not result.ok:
        return jsonify({"error": result.error}), 500 if result.internal else 400
    return jsonify({"orderId": result.order_id}), 200


@restapi_bp.route("/runtime-license", methods=["DELETE"])
@allow("runtime-license")
def delete_runtime_license():
    """Remove the stored commercial runtime licence.

    Admin and engineer accounts.
    ---
    tags:
      - Runtime
    security:
      - BearerAuth: []
    responses:
      200:
        description: Done; removed is false when no valid licence was stored
        schema:
          type: object
          properties:
            removed:
              type: boolean
      401:
        description: Authentication required
      500:
        description: The licence could not be removed
    """
    try:
        removed = runtime_license.remove()
    except OSError as exc:
        logger.error("Could not remove the runtime licence: %s", exc)
        return jsonify({"error": "Licence could not be removed"}), 500
    return jsonify({"removed": removed}), 200


@restapi_bp.route("/login", methods=["POST"])
def login():
    """
    Authenticate user and get JWT token.
    ---
    tags:
      - Authentication
    parameters:
      - name: body
        in: body
        required: true
        schema:
          type: object
          required:
            - username
            - password
          properties:
            username:
              type: string
              example: admin
            password:
              type: string
              example: openplc
    responses:
      200:
        description: Login successful
        schema:
          type: object
          properties:
            access_token:
              type: string
              description: JWT access token
      401:
        description: Invalid credentials
      500:
        description: User retrieval error
    """
    body = request.get_json(silent=True)
    if not isinstance(body, dict):
        return jsonify({"msg": "The request body must be a JSON object"}), 400
    username = body.get("username")
    password = body.get("password")
    if not isinstance(username, str) or not isinstance(password, str):
        return jsonify("Wrong username or password"), 401

    key = sessions.throttle_key(request.remote_addr)
    with sessions.throttle_lock(key):
        held = _throttled(key, "sign-in", username)
        if held is not None:
            return held
        issued_ms = sessions.now_ms()
        try:
            user = User.query.filter_by(username=username).one_or_none()
            logger.debug("User found: %s", user)
        except Exception as e:
            logger.error("Error retrieving user: %s", e)
            return jsonify({"msg": f"User retrieval error: {e}"}), 500

        if not user or not user.check_password(password):
            sessions.record_failure(key)
            logger.warning("Failed sign-in for %s from %s", username, request.remote_addr)
            return jsonify("Wrong username or password"), 401

    sessions.purge()
    claims = sessions.start_session(user.id, issued_ms)
    access_token = create_access_token(identity=user, additional_claims=claims)
    return jsonify(access_token=access_token)


def _throttled(key: str, what: str, username: str):
    """A 429 when an attempt on ``key`` comes before its allowed time, else None."""
    wait = sessions.throttle_wait(key)
    if wait <= 0:
        return None
    logger.warning("Throttled a %s for %s from %s", what, username, request.remote_addr)
    response = jsonify({"msg": f"Too many failed attempts. Try again in {wait} s."})
    response.headers["Retry-After"] = str(wait)
    return response, 429


@restapi_bp.route("/renew", methods=["POST"])
@allow("renew")
def renew():
    """
    Rotate the access token: a new token for the same session, the presented one revoked.
    ---
    tags:
      - Authentication
    security:
      - BearerAuth: []
    responses:
      200:
        description: The new token
        schema:
          type: object
          properties:
            access_token:
              type: string
      401:
        description: The token is expired, revoked or its session ended
    """
    presented = get_jwt()
    claims = sessions.rotate(presented)
    if claims is None:
        return jsonify({"msg": "This token was already renewed"}), 401
    sessions.purge()
    token = create_access_token(identity=current_user, additional_claims=claims)
    sessions.notify_rotated(str(presented["jti"]), token)
    return jsonify(access_token=token)


# logout endpoint
@restapi_bp.route("/logout", methods=["POST"])
@allow("logout")
def logout():
    """
    Logout user and revoke JWT token.
    ---
    tags:
      - Authentication
    security:
      - BearerAuth: []
    responses:
      200:
        description: Logout successful
        schema:
          type: object
          properties:
            msg:
              type: string
              example: User logged out successfully
    """
    sessions.sign_out(get_jwt())
    return jsonify({"msg": "User logged out successfully"}), 200


@restapi_bp.route("/<command>", methods=["GET"])
@jwt_required()
def restapi_plc_get(command):
    """
    Execute PLC control commands (GET).
    ---
    tags:
      - PLC Control
    security:
      - BearerAuth: []
    parameters:
      - name: command
        in: path
        required: true
        type: string
        enum:
          - start-plc
          - stop-plc
          - status
          - ping
          - runtime-logs
          - compilation-status
          - serial-ports
        description: |
          Command to execute:
          - start-plc: Start the PLC runtime
          - stop-plc: Stop the PLC runtime
          - status: Get PLC status (optional query param include_stats=true)
          - ping: Check if runtime is responsive
          - runtime-logs: Get runtime logs (optional query params: id, level)
          - compilation-status: Get current compilation status
          - serial-ports: List available serial ports
      - name: id
        in: query
        required: false
        type: integer
        description: Minimum log ID (for runtime-logs)
      - name: level
        in: query
        required: false
        type: string
        description: Log level filter (for runtime-logs)
      - name: include_stats
        in: query
        required: false
        type: string
        enum:
          - "true"
          - "false"
        description: Include timing stats (for status)
    responses:
      200:
        description: Command executed successfully
        schema:
          type: object
          properties:
            status:
              type: string
              description: Response status or PLC state
      500:
        description: No handler registered or execution error
    """
    key = command_key("GET", command)
    if not may(current_user.role, key):
        return refuse(current_user.role, f"GET {command}")
    if _handler_callback_get is None:
        return jsonify({"error": "No handler registered"}), 500

    try:
        data = request.args.to_dict()
        result = _handler_callback_get(command, data)
        return jsonify(result), 200
    except Exception as e:
        # logger.error("Error in restapi_plc_get: %s", e)
        return jsonify({"error": str(e)}), 500


@restapi_bp.route("/<command>", methods=["POST"])
@jwt_required()
def restapi_plc_post(command):
    """
    Execute PLC control commands (POST).
    ---
    tags:
      - Programs
    security:
      - BearerAuth: []
    consumes:
      - multipart/form-data
    parameters:
      - name: command
        in: path
        required: true
        type: string
        enum:
          - upload-file
        description: |
          Command to execute:
          - upload-file: Upload a PLC program ZIP file for compilation
      - name: file
        in: formData
        required: true
        type: file
        description: ZIP file containing PLC program
    responses:
      200:
        description: Command executed successfully
        schema:
          type: object
          properties:
            UploadFileFail:
              type: string
              description: Error message (empty on success)
            CompilationStatus:
              type: string
              enum:
                - IDLE
                - UNZIPPING
                - COMPILING
                - SUCCESS
                - FAILED
              description: Current compilation status
      400:
        description: plugin-command with a plugin name outside [A-Za-z0-9_-][A-Za-z0-9._-]{0,62}
      413:
        description: Body larger than the limit (236 MiB for upload-file, 1 MiB otherwise)
      500:
        description: No handler registered or execution error
    """
    key = command_key("POST", command)
    if not may(current_user.role, key):
        return refuse(current_user.role, f"POST {command}")
    if _handler_callback_post is None:
        return jsonify({"error": "No handler registered"}), 500

    if command == "upload-file":
        request.max_content_length = UPLOAD_MAX_CONTENT_LENGTH

    try:
        data = request.get_json(silent=True) or {}
        result = _handler_callback_post(command, data)
        return jsonify(result), 200
    except HTTPException:
        raise
    except Exception as e:
        # logger.error("Error in restapi_plc_post: %s", e)
        return jsonify({"error": str(e)}), 500
