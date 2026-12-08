# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Keep the destructive integration suite out of a bare ``pytest`` run.

``pytest.ini`` sets ``testpaths = tests`` and ``python_files = test_*.py``, so
``pytest`` from the repository root used to collect ``test_bootloader.py``.
Every case there starts by wiping ``/var/lib/openplc-runtime`` and force-
removing the runtime container. Run as root on a device -- or in the dev
container -- that destroys users, credentials, the stored project, retained
variables and any VPP licences, and stops a running PLC. Nothing about the
command typed suggests that.

The suite is meant to run only through ``tests/integration/harness.sh``, which
builds a disposable Docker-in-Docker host for it.

The MQTT suite in ``mqtt/`` needs root, its own network namespace and
Mosquitto. It is collected only with ``OPENPLC_MQTT_IT=1``, which
``tests/integration/mqtt/run.sh`` sets once it has built that environment.
"""

import os

collect_ignore = ["test_bootloader.py"]

if os.environ.get("OPENPLC_MQTT_IT") != "1":
    collect_ignore.append("mqtt")
