# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import sys

# Parse --print-debug argument before any logger imports
# This must happen first so LoggerConfig.print_debug is set before loggers are created
_print_debug = "--print-debug" in sys.argv

from webserver.logger.config import LoggerConfig

LoggerConfig.print_debug = _print_debug

import errno
import json
import os
import platform
import shutil
import signal
import ssl
import tempfile
import threading
import zipfile
from pathlib import Path
from typing import Callable, Final, Optional

import flask
import flask_login

from webserver import hardware_id, project_snapshot
from webserver.credentials import CertGen
from webserver.debug_websocket import init_debug_websocket
from webserver.discovery.discovery_routes import discovery_bp
from webserver.discovery.network_discovery import responder as network_discovery_responder
from webserver.etherdog_manager import EtherDogManager, legacy_ethercat_config_in_use
from webserver.hmi_proxy import hmi_bp, init_hmi_proxy
from webserver.logger import get_logger
from webserver.plcapp_management import (
    MAX_FILE_SIZE,
    BuildStatus,
    analyze_zip,
    apply_image_conf,
    apply_retain_conf,
    apply_vpp_plugin_conf,
    build_state,
    ensure_plc_stopped,
    run_compile,
    safe_extract,
    update_plugin_configurations,
)
from webserver.request_handler import BoundedDiscardRequestHandler
from webserver.restapi import (
    app_restapi,
    apply_user_schema_migrations,
    db,
    register_callback_get,
    register_callback_post,
    repair_missing_admin,
    restapi_bp,
)
from webserver.runtimemanager import RuntimeManager
from webserver.socket_fields import is_plugin_name
from webserver.zip_entry import EntryTooLargeError, read_entry_bounded

logger, _ = get_logger("logger", use_buffer=True)

app = flask.Flask(__name__)
app.secret_key = str(os.urandom(16))

login_manager = flask_login.LoginManager()
login_manager.init_app(app)

# EtherDOG first: plc_main's EtherCAT plugin reads the session file it writes, and a PLC that
# auto-starts at boot needs the bus configured before its plugins start.
etherdog_manager = EtherDogManager()
etherdog_manager.start()

runtime_manager = RuntimeManager(
    runtime_path="./build/plc_main",
    plc_socket="/run/runtime/plc_runtime.socket",
    log_socket="/run/runtime/log_runtime.socket",
    print_debug=_print_debug,
)

runtime_manager.start()

# UDP discovery responder so the editor can find this runtime on the LAN.
# Failure to bind is logged and ignored — discovery is a convenience, not a
# hard dependency.
network_discovery_responder.start()

# Store in Flask app config so blueprints can access via current_app
# without triggering a re-import of this module (which would create
# a duplicate RuntimeManager when run with python -m webserver.app).
app_restapi.config["RUNTIME_MANAGER"] = runtime_manager
app_restapi.config["ETHERDOG_MANAGER"] = etherdog_manager

BASE_DIR: Final[Path] = Path(__file__).parent
CERT_FILE: Final[Path] = (BASE_DIR / "certOPENPLC.pem").resolve()
KEY_FILE: Final[Path] = (BASE_DIR / "keyOPENPLC.pem").resolve()
HOSTNAME: Final[str] = "localhost"


def handle_start_plc(data: dict) -> dict:
    response = runtime_manager.start_plc()
    return {"status": response}


def handle_stop_plc(data: dict) -> dict:
    response = runtime_manager.stop_plc()
    return {"status": response}


def handle_runtime_logs(data: dict) -> dict:
    if "id" in data:
        min_id = int(data["id"])
    else:
        min_id = None
    if "level" in data:
        level = data["level"]
    else:
        level = None
    response = runtime_manager.get_logs(min_id=min_id, level=level)
    return {"runtime-logs": response}


def handle_compilation_status(data: dict) -> dict:
    return {
        "status": build_state.status.name,
        "logs": build_state.logs[:],  # all lines
        "exit_code": build_state.exit_code,
    }


