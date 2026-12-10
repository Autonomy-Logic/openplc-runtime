// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file iec_io.h
 * @brief IEC location parsing and the copies between a frame payload and the image tables.
 *
 * Shared by the fieldbus client plugins that map process data to %I and %Q locations.
 */

#ifndef IEC_IO_H
#define IEC_IO_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "cJSON.h"
#include "plugin_types.h"

/** Highest byte index a location may use; the runtime's journal indexes are 16-bit. */
#define IEC_IO_MAX_BYTE_INDEX 65535

typedef enum { IEC_SIZE_BIT, IEC_SIZE_BYTE, IEC_SIZE_WORD, IEC_SIZE_DWORD, IEC_SIZE_LWORD } iec_size_t;
typedef enum { IEC_DIR_INPUT, IEC_DIR_OUTPUT } iec_dir_t;

/** A parsed IEC 61131-3 location such as "%IX0.3" or "%QW12". */
typedef struct {
    iec_dir_t direction;
    iec_size_t size;
    int byte_index;
    int bit_index; /* 0-7 for X, -1 otherwise */
} iec_location_t;

/**
 * @brief Parse "%[IQ][XBWDL]<byte>[.<bit>]"; the bit part is only valid for X.
 * @return 0 on success, -1 on a malformed location.
 */
int iec_io_parse_location(const char *loc_str, iec_location_t *loc);

/** Width in bits of a location of @p size. */
int iec_io_size_bits(iec_size_t size);

bool iec_io_same_location(const iec_location_t *a, const iec_location_t *b);

/** Number of elements the image table that stores @p loc has. */
uint32_t iec_io_table_reach(const iec_location_t *loc, const plugin_runtime_args_t *args);

/** The PLC variable bound to @p loc, or NULL when the program does not declare it. */
void *iec_io_resolve_ptr(const iec_location_t *loc, plugin_runtime_args_t *args);

/** Read @p bits little-endian bits at @p bit_offset of @p payload. */
uint64_t iec_io_read_field(const uint8_t *payload, uint32_t bit_offset, int bits);

/** Write the low @p bits of @p v little-endian at @p bit_offset of @p payload. */
void iec_io_write_field(uint8_t *payload, uint32_t bit_offset, int bits, uint64_t v);

/** Write @p v to the %I image through the journal (lock-free). */
void iec_io_journal_input(plugin_runtime_args_t *args, iec_size_t size, int index, int bit,
                          uint64_t v);

/** Value of the %Q variable at @p plc_ptr. Call between image_lock/unlock. */
uint64_t iec_io_load_output(iec_size_t size, const void *plc_ptr);

/** Read a whole text file (up to 16 MiB), heap-allocated; NULL with @p err filled on failure. */
char *iec_io_read_file(const char *path, char *err, size_t err_size);

/** A 16-bit value given as a JSON number or as a string in C notation ("0x6000"). */
int iec_io_json_u16(const cJSON *item, uint16_t *out);

/** The element of the layout's array @p key whose "name" is @p name, or NULL. */
const cJSON *iec_io_layout_unit(const cJSON *layout, const char *key, const char *name);

/** A layout unit's "index", or -1 when it is missing, negative or not an integer. */
int iec_io_layout_index(const cJSON *unit);

/** A layout unit's region size @p field, from 0 to @p max bytes. Returns 0 or -1. */
int iec_io_layout_bytes(const cJSON *unit, const char *field, uint32_t max, uint32_t *out);

/** 0 when @p loc is inside its image table, else -1 with @p err naming @p label and the size. */
int iec_io_check_reach(const iec_location_t *loc, const char *label,
                       const plugin_runtime_args_t *args, char *err, size_t err_size);

#endif /* IEC_IO_H */
