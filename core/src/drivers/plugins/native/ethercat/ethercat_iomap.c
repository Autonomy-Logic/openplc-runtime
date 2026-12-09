// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file ethercat_iomap.c
 * @brief Mapping file parser, layout join and per-cycle copies for the EtherCAT client.
 */

#include "ethercat_iomap.h"

#include "etherdog_link.h"

#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

int ecat_io_parse_iec_location(const char *loc_str, iec_location_t *loc)
{
    return iec_io_parse_location(loc_str, loc);
}

/* --- mapping file ------------------------------------------------------------------------ */

static int parse_hex16(const cJSON *item, uint16_t *out)
{
    if (cJSON_IsNumber(item)) {
        if (item->valuedouble < 0 || item->valuedouble > 0xFFFF)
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

/* An entry may not repeat a key of its master, nor a location used anywhere in the mapping. */
static int check_duplicates(const ecat_iomap_t *map, const ecat_iomap_master_t *mm,
                            const ecat_iomap_entry_t *me, const char *path, char *err,
                            size_t err_size)
{
    for (int k = 0; k < mm->entry_count; k++) {
        const ecat_iomap_entry_t *o = &mm->entries[k];
        if (o->slave == me->slave && o->index == me->index && o->subindex == me->subindex) {
            snprintf(err, err_size,
                     "%s: master '%s': process data entry (slave %d, 0x%04X:%u) is mapped twice: "
                     "%s and %s",
                     path, mm->name, me->slave, me->index, me->subindex, o->iec_location,
                     me->iec_location);
            return -1;
        }
    }
    for (int mi = 0; mi < map->master_count; mi++) {
        const ecat_iomap_master_t *om = &map->masters[mi];
        for (int k = 0; k < om->entry_count; k++) {
            const ecat_iomap_entry_t *o = &om->entries[k];
            if (iec_io_same_location(&o->loc, &me->loc)) {
                snprintf(err, err_size,
                         "%s: %s is mapped twice: master '%s' slave %d 0x%04X:%u and master '%s' "
                         "slave %d 0x%04X:%u",
                         path, me->iec_location, om->name, o->slave, o->index, o->subindex,
                         mm->name, me->slave, me->index, me->subindex);
                return -1;
            }
        }
    }
    return 0;
}

void ecat_iomap_free(ecat_iomap_t *map)
{
    for (int i = 0; i < ECAT_IOMAP_MAX_MASTERS; i++)
        free(map->masters[i].entries);
    memset(map, 0, sizeof(*map));
}

int ecat_iomap_load(const char *path, ecat_iomap_t *map, char *err, size_t err_size)
{
    ecat_iomap_free(map);
    char *text = iec_io_read_file(path, err, err_size);
    if (text == NULL)
        return -1;

    cJSON *root = cJSON_Parse(text);
    free(text);
    if (root == NULL) {
        snprintf(err, err_size, "%s is not valid JSON", path);
        return -1;
    }

    int rc = -1;
    const cJSON *version = cJSON_GetObjectItemCaseSensitive(root, "version");
    const cJSON *masters = cJSON_GetObjectItemCaseSensitive(root, "masters");
    if (!cJSON_IsNumber(version) || version->valueint != 1) {
        snprintf(err, err_size, "%s: unsupported mapping version (expected 1)", path);
        goto done;
    }
    if (!cJSON_IsArray(masters)) {
        snprintf(err, err_size, "%s: missing 'masters' array", path);
        goto done;
    }

    const cJSON *m;
    cJSON_ArrayForEach(m, masters)
    {
        if (map->master_count >= ECAT_IOMAP_MAX_MASTERS) {
            snprintf(err, err_size, "%s: more than %d masters", path, ECAT_IOMAP_MAX_MASTERS);
            goto done;
        }
        ecat_iomap_master_t *mm = &map->masters[map->master_count++];
        const cJSON *name = cJSON_GetObjectItemCaseSensitive(m, "name");
        const cJSON *entries = cJSON_GetObjectItemCaseSensitive(m, "entries");
        if (!cJSON_IsString(name) || !cJSON_IsArray(entries)) {
            snprintf(err, err_size, "%s: each master needs 'name' and 'entries'", path);
            goto done;
        }
        for (int k = 0; k < map->master_count - 1; k++) {
            if (strcmp(map->masters[k].name, name->valuestring) == 0) {
                snprintf(err, err_size, "%s: master name '%s' is used twice", path,
                         name->valuestring);
                goto done;
            }
        }
        snprintf(mm->name, sizeof(mm->name), "%s", name->valuestring);
        int declared = cJSON_GetArraySize(entries);
        mm->entries = calloc(declared > 0 ? (size_t)declared : 1u, sizeof(*mm->entries));
        if (mm->entries == NULL) {
            snprintf(err, err_size, "%s: out of memory for master '%s' (%d entries)", path,
                     mm->name, declared);
            goto done;
        }
        mm->entry_cap = declared;

        const cJSON *e;
        cJSON_ArrayForEach(e, entries)
        {
            ecat_iomap_entry_t *me = &mm->entries[mm->entry_count];
            const cJSON *slave = cJSON_GetObjectItemCaseSensitive(e, "slave");
            const cJSON *index = cJSON_GetObjectItemCaseSensitive(e, "index");
            const cJSON *sub = cJSON_GetObjectItemCaseSensitive(e, "subindex");
            const cJSON *loc = cJSON_GetObjectItemCaseSensitive(e, "iec_location");
            if (!cJSON_IsNumber(slave) || slave->valueint < 1 || parse_hex16(index, &me->index) ||
                !cJSON_IsNumber(sub) || sub->valueint < 0 || sub->valueint > 255 ||
                !cJSON_IsString(loc) || strlen(loc->valuestring) >= sizeof(me->iec_location)) {
                snprintf(err, err_size, "%s: master '%s' entry %d is malformed", path, mm->name,
                         mm->entry_count);
                goto done;
            }
            me->slave = slave->valueint;
            me->subindex = (uint8_t)sub->valueint;
            snprintf(me->iec_location, sizeof(me->iec_location), "%s", loc->valuestring);
            if (iec_io_parse_location(me->iec_location, &me->loc) != 0) {
                snprintf(err, err_size, "%s: invalid IEC location '%s' (slave %d, 0x%04X:%u)",
                         path, me->iec_location, me->slave, me->index, me->subindex);
                goto done;
            }
            if (check_duplicates(map, mm, me, path, err, err_size) != 0)
                goto done;
            mm->entry_count++;
        }
    }
    rc = 0;

done:
    cJSON_Delete(root);
    if (rc != 0)
        ecat_iomap_free(map);
    return rc;
}

/* --- binding ------------------------------------------------------------------------------ */

static const cJSON *find_layout_master(const cJSON *layout, const char *name)
{
    const cJSON *masters = cJSON_GetObjectItemCaseSensitive(layout, "masters");
    const cJSON *m;
    cJSON_ArrayForEach(m, masters)
    {
        const cJSON *n = cJSON_GetObjectItemCaseSensitive(m, "name");
        if (cJSON_IsString(n) && strcmp(n->valuestring, name) == 0)
            return m;
    }
    return NULL;
}

/* The layout entry for @p me; *matches counts every entry with its key. */
static const cJSON *find_layout_entry(const cJSON *lm, const ecat_iomap_entry_t *me, int *matches)
{
    const cJSON *entries = cJSON_GetObjectItemCaseSensitive(lm, "entries");
    const cJSON *found = NULL;
    const cJSON *e;
    *matches = 0;
    cJSON_ArrayForEach(e, entries)
    {
        const cJSON *slave = cJSON_GetObjectItemCaseSensitive(e, "slave");
        const cJSON *index = cJSON_GetObjectItemCaseSensitive(e, "index");
        const cJSON *sub = cJSON_GetObjectItemCaseSensitive(e, "subindex");
        uint16_t idx = 0;
        if (cJSON_IsNumber(slave) && slave->valueint == me->slave && parse_hex16(index, &idx) == 0 &&
            idx == me->index && cJSON_IsNumber(sub) && sub->valueint == me->subindex) {
            if (found == NULL)
                found = e;
            (*matches)++;
        }
    }
    return found;
}

/* A process image size from the layout: a number from 0 to what one data frame carries. */
static int read_image_bytes(const cJSON *lm, const char *field, uint32_t *out)
{
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(lm, field);
    if (!cJSON_IsNumber(v) || v->valuedouble < 0 || v->valuedouble > (double)EDL_MAX_PAYLOAD)
        return -1;
    *out = (uint32_t)v->valuedouble;
    return 0;
}

void ecat_iomap_unbind(ecat_bound_map_t *bound)
{
    for (int i = 0; i < ECAT_IOMAP_MAX_MASTERS; i++) {
        free(bound->masters[i].inputs);
        free(bound->masters[i].outputs);
    }
    memset(bound, 0, sizeof(*bound));
}

static int bind_masters(const ecat_iomap_t *map, const cJSON *layout, plugin_runtime_args_t *args,
                        ecat_bound_map_t *out, char *err, size_t err_size)
{

    for (int mi = 0; mi < map->master_count; mi++) {
        const ecat_iomap_master_t *mm = &map->masters[mi];
        const cJSON *lm = find_layout_master(layout, mm->name);
        if (lm == NULL) {
            snprintf(err, err_size, "master '%s' is mapped but not running in EtherDOG", mm->name);
            return -1;
        }
        const cJSON *idx = cJSON_GetObjectItemCaseSensitive(lm, "index");
        const cJSON *ready = cJSON_GetObjectItemCaseSensitive(lm, "ready");
        if (!cJSON_IsNumber(idx) || idx->valueint < 0 || idx->valueint >= ECAT_IOMAP_MAX_MASTERS) {
            snprintf(err, err_size, "master '%s': invalid index in layout", mm->name);
            return ECAT_IOMAP_CONFIG_ERROR;
        }
        if (!cJSON_IsTrue(ready)) {
            snprintf(out->not_ready[out->not_ready_count++], ECAT_IOMAP_NAME_LEN, "%s", mm->name);
            continue;
        }

        ecat_bound_master_t *bm = &out->masters[idx->valueint];
        if (bm->active) {
            snprintf(err, err_size, "master '%s': layout index %d is bound twice", mm->name,
                     idx->valueint);
            return ECAT_IOMAP_CONFIG_ERROR;
        }
        bm->active = true;
        if (read_image_bytes(lm, "output_bytes", &bm->output_bytes) != 0 ||
            read_image_bytes(lm, "input_bytes", &bm->input_bytes) != 0) {
            snprintf(err, err_size,
                     "master '%s': the layout's process image size is missing or larger than the "
                     "%u bytes a data frame carries",
                     mm->name, (unsigned)EDL_MAX_PAYLOAD);
            return ECAT_IOMAP_CONFIG_ERROR;
        }
        size_t slots = mm->entry_count > 0 ? (size_t)mm->entry_count : 1u;
        bm->inputs = calloc(slots, sizeof(*bm->inputs));
        bm->outputs = calloc(slots, sizeof(*bm->outputs));
        if (bm->inputs == NULL || bm->outputs == NULL) {
            snprintf(err, err_size, "master '%s': out of memory for %d mapped entries", mm->name,
                     mm->entry_count);
            return ECAT_IOMAP_CONFIG_ERROR;
        }

        for (int ei = 0; ei < mm->entry_count; ei++) {
            const ecat_iomap_entry_t *me = &mm->entries[ei];
            int matches = 0;
            const cJSON *le = find_layout_entry(lm, me, &matches);
            if (le == NULL) {
                snprintf(err, err_size,
                         "%s (master '%s', slave %d, 0x%04X:%u) has no matching process data entry",
                         me->iec_location, mm->name, me->slave, me->index, me->subindex);
                return ECAT_IOMAP_CONFIG_ERROR;
            }
            if (matches > 1) {
                snprintf(err, err_size,
                         "%s (master '%s'): the layout lists slave %d, 0x%04X:%u in %d PDOs, so the "
                         "mapping cannot tell which one",
                         me->iec_location, mm->name, me->slave, me->index, me->subindex, matches);
                return ECAT_IOMAP_CONFIG_ERROR;
            }
            const cJSON *dir = cJSON_GetObjectItemCaseSensitive(le, "direction");
            int bit_offset = (int)cJSON_GetNumberValue(cJSON_GetObjectItemCaseSensitive(le, "bit_offset"));
            int bit_length = (int)cJSON_GetNumberValue(cJSON_GetObjectItemCaseSensitive(le, "bit_length"));
            bool is_output = cJSON_IsString(dir) && strcmp(dir->valuestring, "output") == 0;
            if (is_output != (me->loc.direction == IEC_DIR_OUTPUT)) {
                snprintf(err, err_size, "%s (slave %d, 0x%04X:%u) is %s data but mapped to %s",
                         me->iec_location, me->slave, me->index, me->subindex,
                         is_output ? "output" : "input", me->loc.direction == IEC_DIR_OUTPUT ? "%Q" : "%I");
                return ECAT_IOMAP_CONFIG_ERROR;
            }
            if (bit_length != iec_io_size_bits(me->loc.size)) {
                snprintf(err, err_size, "%s (slave %d, 0x%04X:%u) is %d bits wide but the location holds %d",
                         me->iec_location, me->slave, me->index, me->subindex, bit_length,
                         iec_io_size_bits(me->loc.size));
                return ECAT_IOMAP_CONFIG_ERROR;
            }
            uint32_t region_bits = 8u * (is_output ? bm->output_bytes : bm->input_bytes);
            if (bit_offset < 0 || (uint32_t)(bit_offset + bit_length) > region_bits) {
                snprintf(err, err_size, "%s: layout offset out of range", me->iec_location);
                return ECAT_IOMAP_CONFIG_ERROR;
            }
            const uint32_t reach = iec_io_table_reach(&me->loc, args);
            if (me->loc.byte_index < 0 || (uint32_t)me->loc.byte_index >= reach) {
                snprintf(err, err_size, "%s is outside the %u element(s) that area has",
                         me->iec_location, reach);
                return ECAT_IOMAP_CONFIG_ERROR;
            }

            ecat_xfer_t x = {
                .bit_offset = (uint32_t)bit_offset,
                .bit_length = (uint8_t)bit_length,
                .size = me->loc.size,
                .plc_ptr = iec_io_resolve_ptr(&me->loc, args),
                .journal_index = me->loc.byte_index,
                .journal_bit = me->loc.size == IEC_SIZE_BIT ? me->loc.bit_index : 0,
            };
            int *count = is_output ? &bm->output_count : &bm->input_count;
            if (is_output) {
                if (x.plc_ptr == NULL)
                    continue; /* location not declared in the program */
                bm->outputs[(*count)++] = x;
            } else {
                bm->inputs[(*count)++] = x;
            }
        }
    }
    if (map->master_count > 0 && out->not_ready_count == map->master_count) {
        snprintf(err, err_size, "no mapped master is operational (first: '%s')", out->not_ready[0]);
        return -1;
    }
    return 0;
}

int ecat_iomap_bind(const ecat_iomap_t *map, const cJSON *layout, plugin_runtime_args_t *args,
                    ecat_bound_map_t *out, char *err, size_t err_size)
{
    ecat_iomap_unbind(out);
    int rc = bind_masters(map, layout, args, out, err, err_size);
    if (rc != 0)
        ecat_iomap_unbind(out);
    return rc;
}

/* --- per-cycle copies ----------------------------------------------------------------------- */

void ecat_iomap_publish_inputs(const ecat_bound_master_t *m, const uint8_t *payload, size_t len,
                               plugin_runtime_args_t *args)
{
    if (len < m->input_bytes)
        return;
    for (int i = 0; i < m->input_count; i++) {
        const ecat_xfer_t *x = &m->inputs[i];
        uint64_t v = iec_io_read_field(payload, x->bit_offset, x->bit_length);
        iec_io_journal_input(args, x->size, x->journal_index, x->journal_bit, v);
    }
}

void ecat_iomap_collect_outputs(const ecat_bound_master_t *m, uint8_t *payload, size_t len)
{
    if (len > EDL_MAX_PAYLOAD)
        return;
    memset(payload, 0, len);
    if (len < m->output_bytes)
        return;
    for (int i = 0; i < m->output_count; i++) {
        const ecat_xfer_t *x = &m->outputs[i];
        uint64_t v = iec_io_load_output(x->size, x->plc_ptr);
        iec_io_write_field(payload, x->bit_offset, x->bit_length, v);
    }
}
