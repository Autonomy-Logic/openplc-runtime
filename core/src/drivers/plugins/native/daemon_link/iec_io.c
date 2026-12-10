// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file iec_io.c
 * @brief IEC location parser, image table lookups and payload field copies.
 */

#include "iec_io.h"

#include "../plugin_image_sizes.h"

#include <ctype.h>
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* Journal buffer-type ids for the INPUT image; must match journal_buffer_type_t. */
#define JOURNAL_BOOL_INPUT 0
#define JOURNAL_BYTE_INPUT 3
#define JOURNAL_INT_INPUT 5
#define JOURNAL_DINT_INPUT 8
#define JOURNAL_LINT_INPUT 11

int iec_io_parse_location(const char *loc_str, iec_location_t *loc)
{
    if (!loc_str || !loc)
        return -1;

    const char *p = loc_str;
    if (*p != '%')
        return -1;
    p++;

    switch (toupper((unsigned char)*p)) {
    case 'I': loc->direction = IEC_DIR_INPUT; break;
    case 'Q': loc->direction = IEC_DIR_OUTPUT; break;
    default: return -1;
    }
    p++;

    switch (toupper((unsigned char)*p)) {
    case 'X': loc->size = IEC_SIZE_BIT; break;
    case 'B': loc->size = IEC_SIZE_BYTE; break;
    case 'W': loc->size = IEC_SIZE_WORD; break;
    case 'D': loc->size = IEC_SIZE_DWORD; break;
    case 'L': loc->size = IEC_SIZE_LWORD; break;
    default: return -1;
    }
    p++;

    if (!isdigit((unsigned char)*p))
        return -1;
    char *endptr = NULL;
    errno = 0;
    long byte_val = strtol(p, &endptr, 10);
    if (endptr == p || errno == ERANGE || byte_val < 0 || byte_val > IEC_IO_MAX_BYTE_INDEX)
        return -1;
    loc->byte_index = (int)byte_val;
    p = endptr;

    loc->bit_index = -1;
    if (*p == '.') {
        p++;
        if (!isdigit((unsigned char)*p))
            return -1;
        long bit_val = strtol(p, &endptr, 10);
        if (endptr == p || bit_val < 0 || bit_val > 7)
            return -1;
        if (loc->size != IEC_SIZE_BIT)
            return -1;
        loc->bit_index = (int)bit_val;
        p = endptr;
    } else if (loc->size == IEC_SIZE_BIT) {
        loc->bit_index = 0;
    }

    return *p == '\0' ? 0 : -1;
}

int iec_io_size_bits(iec_size_t size)
{
    switch (size) {
    case IEC_SIZE_BIT: return 1;
    case IEC_SIZE_BYTE: return 8;
    case IEC_SIZE_WORD: return 16;
    case IEC_SIZE_DWORD: return 32;
    case IEC_SIZE_LWORD: return 64;
    }
    return 0;
}

bool iec_io_same_location(const iec_location_t *a, const iec_location_t *b)
{
    return a->direction == b->direction && a->size == b->size && a->byte_index == b->byte_index &&
           a->bit_index == b->bit_index;
}

/* The image table that stores (direction, size); only %I and %Q are mapped. Spelled out: the
 * two enums are in unrelated orders, so a cast would land in another table. */
static image_table_id_t table_for(iec_dir_t dir, iec_size_t size)
{
    const int in = (dir == IEC_DIR_INPUT);
    switch (size) {
    case IEC_SIZE_BIT: return in ? IMAGE_TABLE_BOOL_INPUT : IMAGE_TABLE_BOOL_OUTPUT;
    case IEC_SIZE_BYTE: return in ? IMAGE_TABLE_BYTE_INPUT : IMAGE_TABLE_BYTE_OUTPUT;
    case IEC_SIZE_WORD: return in ? IMAGE_TABLE_INT_INPUT : IMAGE_TABLE_INT_OUTPUT;
    case IEC_SIZE_DWORD: return in ? IMAGE_TABLE_DINT_INPUT : IMAGE_TABLE_DINT_OUTPUT;
    case IEC_SIZE_LWORD: return in ? IMAGE_TABLE_LINT_INPUT : IMAGE_TABLE_LINT_OUTPUT;
    }
    return IMAGE_TABLE_COUNT;
}

