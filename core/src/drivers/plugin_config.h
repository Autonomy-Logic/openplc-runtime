// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef PLUGIN_CONFIG_H
#define PLUGIN_CONFIG_H

#define MAX_PLUGIN_NAME_LEN 64
#define MAX_PLUGIN_PATH_LEN 256

typedef struct
{
    char name[MAX_PLUGIN_NAME_LEN];
    char path[MAX_PLUGIN_PATH_LEN];
    int enabled;
    int type; // 0 = python, 1 = native
    char plugin_related_config_path[MAX_PLUGIN_PATH_LEN];
    char venv_path[MAX_PLUGIN_PATH_LEN]; // Path to virtual environment
} plugin_config_t;

/**
 * Parse a plugin config the runtime owns (plugins.conf).
 *
 * Entries whose `path` contains a ".." component are rejected and skipped;
 * absolute paths are allowed, because an operator may legitimately point a
 * hand-written plugins.conf at one.
 */
int parse_plugin_config(const char *config_file, plugin_config_t *configs, int max_configs);

/**
 * @brief Parse a plugin config from an upload (vpp_plugins.conf). Rejects
 *        `..` traversal AND absolute/Windows-drive-prefixed paths so the
 *        dlopen target stays inside the runtime tree.
 */
int parse_plugin_config_contained(const char *config_file, plugin_config_t *configs,
                                  int max_configs);

#define PLUGIN_CONFIG_ETHERCAT_NAME "ethercat"
#define PLUGIN_CONFIG_ETHERCAT_IOMAPPING_PATH "./build/plugins/ethercat_iomapping.json"

#define PLUGIN_CONFIG_MIGRATE_REWRITTEN 1
#define PLUGIN_CONFIG_MIGRATE_UNCHANGED 0
#define PLUGIN_CONFIG_MIGRATE_NOT_WRITTEN (-1)
#define PLUGIN_CONFIG_MIGRATE_FILE_DAMAGED (-2)

/**
 * @brief Rewrite, in place, the config path (field 5) of every `ethercat` entry of a
 *        plugins.conf whose last path component is `ethercat.json` or `ethercat_config.json`
 *        to PLUGIN_CONFIG_ETHERCAT_IOMAPPING_PATH. Every other byte is kept; the file named
 *        by the old path is never opened. Each write is flushed and synced before closing.
 *
 * @return PLUGIN_CONFIG_MIGRATE_REWRITTEN when the file was rewritten.
 * @return PLUGIN_CONFIG_MIGRATE_UNCHANGED when nothing changed (no legacy entry, file absent
 *         or `config_file` NULL).
 * @return PLUGIN_CONFIG_MIGRATE_NOT_WRITTEN when the file could not be read or opened for
 *         writing, or when writing the migrated content failed and the original content was
 *         written back; the file holds its original bytes.
 * @return PLUGIN_CONFIG_MIGRATE_FILE_DAMAGED when writing the migrated content failed and
 *         writing the original content back failed too; the file content is unknown.
 *
 * Logs only on PLUGIN_CONFIG_MIGRATE_REWRITTEN; the caller reports the failures.
 */
int plugin_config_migrate_legacy_file(const char *config_file);

/**
 * @brief Set the config path of every legacy `ethercat` entry (same rule as
 *        plugin_config_migrate_legacy_file) to PLUGIN_CONFIG_ETHERCAT_IOMAPPING_PATH.
 *
 * @return Number of entries changed; 0 when `configs` is NULL or `count` <= 0.
 */
int plugin_config_migrate_legacy_entries(plugin_config_t *configs, int count);

#endif // PLUGIN_CONFIG_H
