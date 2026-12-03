// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "plugin_config.h"
#include "../plc_app/utils/log.h"
#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

// Helper function to remove newline characters from string
static void remove_newline(char *str)
{
    if (!str)
    {
        return;
    }

    // Remove \n, \r characters from the end of string
    char *end = str + strlen(str) - 1;
    while (end >= str && (*end == '\n' || *end == '\r' || *end == ' ' || *end == '\t'))
    {
        *end = '\0';
        end--;
    }
}

/**
 * @brief Reject a plugin path that could point outside the runtime tree.
 *
 * `path` is handed to dlopen (VPP) or used as a Python module location, so
 * an upload-supplied config is arbitrary-code selection.
 *
 * @param require_contained 0 rejects only `..` traversal; 1 also rejects
 *        absolute paths (used for upload-supplied configs).
 * @return 1 if acceptable, 0 if rejected.
 */
static int plugin_path_is_acceptable(const char *path, int require_contained)
{
    if (!path || path[0] == '\0')
    {
        return 0;
    }

    /* Any ".." component escapes, in every config, with no legitimate use. */
    const char *cursor = path;
    while (*cursor != '\0')
    {
        if (cursor[0] == '.' && cursor[1] == '.' &&
            (cursor[2] == '\0' || cursor[2] == '/' || cursor[2] == '\\'))
        {
            /* Only a ".." that starts a component counts, so a file legally
             * named "libfoo..so" is not rejected. */
            if (cursor == path || cursor[-1] == '/' || cursor[-1] == '\\')
            {
                return 0;
            }
        }
        cursor++;
    }

    if (require_contained)
    {
        if (path[0] == '/' || path[0] == '\\')
        {
            return 0;
        }
        /* Windows-style drive prefix ("C:\..."), reachable on the Cygwin build. */
        if (path[1] == ':')
        {
            return 0;
        }
    }

    return 1;
}

static int parse_plugin_config_internal(const char *config_file, plugin_config_t *configs,
                                        int max_configs, int require_contained)
{
    FILE *file = fopen(config_file, "r");
    if (!file)
    {
        return -1;
    }

    char line[512];
    int config_count = 0;

    while (fgets(line, sizeof(line), file) && config_count < max_configs)
    {
        // Skip comments and empty lines
        if (line[0] == '#' || line[0] == '\n' || line[0] == '\r')
        {
            continue;
        }

        // Parse plugin configuration: name,path,enabled,type,plugin_related_config_path
        // Parsing name
        char *token = strtok(line, ",");
        if (!token)
            continue;
        strncpy(configs[config_count].name, token, sizeof(configs[config_count].name) - 1);
        configs[config_count].name[sizeof(configs[config_count].name) - 1] = '\0';
        remove_newline(configs[config_count].name);

        // Parsing path
        token = strtok(NULL, ",");
        if (!token)
            continue;
        strncpy(configs[config_count].path, token, sizeof(configs[config_count].path) - 1);
        configs[config_count].path[sizeof(configs[config_count].path) - 1] = '\0';
        remove_newline(configs[config_count].path);

        /* Containment: drop the whole entry rather than load from a path that
         * escapes the runtime tree. Skipping the entry (instead of aborting the
         * parse) keeps one bad line from disabling every other plugin. */
        if (!plugin_path_is_acceptable(configs[config_count].path, require_contained))
        {
            log_error("[PLUGIN] rejected plugin '%s' from %s: path '%s' is not contained in the "
                      "runtime tree",
                      configs[config_count].name, config_file, configs[config_count].path);
            continue;
        }

        // Parsing enabled
        token = strtok(NULL, ",");
        if (!token)
            continue;
        configs[config_count].enabled = atoi(token);

        // Parsing type
        token = strtok(NULL, ",");
        if (!token)
            continue;
        configs[config_count].type = atoi(token);

        // parsing plugin_related_config_path (optional field)
        token = strtok(NULL, ",");
        if (token && strlen(token) > 0)
        {
            log_debug("Found config_path: '%s'", token);
            strncpy(configs[config_count].plugin_related_config_path, token,
                    sizeof(configs[config_count].plugin_related_config_path) - 1);
            configs[config_count]
                .plugin_related_config_path[sizeof(configs[config_count].plugin_related_config_path) -
                                            1] = '\0';
            remove_newline(configs[config_count].plugin_related_config_path);
        }
        else
        {
            log_debug("No config_path found, using empty string");
            // No config path specified, use empty string
            configs[config_count].plugin_related_config_path[0] = '\0';
        }

        // parsing venv_path (optional field)
        token = strtok(NULL, ",\n\r");
        if (token)
        {
            strncpy(configs[config_count].venv_path, token,
                    sizeof(configs[config_count].venv_path) - 1);
            configs[config_count].venv_path[sizeof(configs[config_count].venv_path) - 1] = '\0';
            remove_newline(configs[config_count].venv_path);
        }
        else
        {
            // No venv_path specified, use empty string
            configs[config_count].venv_path[0] = '\0';
        }

        // Incrementing index to target next config
        config_count++;
    }

    fclose(file);
    return config_count;
}