def parse_timing_stats(stats_response: Optional[str]) -> Optional[dict]:
    """
    Parse the STATS response from the runtime.
    Expected format: STATS:{json_object}
    Returns the parsed JSON object or None if parsing fails.
    """
    if stats_response is None:
        return None

    # Remove the STATS: prefix
    if stats_response.startswith("STATS:"):
        json_str = stats_response[6:].strip()
    else:
        return None

    try:
        return json.loads(json_str)
    except json.JSONDecodeError:
        return None


def parse_switch_position(switch_response: Optional[str]) -> Optional[str]:
    """
    Parse the SWITCH response from the runtime.
    Expected format: ``SWITCH:RUN`` / ``SWITCH:STOP`` / ``SWITCH:UNKNOWN``.
    Returns ``"run"`` / ``"stop"`` / ``"unknown"``, or None when the response is
    unusable. ``SWITCH:UNKNOWN`` means a switch owner has not reported a
    position since its last init.
    """
    if switch_response is None:
        return None
    value = switch_response.strip()
    if value == "SWITCH:RUN":
        return "run"
    if value == "SWITCH:STOP":
        return "stop"
    if value == "SWITCH:UNKNOWN":
        return "unknown"
    return None


def handle_status(data: dict) -> dict:
    response = runtime_manager.status_plc()
    if response is None:
        return {"status": "No response from runtime"}

    result: dict = {"status": response}

    # Mode-switch position. Additive key: an older editor ignores it, and a
    # runtime with no switch-aware plugin reports "run".
    switch_position = parse_switch_position(runtime_manager.switch_plc())
    if switch_position is not None:
        result["switchPosition"] = switch_position

    # Only fetch timing stats if explicitly requested via include_stats parameter.
    # This avoids acquiring the stats mutex on every status poll, which could
    # introduce latency to the critical PLC scan cycle.
    include_stats = data.get("include_stats", "").lower() == "true"
    if include_stats:
        stats_response = runtime_manager.stats_plc()
        timing_stats = parse_timing_stats(stats_response)
        if timing_stats is not None:
            result["timing_stats"] = timing_stats

    return result


def handle_ping(data: dict) -> dict:
    response = runtime_manager.ping()
    return {"status": response}


def handle_list_serial_ports(data: dict) -> dict:
    """
    List available serial ports on the system.

    Returns:
        {
            "ports": [
                {"device": "/dev/ttyUSB0", "description": "USB-Serial Controller"},
                {"device": "/dev/ttyACM0", "description": "Arduino Uno"},
                ...
            ]
        }
    """
    try:
        import serial.tools.list_ports

        ports = serial.tools.list_ports.comports()
        port_list = [
            {
                "device": port.device,
                "description": port.description or port.device,
            }
            for port in ports
        ]
        return {"ports": port_list}
    except ImportError:
        return {"error": "pyserial not installed", "ports": []}
    except Exception as e:
        return {"error": str(e), "ports": []}


def handle_switch(data: dict) -> dict:
    """
    Report the run/stop mode-switch position on its own, for callers that want
    it without a full status poll. Devices with no switch owner always answer
    "run"; "unknown" means a switch owner has not reported a position.
    """
    position = parse_switch_position(runtime_manager.switch_plc())
    return {"switchPosition": position if position is not None else "unknown"}


GET_HANDLERS: dict[str, Callable[[dict], dict]] = {
    "start-plc": handle_start_plc,
    "stop-plc": handle_stop_plc,
    "runtime-logs": handle_runtime_logs,
    "compilation-status": handle_compilation_status,
    "status": handle_status,
    "ping": handle_ping,
    "serial-ports": handle_list_serial_ports,
    "switch": handle_switch,
}


def restapi_callback_get(argument: str, data: dict) -> dict:
    """
    Dispatch GET callbacks by argument.
    """
    # logger.debug("GET | Received argument: %s, data: %s", argument, data)
    handler = GET_HANDLERS.get(argument)
    if handler:
        return handler(data)
    return {"error": "Unknown argument"}


