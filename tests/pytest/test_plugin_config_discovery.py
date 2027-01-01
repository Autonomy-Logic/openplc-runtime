# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

from pathlib import Path

from webserver.plugin_config_model import PluginConfig, PluginsConfiguration, PluginType


def test_configuration_directory_is_a_literal_path(tmp_path: Path) -> None:
    directory = tmp_path / "line[1]"
    directory.mkdir()
    config = directory / "demo.json"
    config.write_text("{}")
    plugin = PluginConfig("demo", "demo.py", False, PluginType.PYTHON)
    model = PluginsConfiguration(plugins=[plugin])
    model.update_plugins_from_config_dir(str(directory))
    assert plugin.enabled
    assert plugin.config_path == str(config)


def test_json_directory_is_not_a_plugin_configuration(tmp_path: Path) -> None:
    (tmp_path / "demo.json").mkdir()
    plugin = PluginConfig("demo", "demo.py", False, PluginType.PYTHON)
    model = PluginsConfiguration(plugins=[plugin])
    model.update_plugins_from_config_dir(str(tmp_path))
    assert not plugin.enabled