int parse_plugin_config(const char *config_file, plugin_config_t *configs, int max_configs)
{
    return parse_plugin_config_internal(config_file, configs, max_configs, 0);
}

int parse_plugin_config_contained(const char *config_file, plugin_config_t *configs,
                                  int max_configs)
{
    return parse_plugin_config_internal(config_file, configs, max_configs, 1);
}

static const char *const legacy_ethercat_config_files[] = {"ethercat.json", "ethercat_config.json"};

/* Byte span of a text that is not NUL-terminated. */
typedef struct
{
    const char *start;
    size_t len;
} text_span_t;

/* Output buffer with a fixed capacity; appends never grow it. */
typedef struct
{
    char *data;
    size_t len;
    size_t cap;
} text_buffer_t;

/* Drops the leading and trailing bytes of span that appear in chars. */
static text_span_t trim_span(text_span_t span, const char *chars)
{
    const size_t chars_len = strlen(chars);
    while (span.len > 0 && memchr(chars, span.start[0], chars_len) != NULL)
    {
        span.start++;
        span.len--;
    }
    while (span.len > 0 && memchr(chars, span.start[span.len - 1], chars_len) != NULL)
    {
        span.len--;
    }
    return span;
}

/* Returns 1 when span holds exactly the bytes of literal. */
static int span_equals(text_span_t span, const char *literal)
{
    return strlen(literal) == span.len && memcmp(span.start, literal, span.len) == 0;
}

/* Returns 1 when name is the ethercat entry and the last path component of config_path names a
 * legacy EtherCAT config file. */
static int is_legacy_ethercat_entry(text_span_t name, text_span_t config_path)
{
    if (!span_equals(trim_span(name, " \t"), PLUGIN_CONFIG_ETHERCAT_NAME))
    {
        return 0;
    }

    const text_span_t path = trim_span(config_path, " \t\r\n");
    text_span_t base       = path;
    for (size_t i = 0; i < path.len; i++)
    {
        if (path.start[i] == '/' || path.start[i] == '\\')
        {
            base.start = path.start + i + 1;
            base.len   = path.len - i - 1;
        }
    }

    for (size_t i = 0;
         i < sizeof(legacy_ethercat_config_files) / sizeof(legacy_ethercat_config_files[0]); i++)
    {
        if (span_equals(base, legacy_ethercat_config_files[i]))
        {
            return 1;
        }
    }
    return 0;
}

/* Finds field 1 (name) and field 5 (config path) of a plugins.conf line without its line
 * ending. Returns 1 when the line has a field 5, 0 otherwise. */