def stage_project_snapshot() -> str:
    """Stage the optional source-project snapshot that rides along with an upload.

    Returns an empty string when there was nothing to store or it was stored,
    and a human-readable reason otherwise. Never raises: the snapshot is the
    optional half of the request and must not be able to fail a program upload.

    The two fields are deliberately separate from ``program.zip``. Inside it
    they would run through ``analyze_zip`` and be extracted into
    ``core/generated``, where the next upload would wipe them and the compiler
    would try to build them. The metadata is separate from the archive for the
    same reason in reverse: the runtime never opens the archive, so anything it
    needs to say about the stored project has to arrive already parsed.
    """
    snapshot_file = flask.request.files.get("snapshot")
    if snapshot_file is None:
        return ""

    raw_metadata = flask.request.form.get("snapshot_metadata")
    if not raw_metadata:
        return "Snapshot ignored: the upload carried an archive but no snapshot_metadata"

    try:
        metadata = project_snapshot.normalize_metadata(json.loads(raw_metadata))
    except json.JSONDecodeError as e:
        return f"Snapshot ignored: snapshot_metadata is not valid JSON ({e})"
    except project_snapshot.SnapshotError as e:
        return f"Snapshot ignored: {e}"

    # Guard the size BEFORE the bytes are read into memory: stage() also caps,
    # but only after the part is already in RAM. Read one byte past the cap
    # to detect overshoot; declared content_length is a hint, not the guard.
    declared = snapshot_file.content_length
    if declared and declared > project_snapshot.MAX_SNAPSHOT_BYTES:
        return (
            f"Snapshot ignored: archive is too large "
            f"({declared} bytes, limit {project_snapshot.MAX_SNAPSHOT_BYTES})"
        )

    try:
        blob = snapshot_file.read(project_snapshot.MAX_SNAPSHOT_BYTES + 1)
    except (OSError, IOError) as e:
        return f"Snapshot ignored: could not read the uploaded archive ({e})"

    if len(blob) > project_snapshot.MAX_SNAPSHOT_BYTES:
        return (
            f"Snapshot ignored: archive is too large "
            f"(limit {project_snapshot.MAX_SNAPSHOT_BYTES} bytes)"
        )

    try:
        project_snapshot.stage(blob, metadata)
    except project_snapshot.SnapshotError as e:
        return f"Snapshot ignored: {e}"

    return ""


# First versions that split the EtherCAT configuration into busconfig and iomapping
ETHERDOG_MIN_RUNTIME_VERSION = "4.3.0"
ETHERDOG_MIN_EDITOR_VERSION = "4.3.2"

# How long an upload waits for a running PLC to stop
PLC_STOP_TIMEOUT_S = 30.0


# Bound on the legacy EtherCAT check's read; real bus configurations are far smaller.
ETHERCAT_JSON_MAX_BYTES: Final[int] = 16 * 1024 * 1024


def _upload_has_legacy_ethercat(zip_file, valid_files) -> bool:
    """True when the upload's conf/ethercat.json (pre-split format) describes EtherCAT masters.

    Raises ``EntryTooLargeError`` when that file is over ``ETHERCAT_JSON_MAX_BYTES``.
    """
    names = [
        info.filename
        for info in valid_files
        if info.filename == "conf/ethercat.json" or info.filename.endswith("/conf/ethercat.json")
    ]
    if not names:
        return False
    try:
        with zipfile.ZipFile(zip_file, "r") as zf:
            data = read_entry_bounded(zf, zf.getinfo(names[0]), ETHERCAT_JSON_MAX_BYTES)
        text = data.decode("utf-8", errors="replace")
    except (zipfile.BadZipFile, KeyError, OSError) as e:
        logger.warning("Could not inspect conf/ethercat.json in the upload: %s", e)
        return False
    with tempfile.TemporaryDirectory() as tmp:
        conf = Path(tmp)
        (conf / "ethercat.json").write_text(text, encoding="utf-8")
        return legacy_ethercat_config_in_use(conf)


# One upload at a time: from the busy check until the compile thread starts, an upload replaces
# core/generated and the EtherCAT bus configuration.
_upload_lock = threading.Lock()