/* Elements of the location's own table. args->buffer_size is the smallest table on a per-table
 * run, so it is used only when the runtime delivered no sizes and every table has that length. */
uint32_t iec_io_table_reach(const iec_location_t *loc, const plugin_runtime_args_t *args)
{
    if (!plugin_image_sizes_known())
        return args->buffer_size > 0 ? (uint32_t)args->buffer_size : 0u;
    return plugin_image_table_capacity(table_for(loc->direction, loc->size));
}

void *iec_io_resolve_ptr(const iec_location_t *loc, plugin_runtime_args_t *args)
{
    int i = loc->byte_index;
    if (loc->direction == IEC_DIR_INPUT) {
        switch (loc->size) {
        case IEC_SIZE_BIT:
            return args->bool_input ? args->bool_input[i][loc->bit_index] : NULL;
        case IEC_SIZE_BYTE: return args->byte_input ? args->byte_input[i] : NULL;
        case IEC_SIZE_WORD: return args->int_input ? args->int_input[i] : NULL;
        case IEC_SIZE_DWORD: return args->dint_input ? args->dint_input[i] : NULL;
        case IEC_SIZE_LWORD: return args->lint_input ? args->lint_input[i] : NULL;
        }
    } else {
        switch (loc->size) {
        case IEC_SIZE_BIT:
            return args->bool_output ? args->bool_output[i][loc->bit_index] : NULL;
        case IEC_SIZE_BYTE: return args->byte_output ? args->byte_output[i] : NULL;
        case IEC_SIZE_WORD: return args->int_output ? args->int_output[i] : NULL;
        case IEC_SIZE_DWORD: return args->dint_output ? args->dint_output[i] : NULL;
        case IEC_SIZE_LWORD: return args->lint_output ? args->lint_output[i] : NULL;
        }
    }
    return NULL;
}

uint64_t iec_io_read_field(const uint8_t *payload, uint32_t bit_offset, int bits)
{
    if ((bit_offset & 7) == 0 && bits >= 8) {
        uint64_t v = 0;
        const uint8_t *p = payload + bit_offset / 8;
        for (int i = bits / 8 - 1; i >= 0; i--)
            v = (v << 8) | p[i];
        return v;
    }
    uint64_t v = 0;
    for (int i = 0; i < bits; i++) {
        uint32_t b = bit_offset + (uint32_t)i;
        if (payload[b / 8] >> (b % 8) & 1)
            v |= (uint64_t)1 << i;
    }
    return v;
}

void iec_io_write_field(uint8_t *payload, uint32_t bit_offset, int bits, uint64_t v)
{
    if ((bit_offset & 7) == 0 && bits >= 8) {
        uint8_t *p = payload + bit_offset / 8;
        for (int i = 0; i < bits / 8; i++)
            p[i] = (uint8_t)(v >> (8 * i));
        return;
    }
    for (int i = 0; i < bits; i++) {
        uint32_t b = bit_offset + (uint32_t)i;
        uint8_t mask = (uint8_t)(1u << (b % 8));
        if (v >> i & 1)
            payload[b / 8] |= mask;
        else
            payload[b / 8] &= (uint8_t)~mask;
    }
}

void iec_io_journal_input(plugin_runtime_args_t *args, iec_size_t size, int index, int bit,
                          uint64_t v)
{
    switch (size) {
    case IEC_SIZE_BIT: args->journal_write_bool(JOURNAL_BOOL_INPUT, index, bit, (int)v); break;
    case IEC_SIZE_BYTE: args->journal_write_byte(JOURNAL_BYTE_INPUT, index, (uint8_t)v); break;
    case IEC_SIZE_WORD: args->journal_write_int(JOURNAL_INT_INPUT, index, (uint16_t)v); break;
    case IEC_SIZE_DWORD: args->journal_write_dint(JOURNAL_DINT_INPUT, index, (uint32_t)v); break;
    case IEC_SIZE_LWORD: args->journal_write_lint(JOURNAL_LINT_INPUT, index, v); break;
    }
}