static int split_config_line(text_span_t line, text_span_t *name, text_span_t *config_path)
{
    size_t field_start = 0;
    int field          = 1;
    for (size_t i = 0; i <= line.len; i++)
    {
        if (i < line.len && line.start[i] != ',')
        {
            continue;
        }
        if (field == 1)
        {
            name->start = line.start;
            name->len   = i;
        }
        else if (field == 5)
        {
            config_path->start = line.start + field_start;
            config_path->len   = i - field_start;
            return 1;
        }
        field++;
        field_start = i + 1;
    }
    return 0;
}

/* Appends len bytes of src; returns -1 without writing when they do not fit. */
static int buffer_append(text_buffer_t *buffer, const char *src, size_t len)
{
    if (len > buffer->cap - buffer->len)
    {
        return -1;
    }
    memcpy(buffer->data + buffer->len, src, len);
    buffer->len += len;
    return 0;
}

/* Reads the whole of file into a new NUL-terminated buffer the caller frees; NULL on failure. */
static char *read_whole_file(FILE *file, size_t *size)
{
    if (fseek(file, 0, SEEK_END) != 0)
    {
        return NULL;
    }
    const long end = ftell(file);
    if (end < 0 || fseek(file, 0, SEEK_SET) != 0)
    {
        return NULL;
    }

    char *data = malloc((size_t)end + 1);
    if (!data)
    {
        return NULL;
    }
    const size_t got = fread(data, 1, (size_t)end, file);
    if (got != (size_t)end || ferror(file))
    {
        free(data);
        return NULL;
    }
    data[got] = '\0';
    *size     = got;
    return data;
}

/* Outcome of write_whole_file. */
typedef enum
{
    WRITE_DONE,
    WRITE_NOT_OPENED,
    WRITE_FAILED,
} write_result_t;

/* Replaces the content of path, in place, with len bytes of data, flushed and synced.
 * WRITE_NOT_OPENED leaves the file untouched; WRITE_FAILED means it may be truncated.
 * A failed fsync only warns: the bytes already reached the file. */
static write_result_t write_whole_file(const char *path, const char *data, size_t len)
{
    FILE *file = fopen(path, "wb");
    if (!file)
    {
        return WRITE_NOT_OPENED;
    }
    const int failed = fwrite(data, 1, len, file) != len || fflush(file) != 0;
    if (!failed && fsync(fileno(file)) != 0)
    {
        log_warn("[PLUGIN] %s: fsync failed (%s); written but not synced", path, strerror(errno));
    }
    if (fclose(file) != 0 || failed)
    {
        return WRITE_FAILED;
    }
    return WRITE_DONE;
}

/* Copies text into out with field 5 of every legacy ethercat line replaced. Returns the number of
 * lines changed, or -1 when out is too small; *first_old receives the first replaced field. */
static int migrate_legacy_text(text_span_t text, text_buffer_t *out, text_span_t *first_old)
{
    const size_t new_len = strlen(PLUGIN_CONFIG_ETHERCAT_IOMAPPING_PATH);
    int migrated         = 0;
    size_t pos           = 0;

    while (pos < text.len)
    {
        const char *newline = memchr(text.start + pos, '\n', text.len - pos);
        const size_t next   = newline ? (size_t)(newline - text.start) + 1 : text.len;
        size_t text_end     = newline ? next - 1 : text.len;
        if (text_end > pos && text.start[text_end - 1] == '\r')
        {
            text_end--;
        }

        const text_span_t line = {text.start + pos, text_end - pos};
        text_span_t name       = {NULL, 0};
        text_span_t old_path   = {NULL, 0};
        if (line.len > 0 && line.start[0] != '#' && split_config_line(line, &name, &old_path) &&
            is_legacy_ethercat_entry(name, old_path))
        {
            const size_t before = (size_t)(old_path.start - line.start);
            const size_t after  = pos + before + old_path.len;
            if (buffer_append(out, text.start + pos, before) != 0 ||
                buffer_append(out, PLUGIN_CONFIG_ETHERCAT_IOMAPPING_PATH, new_len) != 0 ||
                buffer_append(out, text.start + after, next - after) != 0)
            {
                return -1;
            }
            if (migrated == 0)
            {
                *first_old = old_path;
            }
            migrated++;
        }
        else if (buffer_append(out, text.start + pos, next - pos) != 0)
        {
            return -1;
        }
        pos = next;
    }
    return migrated;
}