def handle_upload_file(data: dict) -> dict:
    if not _upload_lock.acquire(blocking=False):
        return {
            "UploadFileFail": "Another upload is in progress, please wait",
            "CompilationStatus": build_state.status.name,
        }
    try:
        return _handle_upload_file(data)
    finally:
        _upload_lock.release()


def _handle_upload_file(data: dict) -> dict:
    """Checks, extracts and starts compiling an uploaded program.

    The upload's ``hmi/`` folder (docs/HMI.md) is checked before anything on the device changes;
    an upload without ``hmi/`` keeps the installed HMI across the wipe of ``core/generated``.
    """
    if build_state.status == BuildStatus.COMPILING:
        return {
            "UploadFileFail": "Runtime is compiling another program, please wait",
            "CompilationStatus": build_state.status.name,
        }

    build_state.clear()  # remove all previous build logs

    if "file" not in flask.request.files:
        build_state.status = BuildStatus.FAILED
        return {
            "UploadFileFail": "No file part in the request",
            "CompilationStatus": build_state.status.name,
        }

    zip_file = flask.request.files["file"]

    if zip_file.content_length > MAX_FILE_SIZE:
        build_state.status = BuildStatus.FAILED
        return {
            "UploadFileFail": f"File is too large (limit {MAX_FILE_SIZE // (1024 * 1024)} MB)",
            "CompilationStatus": build_state.status.name,
        }

    try:
        build_state.status = BuildStatus.UNZIPPING
        safe, valid_files = analyze_zip(zip_file)
        if not safe:
            build_state.status = BuildStatus.FAILED
            return {
                "UploadFileFail": "; ".join(
                    ["Uploaded ZIP file failed safety checks", *build_state.refusals]
                ),
                "CompilationStatus": build_state.status.name,
            }

        extract_dir = "core/generated"

        from webserver import hmi_upload
        from webserver.plcapp_management import extracted_names

        try:
            hmi_plan = hmi_upload.plan_from_zip(zip_file, extracted_names(valid_files))
        except hmi_upload.HmiUploadError as e:
            build_state.status = BuildStatus.FAILED
            build_state.log(f"[ERROR] HMI: {e}\n")
            return {
                "UploadFileFail": f"HMI: {e}",
                "CompilationStatus": build_state.status.name,
            }

        # Programs built before the EtherCAT configuration split carry one ethercat.json that
        # the runtime no longer reads. Refuse them before anything on the device changes.
        try:
            legacy_ethercat = _upload_has_legacy_ethercat(zip_file, valid_files)
        except EntryTooLargeError as e:
            build_state.status = BuildStatus.FAILED
            build_state.log(f"[ERROR] {e}\n")
            return {"UploadFileFail": str(e), "CompilationStatus": build_state.status.name}
        if legacy_ethercat:
            build_state.status = BuildStatus.FAILED
            return {
                "UploadFileFail": (
                    "This program was built with an Editor that writes the old EtherCAT "
                    "configuration (conf/ethercat.json), which runtime "
                    f"{ETHERDOG_MIN_RUNTIME_VERSION} and newer no longer read. Rebuild it with "
                    f"OpenPLC Editor {ETHERDOG_MIN_EDITOR_VERSION} or newer."
                ),
                "CompilationStatus": build_state.status.name,
            }

        # The Editor stops the PLC before uploading; other clients may not. Nothing below may
        # run beside the old program: the EtherCAT bus configuration is staged next.
        stopped, was_running = ensure_plc_stopped(runtime_manager, timeout_s=PLC_STOP_TIMEOUT_S)
        if not stopped:
            build_state.status = BuildStatus.FAILED
            return {
                "UploadFileFail": "The running PLC could not be stopped; upload cancelled",
                "CompilationStatus": build_state.status.name,
            }
        if was_running:
            build_state.log("[WARNING] The PLC was running; stopped it before the upload\n")

        # Clear the stored snapshot together with the program it describes.
        # Done here (not on arrival) so a rejected upload leaves program and
        # snapshot both untouched. An upload with no snapshot therefore
        # erases the stored one.
        project_snapshot.clear()

        with hmi_upload.keep_previous(extract_dir, hmi_plan):
            if os.path.exists(extract_dir):
                shutil.rmtree(extract_dir)

            safe_extract(zip_file, extract_dir, valid_files)
        hmi_upload.apply(extract_dir, hmi_plan, build_state.log)

        # Apply VPP plugin conf from upload (copy if present, delete if not)
        apply_vpp_plugin_conf(extract_dir)

        # Project owns retain.conf: an upload with it installs; without it
        # removes the device's copy. Retained VALUES are not cleared here;
        # the store compares program MD5 at start, which also works on
        # baremetal where no webserver observes an upload.
        apply_retain_conf(extract_dir)

        # I/O image sizes, same route and the same present/absent handling --
        # but for a different reason, which is worth not conflating. A missing
        # retain.conf above is an instruction ("switch the store off"); a
        # missing image.conf says nothing, because the runtime can always size
        # the image from the located variables of the program it just loaded.
        # The device's copy is removed anyway, because a STALE one is worse than
        # none: the previous project's sizes would otherwise keep memory
        # reserved for a program that is no longer here.
        apply_image_conf(extract_dir)

        # Update built-in plugin configurations based on extracted config files
        update_plugin_configurations(extract_dir)

        # The bus half of the EtherCAT configuration belongs to EtherDOG.
        busconfig = Path(extract_dir) / "conf" / "ethercat_busconfig.json"
        etherdog_manager.apply_busconfig(busconfig if busconfig.exists() else None)

        # ?clean=1 — wired from the editor's "Clean build and upload" UI
        # option. Forces a full recompile by wiping core/build/ and the
        # ccache contents before invoking compile.sh. Older editors
        # don't pass this flag, so behaviour for them is unchanged.
        clean_build = flask.request.args.get("clean") == "1"

        # Stage AFTER the extract succeeded: run_compile's finally promotes or
        # discards. Staging earlier risks leaving a snapshot behind if the
        # extract throws before the compile thread starts.
        snapshot_error = stage_project_snapshot()

        # Start compilation in a separate thread
        build_state.status = BuildStatus.COMPILING

        task_compile = threading.Thread(
            target=run_compile,
            args=(runtime_manager,),
            kwargs={"cwd": extract_dir, "clean": clean_build},
            daemon=True,
        )

        task_compile.start()

        # A snapshot error is reported alongside, not as a failure: the new
        # program is live either way, and losing retrievability is less bad
        # than refusing the upload over the optional half.
        return {
            "UploadFileFail": "",
            "CompilationStatus": build_state.status.name,
            "ProjectSnapshotWarning": snapshot_error,
        }

    except (OSError, IOError) as e:
        build_state.status = BuildStatus.FAILED
        build_state.log(f"[ERROR] File system error: {e}")
        return {
            "UploadFileFail": f"File system error: {e}",
            "CompilationStatus": build_state.status.name,
        }
    except Exception as e:
        build_state.status = BuildStatus.FAILED
        build_state.log(f"[ERROR] Unexpected error: {e}")
        return {
            "UploadFileFail": f"Unexpected error: {e}",
            "CompilationStatus": build_state.status.name,
        }