uint64_t iec_io_load_output(iec_size_t size, const void *plc_ptr)
{
    switch (size) {
    case IEC_SIZE_BIT: return *(const uint8_t *)plc_ptr ? 1 : 0;
    case IEC_SIZE_BYTE: return *(const uint8_t *)plc_ptr;
    case IEC_SIZE_WORD: return *(const uint16_t *)plc_ptr;
    case IEC_SIZE_DWORD: return *(const uint32_t *)plc_ptr;
    case IEC_SIZE_LWORD: return *(const uint64_t *)plc_ptr;
    }
    return 0;
}

char *iec_io_read_file(const char *path, char *err, size_t err_size)
{
    FILE *fp = fopen(path, "rb");
    if (fp == NULL) {
        snprintf(err, err_size, "cannot open %s: %s", path, strerror(errno));
        return NULL;
    }
    long size = fseek(fp, 0, SEEK_END) == 0 ? ftell(fp) : -1;
    if (size < 0 || size > 16 * 1024 * 1024 || fseek(fp, 0, SEEK_SET) != 0) {
        fclose(fp);
        snprintf(err, err_size, "%s: unreadable or too large", path);
        return NULL;
    }
    char *text = malloc((size_t)size + 1);
    if (text == NULL) {
        fclose(fp);
        snprintf(err, err_size, "out of memory");
        return NULL;
    }
    size_t n = fread(text, 1, (size_t)size, fp);
    fclose(fp);
    text[n] = '\0';
    return text;
}

int iec_io_json_u16(const cJSON *item, uint16_t *out)
{
    if (cJSON_IsNumber(item)) {
        if (item->valuedouble < 0 || item->valuedouble > 0xFFFF ||
            item->valuedouble != (double)item->valueint)
            return -1;
        *out = (uint16_t)item->valueint;
        return 0;
    }
    if (!cJSON_IsString(item))
        return -1;
    char *end = NULL;
    unsigned long v = strtoul(item->valuestring, &end, 0);
    if (end == item->valuestring || *end != '\0' || v > 0xFFFF)
        return -1;
    *out = (uint16_t)v;
    return 0;
}

const cJSON *iec_io_layout_unit(const cJSON *layout, const char *key, const char *name)
{
    const cJSON *u;
    cJSON_ArrayForEach(u, cJSON_GetObjectItemCaseSensitive(layout, key))
    {
        const cJSON *v = cJSON_GetObjectItemCaseSensitive(u, "name");
        if (cJSON_IsString(v) && strcmp(v->valuestring, name) == 0)
            return u;
    }
    return NULL;
}

int iec_io_layout_index(const cJSON *unit)
{
    const cJSON *idx = cJSON_GetObjectItemCaseSensitive(unit, "index");
    if (!cJSON_IsNumber(idx) || idx->valuedouble < 0 || idx->valuedouble != (double)idx->valueint)
        return -1;
    return idx->valueint;
}

int iec_io_layout_bytes(const cJSON *unit, const char *field, uint32_t max, uint32_t *out)
{
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(unit, field);
    if (!cJSON_IsNumber(v) || v->valuedouble < 0 || v->valuedouble > (double)max)
        return -1;
    *out = (uint32_t)v->valuedouble;
    return 0;
}

int iec_io_check_reach(const iec_location_t *loc, const char *label,
                       const plugin_runtime_args_t *args, char *err, size_t err_size)
{
    const uint32_t reach = iec_io_table_reach(loc, args);
    if (loc->byte_index >= 0 && (uint32_t)loc->byte_index < reach)
        return 0;
    snprintf(err, err_size, "%s is outside the %u element(s) that area has", label, reach);
    return -1;
}