int plugin_config_migrate_legacy_file(const char *config_file)
{
    if (!config_file)
    {
        return PLUGIN_CONFIG_MIGRATE_UNCHANGED;
    }

    FILE *in = fopen(config_file, "rb");
    if (!in)
    {
        return errno == ENOENT ? PLUGIN_CONFIG_MIGRATE_UNCHANGED
                               : PLUGIN_CONFIG_MIGRATE_NOT_WRITTEN;
    }
    size_t size   = 0;
    char *content = read_whole_file(in, &size);
    if (fclose(in) != 0 || !content)
    {
        free(content);
        return PLUGIN_CONFIG_MIGRATE_NOT_WRITTEN;
    }

    size_t lines = 1;
    for (size_t i = 0; i < size; i++)
    {
        if (content[i] == '\n')
        {
            lines++;
        }
    }
    const size_t new_len = strlen(PLUGIN_CONFIG_ETHERCAT_IOMAPPING_PATH);
    if (lines > (SIZE_MAX - size - 1) / new_len)
    {
        free(content);
        return PLUGIN_CONFIG_MIGRATE_NOT_WRITTEN;
    }

    text_buffer_t out = {NULL, 0, size + lines * new_len};
    out.data          = malloc(out.cap + 1);
    if (!out.data)
    {
        free(content);
        return PLUGIN_CONFIG_MIGRATE_NOT_WRITTEN;
    }

    const text_span_t text = {content, size};
    text_span_t first_old  = {"", 0};
    const int migrated     = migrate_legacy_text(text, &out, &first_old);
    if (migrated <= 0)
    {
        free(out.data);
        free(content);
        return migrated == 0 ? PLUGIN_CONFIG_MIGRATE_UNCHANGED : PLUGIN_CONFIG_MIGRATE_NOT_WRITTEN;
    }

    int result = PLUGIN_CONFIG_MIGRATE_REWRITTEN;
    switch (write_whole_file(config_file, out.data, out.len))
    {
    case WRITE_DONE:
        log_info("[PLUGIN] %s: migrated %d ethercat config path(s), first '%.*s', to '%s'",
                 config_file, migrated, (int)first_old.len, first_old.start,
                 PLUGIN_CONFIG_ETHERCAT_IOMAPPING_PATH);
        break;
    case WRITE_NOT_OPENED:
        result = PLUGIN_CONFIG_MIGRATE_NOT_WRITTEN;
        break;
    case WRITE_FAILED:
        result = write_whole_file(config_file, content, size) == WRITE_DONE
                     ? PLUGIN_CONFIG_MIGRATE_NOT_WRITTEN
                     : PLUGIN_CONFIG_MIGRATE_FILE_DAMAGED;
        break;
    }
    free(out.data);
    free(content);
    return result;
}

int plugin_config_migrate_legacy_entries(plugin_config_t *configs, int count)
{
    if (!configs || count <= 0)
    {
        return 0;
    }

    int changed = 0;
    for (int i = 0; i < count; i++)
    {
        plugin_config_t *entry = &configs[i];
        const text_span_t name = {entry->name, strnlen(entry->name, sizeof(entry->name))};
        const text_span_t path = {
            entry->plugin_related_config_path,
            strnlen(entry->plugin_related_config_path, sizeof(entry->plugin_related_config_path))};
        if (is_legacy_ethercat_entry(name, path))
        {
            snprintf(entry->plugin_related_config_path, sizeof(entry->plugin_related_config_path),
                     "%s", PLUGIN_CONFIG_ETHERCAT_IOMAPPING_PATH);
            changed++;
        }
    }
    return changed;
}