def handle_plugin_command(data: dict) -> dict:
    plugin_name = data.get("plugin")
    command = data.get("command")
    params = data.get("params", {})

    if not plugin_name or not command:
        return {"error": "Missing 'plugin' or 'command'"}
    if not is_plugin_name(plugin_name):
        logger.warning("Refused plugin command: invalid plugin name")
        flask.abort(flask.make_response(flask.jsonify({"error": "Invalid plugin name"}), 400))

    command_json = json.dumps({"command": command, "params": params})
    return runtime_manager.send_plugin_command(plugin_name, command_json)


POST_HANDLERS: dict[str, Callable[[dict], dict]] = {
    "upload-file": handle_upload_file,
    "plugin-command": handle_plugin_command,
}


def restapi_callback_post(argument: str, data: dict) -> dict:
    """
    Dispatch POST callbacks by argument.
    """
    # logger.debug("POST | Received argument: %s, data: %s", argument, data)
    handler = POST_HANDLERS.get(argument)

    if not handler:
        return {"PostRequestError": "Unknown argument"}

    return handler(data)


def _stop_on_signal(signum: int, _frame: object) -> None:
    # Same shutdown path as Ctrl+C, so EtherDOG zeroes the outputs and plc_main stops cleanly
    signal.signal(signum, signal.SIG_IGN)  # a repeat must not interrupt the cleanup
    raise KeyboardInterrupt(f"signal {signum}")


def run_https():
    for sig in (signal.SIGTERM, getattr(signal, "SIGHUP", None)):
        if sig is not None:
            signal.signal(sig, _stop_on_signal)

    # rest api register
    app_restapi.register_blueprint(restapi_bp, url_prefix="/api")
    app_restapi.register_blueprint(discovery_bp)
    app_restapi.register_blueprint(hmi_bp)
    register_callback_get(restapi_callback_get)
    register_callback_post(restapi_callback_post)

    socketio = init_debug_websocket(app_restapi, runtime_manager.runtime_socket)
    init_hmi_proxy(app_restapi, socketio)

    hardware_id.ensure_stored()

    with app_restapi.app_context():
        try:
            db.create_all()
            # Bring a pre-RBAC database up to the current schema (adds the
            # users.role column in place; no-op once present).
            apply_user_schema_migrations()
            db.session.commit()
            # Data repair for a device with accounts but no admin. Runs
            # separately from the schema migration (which only fires when the
            # role column is missing). Without an admin there is no API path
            # back to having one.
            repair_missing_admin()
            # logger.info("Database tables created successfully.")
        except Exception:
            # logger.error("Error creating database tables: %s", e)
            pass

    # On non-Linux platforms (MSYS2/Cygwin), patch Python SSL recv socket
    # to handle EAGAIN/EWOULDBLOCK errors that cause "Resource temporarily unavailable"
    is_linux = platform.system() == "Linux"
    if not is_linux:
        logger.info(f"Non-Linux platform detected ({platform.system()}). Patching recv socket...")
        _orig_recv = ssl.SSLSocket.recv

        def _patched_recv(self, buflen, flags=0):
            try:
                return _orig_recv(self, buflen, flags)
            except BlockingIOError as e:
                # Only swallow EAGAIN / EWOULDBLOCK (errno 11) - re-raise other errors
                if getattr(e, "errno", None) in (errno.EAGAIN, errno.EWOULDBLOCK, 11):
                    return b""
                raise

        ssl.SSLSocket.recv = _patched_recv

    try:
        cert_gen = CertGen(hostname=HOSTNAME, ip_addresses=["127.0.0.1"])

        # Check if certificate exists. If not, generate one
        if not os.path.exists(CERT_FILE) or not os.path.exists(KEY_FILE):
            # logger.info("Generating https certificate...")
            logger.info("Generating https certificate...")
            cert_gen.generate_self_signed_cert(cert_file=CERT_FILE, key_file=KEY_FILE)
        else:
            logger.warning("Credentials already generated!")

        context = (CERT_FILE, KEY_FILE)
        socketio.run(
            app_restapi,
            debug=False,
            host="0.0.0.0",
            port=8443,
            ssl_context=context,
            use_reloader=False,
            log_output=False,
            allow_unsafe_werkzeug=True,
            request_handler=BoundedDiscardRequestHandler,
        )

    except FileNotFoundError:
        # logger.error("Could not find SSL credentials! %s", e)
        pass
    except ssl.SSLError:
        # logger.error("SSL credentials FAIL! %s", e)
        pass
    except KeyboardInterrupt:
        # logger.info("HTTP server stopped by KeyboardInterrupt")
        pass
    finally:
        etherdog_manager.stop()
        logger.info("Runtime manager stopped")
        runtime_manager.stop()
        network_discovery_responder.stop()


if __name__ == "__main__":
    run_https()
