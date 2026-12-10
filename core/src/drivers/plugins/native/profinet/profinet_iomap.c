// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file profinet_iomap.c
 * @brief Mapping file parser, layout join and per-frame copies for the PROFINET client.
 */

#include "profinet_iomap.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* --- mapping file ------------------------------------------------------------------------ */

/* Refuse a member of @p obj that is not in @p allowed (NULL-terminated). */
static int check_fields(const cJSON *obj, const char *const *allowed, const char *where,
                        char *err, size_t err_size)
{
    const cJSON *item;
    cJSON_ArrayForEach(item, obj)
    {
        bool known = false;
        for (int i = 0; allowed[i] != NULL && !known; i++)
            known = strcmp(item->string, allowed[i]) == 0;
        if (!known) {
            snprintf(err, err_size, "%s: unknown field '%s'", where, item->string);
            return -1;
        }
    }
    return 0;
}

/* A whole number from 0 to @p max; @p fallback when the field is absent and that is allowed. */
static int read_uint(const cJSON *obj, const char *field, uint64_t max, bool required,
                     uint64_t fallback, uint64_t *out, const char *where, char *err,
                     size_t err_size)
{
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(obj, field);
    if (v == NULL && !required) {
        *out = fallback;
        return 0;
    }
    if (!cJSON_IsNumber(v) || v->valuedouble < 0 || v->valuedouble > (double)max ||
        v->valuedouble != (double)(uint64_t)v->valuedouble) {
        snprintf(err, err_size, "%s: '%s' must be a whole number from 0 to %llu", where, field,
                 (unsigned long long)max);
        return -1;
    }
    *out = (uint64_t)v->valuedouble;
    return 0;
}

/* Index of the string field's value in @p names, @p fallback when absent, -1 when invalid. */
static int read_choice(const cJSON *obj, const char *field, const char *const *names,
                       int fallback, const char *where, char *err, size_t err_size)
{
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(obj, field);
    if (v == NULL)
        return fallback;
    char list[96] = "";
    for (int i = 0; names[i] != NULL; i++) {
        if (cJSON_IsString(v) && strcmp(v->valuestring, names[i]) == 0)
            return i;
        size_t used = strlen(list);
        snprintf(list + used, sizeof(list) - used, "%s'%s'", i ? ", " : "", names[i]);
    }
    snprintf(err, err_size, "%s: '%s' must be one of %s", where, field, list);
    return -1;
}

static int read_name(const cJSON *obj, const char *field, char *out, const char *where,
                     char *err, size_t err_size)
{
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(obj, field);
    if (!cJSON_IsString(v) || v->valuestring[0] == '\0' ||
        strlen(v->valuestring) >= PN_IOMAP_NAME_LEN) {
        snprintf(err, err_size, "%s: '%s' must be a string of 1 to %d characters", where, field,
                 PN_IOMAP_NAME_LEN - 1);
        return -1;
    }
    snprintf(out, PN_IOMAP_NAME_LEN, "%s", v->valuestring);
    return 0;
}

/* The mapped entry that already uses @p loc, with its device, or NULL. */
static const pn_iomap_entry_t *find_location(const pn_iomap_t *map, const iec_location_t *loc,
                                             const pn_iomap_device_t **device)
{
    for (int ni = 0; ni < map->network_count; ni++) {
        const pn_iomap_network_t *net = &map->networks[ni];
        for (int di = 0; di < net->device_count; di++) {
            const pn_iomap_device_t *dev = &net->devices[di];
            for (int ei = 0; ei < dev->entry_count; ei++) {
                if (iec_io_same_location(&dev->entries[ei].loc, loc)) {
                    *device = dev;
                    return &dev->entries[ei];
                }
            }
        }
    }
    return NULL;
}

/* Validate one entry. A safe_value is limited to 2^53, the largest whole JSON number. */
static int load_entry(const pn_iomap_t *map, const pn_iomap_device_t *dev, const cJSON *e,
                      pn_iomap_entry_t *out, const char *where, char *err, size_t err_size)
{
    static const char *const FIELDS[] = { "slot",       "subslot",      "direction", "byte", "bit",
                                          "bit_length", "iec_location", "safe_value", NULL };
    static const char *const DIRECTIONS[] = { "input", "output", NULL };
    uint64_t slot, byte, bit, bit_length;
    if (!cJSON_IsObject(e)) {
        snprintf(err, err_size, "%s: must be an object", where);
        return -1;
    }
    if (check_fields(e, FIELDS, where, err, err_size) != 0 ||
        read_uint(e, "slot", 0x7FFF, true, 0, &slot, where, err, err_size) != 0 ||
        read_uint(e, "byte", DLINK_MAX_PAYLOAD - 1, true, 0, &byte, where, err, err_size) != 0 ||
        read_uint(e, "bit", 7, false, 0, &bit, where, err, err_size) != 0 ||
        read_uint(e, "bit_length", 64, true, 0, &bit_length, where, err, err_size) != 0)
        return -1;
    if (iec_io_json_u16(cJSON_GetObjectItemCaseSensitive(e, "subslot"), &out->subslot) != 0) {
        snprintf(err, err_size, "%s: 'subslot' must be a number from 0 to 65535", where);
        return -1;
    }
    int direction = read_choice(e, "direction", DIRECTIONS, -1, where, err, err_size);
    if (direction < 0) {
        if (cJSON_GetObjectItemCaseSensitive(e, "direction") == NULL)
            snprintf(err, err_size, "%s: 'direction' is missing", where);
        return -1;
    }
    const cJSON *loc = cJSON_GetObjectItemCaseSensitive(e, "iec_location");
    if (!cJSON_IsString(loc) || strlen(loc->valuestring) >= sizeof(out->iec_location) ||
        iec_io_parse_location(loc->valuestring, &out->loc) != 0) {
        snprintf(err, err_size, "%s: 'iec_location' is not a valid %%I or %%Q location", where);
        return -1;
    }
    snprintf(out->iec_location, sizeof(out->iec_location), "%s", loc->valuestring);
    out->slot = (uint16_t)slot;
    out->byte = (uint32_t)byte;
    out->bit = (uint8_t)bit;

    bool is_output = direction == 1;
    if (is_output != (out->loc.direction == IEC_DIR_OUTPUT)) {
        snprintf(err, err_size, "%s: 'direction' is %s but 'iec_location' %s is %s", where,
                 DIRECTIONS[direction], out->iec_location, is_output ? "%I" : "%Q");
        return -1;
    }
    if ((int)bit_length != iec_io_size_bits(out->loc.size)) {
        snprintf(err, err_size, "%s: 'bit_length' is %d but 'iec_location' %s holds %d bit(s)",
                 where, (int)bit_length, out->iec_location, iec_io_size_bits(out->loc.size));
        return -1;
    }
    if (bit != 0 && out->loc.size != IEC_SIZE_BIT) {
        snprintf(err, err_size, "%s: 'bit' is only valid with 'bit_length' 1", where);
        return -1;
    }

    const cJSON *safe = cJSON_GetObjectItemCaseSensitive(e, "safe_value");
    out->safe_value = 0;
    if (safe != NULL) {
        if (is_output || dev->safe_state != PN_SAFE_VALUE) {
            snprintf(err, err_size,
                     "%s: 'safe_value' is only valid on an input of a device whose "
                     "'input_safe_state' is 'value'",
                     where);
            return -1;
        }
        uint64_t max = bit_length == 64 ? UINT64_MAX : (((uint64_t)1 << bit_length) - 1);
        if (max > ((uint64_t)1 << 53))
            max = (uint64_t)1 << 53;
        if (read_uint(e, "safe_value", max, true, 0, &out->safe_value, where, err, err_size) != 0)
            return -1;
    }

    const pn_iomap_device_t *other_dev = NULL;
    const pn_iomap_entry_t *other = find_location(map, &out->loc, &other_dev);
    if (other != NULL) {
        snprintf(err, err_size, "%s: %s is already mapped to device '%s' slot %u subslot %u",
                 where, out->iec_location, other_dev->reference, other->slot, other->subslot);
        return -1;
    }
    return 0;
}

static int load_device(const pn_iomap_t *map, const pn_iomap_network_t *net, const cJSON *d,
                       pn_iomap_device_t *dev, const char *where, char *err, size_t err_size)
{
    static const char *const FIELDS[] = { "reference", "input_safe_state", "on_loss", "entries",
                                          NULL };
    static const char *const SAFE[] = { "zero", "freeze", "value", NULL };
    static const char *const LOSS[] = { "degrade", "ignore", NULL };
    if (!cJSON_IsObject(d)) {
        snprintf(err, err_size, "%s: must be an object", where);
        return -1;
    }
    if (check_fields(d, FIELDS, where, err, err_size) != 0 ||
        read_name(d, "reference", dev->reference, where, err, err_size) != 0)
        return -1;
    for (int k = 0; k < net->device_count - 1; k++) {
        if (strcmp(net->devices[k].reference, dev->reference) == 0) {
            snprintf(err, err_size, "%s: device reference '%s' is used twice", where,
                     dev->reference);
            return -1;
        }
    }
    int safe = read_choice(d, "input_safe_state", SAFE, PN_SAFE_ZERO, where, err, err_size);
    int loss = safe < 0 ? -1 : read_choice(d, "on_loss", LOSS, PN_LOSS_DEGRADE, where, err, err_size);
    if (loss < 0)
        return -1;
    dev->safe_state = (pn_safe_state_t)safe;
    dev->on_loss = (pn_on_loss_t)loss;

    const cJSON *entries = cJSON_GetObjectItemCaseSensitive(d, "entries");
    if (!cJSON_IsArray(entries)) {
        snprintf(err, err_size, "%s: 'entries' must be an array", where);
        return -1;
    }
    int declared = cJSON_GetArraySize(entries);
    dev->entries = calloc(declared > 0 ? (size_t)declared : 1u, sizeof(*dev->entries));
    if (dev->entries == NULL) {
        snprintf(err, err_size, "%s: out of memory for %d entries", where, declared);
        return -1;
    }
    const cJSON *e;
    cJSON_ArrayForEach(e, entries)
    {
        char entry_where[320];
        snprintf(entry_where, sizeof(entry_where), "%s entry %d", where, dev->entry_count);
        if (load_entry(map, dev, e, &dev->entries[dev->entry_count], entry_where, err, err_size) != 0)
            return -1;
        dev->entry_count++;
    }
    return 0;
}

/* A device is counted before it is loaded, so a failed one is freed with the map. */
static int load_network(pn_iomap_t *map, const cJSON *n, pn_iomap_network_t *net,
                        const char *path, char *err, size_t err_size)
{
    static const char *const FIELDS[] = { "name", "devices", NULL };
    char where[256];
    snprintf(where, sizeof(where), "%s: network %d", path, map->network_count - 1);
    if (!cJSON_IsObject(n)) {
        snprintf(err, err_size, "%s: must be an object", where);
        return -1;
    }
    if (check_fields(n, FIELDS, where, err, err_size) != 0 ||
        read_name(n, "name", net->name, where, err, err_size) != 0)
        return -1;
    for (int k = 0; k < map->network_count - 1; k++) {
        if (strcmp(map->networks[k].name, net->name) == 0) {
            snprintf(err, err_size, "%s: network name '%s' is used twice", path, net->name);
            return -1;
        }
    }
    const cJSON *devices = cJSON_GetObjectItemCaseSensitive(n, "devices");
    if (!cJSON_IsArray(devices)) {
        snprintf(err, err_size, "%s: 'devices' must be an array", where);
        return -1;
    }
    int declared = cJSON_GetArraySize(devices);
    net->devices = calloc(declared > 0 ? (size_t)declared : 1u, sizeof(*net->devices));
    if (net->devices == NULL) {
        snprintf(err, err_size, "%s: out of memory for %d devices", where, declared);
        return -1;
    }
    const cJSON *d;
    cJSON_ArrayForEach(d, devices)
    {
        char dev_where[288];
        snprintf(dev_where, sizeof(dev_where), "%s: network '%s' device %d", path, net->name,
                 net->device_count);
        pn_iomap_device_t *dev = &net->devices[net->device_count++];
        dev->ordinal = map->device_total++;
        if (load_device(map, net, d, dev, dev_where, err, err_size) != 0)
            return -1;
    }
    return 0;
}

void pn_iomap_free(pn_iomap_t *map)
{
    for (int ni = 0; ni < PN_IOMAP_MAX_NETWORKS; ni++) {
        pn_iomap_network_t *net = &map->networks[ni];
        for (int di = 0; di < net->device_count; di++)
            free(net->devices[di].entries);
        free(net->devices);
    }
    memset(map, 0, sizeof(*map));
}

int pn_iomap_load(const char *path, pn_iomap_t *map, char *err, size_t err_size)
{
    static const char *const FIELDS[] = { "version", "networks", NULL };
    pn_iomap_free(map);
    char *text = iec_io_read_file(path, err, err_size);
    if (text == NULL)
        return -1;
    cJSON *root = cJSON_Parse(text);
    free(text);
    if (!cJSON_IsObject(root)) {
        cJSON_Delete(root);
        snprintf(err, err_size, "%s is not a JSON object", path);
        return -1;
    }

    int rc = -1;
    const cJSON *version = cJSON_GetObjectItemCaseSensitive(root, "version");
    const cJSON *networks = cJSON_GetObjectItemCaseSensitive(root, "networks");
    if (check_fields(root, FIELDS, path, err, err_size) != 0)
        goto done;
    if (!cJSON_IsNumber(version) || version->valuedouble != 1) {
        snprintf(err, err_size, "%s: unsupported mapping 'version' (expected 1)", path);
        goto done;
    }
    if (!cJSON_IsArray(networks)) {
        snprintf(err, err_size, "%s: 'networks' must be an array", path);
        goto done;
    }
    const cJSON *n;
    cJSON_ArrayForEach(n, networks)
    {
        if (map->network_count >= PN_IOMAP_MAX_NETWORKS) {
            snprintf(err, err_size, "%s: more than %d networks", path, PN_IOMAP_MAX_NETWORKS);
            goto done;
        }
        pn_iomap_network_t *net = &map->networks[map->network_count++];
        if (load_network(map, n, net, path, err, err_size) != 0)
            goto done;
    }
    rc = 0;

done:
    cJSON_Delete(root);
    if (rc != 0)
        pn_iomap_free(map);
    return rc;
}

/* --- binding ------------------------------------------------------------------------------ */

static bool string_is(const cJSON *obj, const char *field, const char *value)
{
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(obj, field);
    return cJSON_IsString(v) && strcmp(v->valuestring, value) == 0;
}

/* The layout entry of @p kind for (device, slot, subslot, direction); slot < 0 skips those. */
static const cJSON *find_layout_entry(const cJSON *ln, const char *device, const char *kind,
                                      const char *direction, int slot, int subslot)
{
    const cJSON *e;
    cJSON_ArrayForEach(e, cJSON_GetObjectItemCaseSensitive(ln, "entries"))
    {
        if (!string_is(e, "device", device) || !string_is(e, "kind", kind) ||
            !string_is(e, "direction", direction))
            continue;
        if (slot < 0)
            return e;
        const cJSON *s = cJSON_GetObjectItemCaseSensitive(e, "slot");
        uint16_t ss = 0;
        if (cJSON_IsNumber(s) && s->valueint == slot &&
            iec_io_json_u16(cJSON_GetObjectItemCaseSensitive(e, "subslot"), &ss) == 0 &&
            ss == subslot)
            return e;
    }
    return NULL;
}

/* Offset and length of a layout entry inside a region of @p region_bytes. */
static int read_extent(const cJSON *le, uint32_t region_bytes, uint32_t *bit_offset,
                       uint32_t *bit_length)
{
    const cJSON *off = cJSON_GetObjectItemCaseSensitive(le, "bit_offset");
    const cJSON *len = cJSON_GetObjectItemCaseSensitive(le, "bit_length");
    if (!cJSON_IsNumber(off) || !cJSON_IsNumber(len) || off->valuedouble < 0 ||
        len->valuedouble < 0 ||
        off->valuedouble + len->valuedouble > 8.0 * (double)region_bytes)
        return -1;
    *bit_offset = (uint32_t)off->valuedouble;
    *bit_length = (uint32_t)len->valuedouble;
    return 0;
}

static int bind_entry(const cJSON *ln, const pn_iomap_network_t *net, const pn_iomap_device_t *dev,
                      const pn_iomap_entry_t *me, plugin_runtime_args_t *args,
                      const pn_bound_network_t *bn, pn_xfer_t *x, char *err, size_t err_size)
{
    bool is_output = me->loc.direction == IEC_DIR_OUTPUT;
    const char *direction = is_output ? "output" : "input";
    const cJSON *le = find_layout_entry(ln, dev->reference, "data", direction, me->slot,
                                        me->subslot);
    if (le == NULL) {
        snprintf(err, err_size,
                 "%s (network '%s', device '%s', slot %u, subslot %u) has no %s data in the bus "
                 "configuration",
                 me->iec_location, net->name, dev->reference, me->slot, me->subslot, direction);
        return PN_IOMAP_CONFIG_ERROR;
    }
    uint32_t base, length;
    if (read_extent(le, is_output ? bn->output_bytes : bn->input_bytes, &base, &length) != 0) {
        snprintf(err, err_size, "%s: layout offset out of range", me->iec_location);
        return PN_IOMAP_CONFIG_ERROR;
    }
    if (base % 8u != 0) {
        snprintf(err, err_size, "%s: the layout places the submodule's data at bit %u, not on an "
                 "octet", me->iec_location, (unsigned)base);
        return PN_IOMAP_CONFIG_ERROR;
    }
    uint32_t bits = (uint32_t)iec_io_size_bits(me->loc.size);
    uint64_t first = (uint64_t)me->byte * 8u + me->bit;
    if (first + bits > length) {
        snprintf(err, err_size,
                 "%s (device '%s', slot %u, subslot %u): byte %u is outside the %u byte(s) of %s "
                 "data the submodule has",
                 me->iec_location, dev->reference, me->slot, me->subslot, (unsigned)me->byte,
                 (unsigned)(length / 8u), direction);
        return PN_IOMAP_CONFIG_ERROR;
    }
    if (iec_io_check_reach(&me->loc, me->iec_location, args, err, err_size) != 0)
        return PN_IOMAP_CONFIG_ERROR;
    uint32_t iops_byte = 0;
    bool has_iops = false;
    if (!is_output) {
        const cJSON *iops = find_layout_entry(ln, dev->reference, "iops", "input", me->slot,
                                              me->subslot);
        uint32_t iops_bit, iops_len;
        if (iops != NULL) {
            if (read_extent(iops, bn->input_bytes, &iops_bit, &iops_len) != 0 || iops_len != 8 ||
                iops_bit % 8u != 0) {
                snprintf(err, err_size, "%s: the layout's IOPS entry of slot %u, subslot %u is not "
                         "one octet inside the input region", me->iec_location, me->slot,
                         me->subslot);
                return PN_IOMAP_CONFIG_ERROR;
            }
            iops_byte = iops_bit / 8u;
            has_iops = true;
        }
    }
    *x = (pn_xfer_t){
        .bit_offset = base + (uint32_t)first,
        .size = me->loc.size,
        .plc_ptr = iec_io_resolve_ptr(&me->loc, args),
        .index = me->loc.byte_index,
        .bit = me->loc.size == IEC_SIZE_BIT ? me->loc.bit_index : 0,
        .has_iops = has_iops,
        .iops_byte = iops_byte,
        .safe_value = me->safe_value,
    };
    return 0;
}

static int bind_network(const cJSON *ln, const pn_iomap_network_t *net,
                        plugin_runtime_args_t *args, pn_bound_network_t *bn, char *err,
                        size_t err_size)
{
    bn->active = true;
    snprintf(bn->name, sizeof(bn->name), "%s", net->name);
    if (iec_io_layout_bytes(ln, "input_bytes", DLINK_MAX_PAYLOAD, &bn->input_bytes) != 0 ||
        iec_io_layout_bytes(ln, "output_bytes", DLINK_MAX_PAYLOAD, &bn->output_bytes) != 0) {
        snprintf(err, err_size,
                 "network '%s': the layout's region size is missing or larger than the %u bytes "
                 "a data frame carries",
                 net->name, (unsigned)DLINK_MAX_PAYLOAD);
        return PN_IOMAP_CONFIG_ERROR;
    }
    size_t total = 0;
    for (int di = 0; di < net->device_count; di++)
        total += (size_t)net->devices[di].entry_count;
    bn->devices = calloc(net->device_count > 0 ? (size_t)net->device_count : 1u, sizeof(*bn->devices));
    bn->outputs = calloc(total > 0 ? total : 1u, sizeof(*bn->outputs));
    if (bn->devices == NULL || bn->outputs == NULL) {
        snprintf(err, err_size, "network '%s': out of memory for %zu mapped entries", net->name,
                 total);
        return PN_IOMAP_CONFIG_ERROR;
    }

    for (int di = 0; di < net->device_count; di++) {
        const pn_iomap_device_t *dev = &net->devices[di];
        pn_bound_device_t *bd = &bn->devices[bn->device_count++];
        bd->source = dev;

        const cJSON *status = find_layout_entry(ln, dev->reference, "device_status", "input", -1, 0);
        uint32_t status_bit, status_len;
        if (status == NULL) {
            snprintf(err, err_size,
                     "device '%s' of network '%s' is mapped but is not in the bus configuration",
                     dev->reference, net->name);
            return PN_IOMAP_CONFIG_ERROR;
        }
        if (read_extent(status, bn->input_bytes, &status_bit, &status_len) != 0 ||
            status_len != 8 || status_bit % 8 != 0) {
            snprintf(err, err_size,
                     "device '%s' of network '%s': the layout's device_status entry is not one "
                     "octet inside the input region",
                     dev->reference, net->name);
            return PN_IOMAP_CONFIG_ERROR;
        }
        bd->status_byte = status_bit / 8u;
        bd->inputs = calloc(dev->entry_count > 0 ? (size_t)dev->entry_count : 1u, sizeof(*bd->inputs));
        if (bd->inputs == NULL) {
            snprintf(err, err_size, "device '%s': out of memory for %d mapped entries",
                     dev->reference, dev->entry_count);
            return PN_IOMAP_CONFIG_ERROR;
        }
        for (int ei = 0; ei < dev->entry_count; ei++) {
            const pn_iomap_entry_t *me = &dev->entries[ei];
            pn_xfer_t x;
            int rc = bind_entry(ln, net, dev, me, args, bn, &x, err, err_size);
            if (rc != 0)
                return rc;
            if (me->loc.direction == IEC_DIR_INPUT)
                bd->inputs[bd->input_count++] = x;
            else if (x.plc_ptr != NULL)
                bn->outputs[bn->output_count++] = x;
        }
    }
    return 0;
}

void pn_iomap_unbind(pn_bound_map_t *bound)
{
    for (int ni = 0; ni < PN_IOMAP_MAX_NETWORKS; ni++) {
        pn_bound_network_t *bn = &bound->networks[ni];
        for (int di = 0; di < bn->device_count; di++)
            free(bn->devices[di].inputs);
        free(bn->devices);
        free(bn->outputs);
    }
    memset(bound, 0, sizeof(*bound));
}

static int bind_networks(const pn_iomap_t *map, const cJSON *layout, plugin_runtime_args_t *args,
                         pn_bound_map_t *out, char *err, size_t err_size)
{
    for (int ni = 0; ni < map->network_count; ni++) {
        const pn_iomap_network_t *net = &map->networks[ni];
        const cJSON *ln = iec_io_layout_unit(layout, "networks", net->name);
        if (ln == NULL) {
            snprintf(err, err_size, "network '%s' is mapped but not started in opennet", net->name);
            return -1;
        }
        const int idx = iec_io_layout_index(ln);
        if (idx < 0) {
            snprintf(err, err_size, "network '%s': invalid index in layout", net->name);
            return PN_IOMAP_CONFIG_ERROR;
        }
        if (idx >= PN_IOMAP_MAX_NETWORKS) {
            snprintf(err, err_size,
                     "network '%s' is opennet's network %d; the plugin exchanges data with the "
                     "first %d networks of the bus configuration only",
                     net->name, idx, PN_IOMAP_MAX_NETWORKS);
            return PN_IOMAP_CONFIG_ERROR;
        }
        if (!cJSON_IsTrue(cJSON_GetObjectItemCaseSensitive(ln, "ready"))) {
            snprintf(err, err_size, "network '%s' is not ready yet", net->name);
            return -1;
        }
        pn_bound_network_t *bn = &out->networks[idx];
        if (bn->active) {
            snprintf(err, err_size, "network '%s': layout index %d is bound twice", net->name, idx);
            return PN_IOMAP_CONFIG_ERROR;
        }
        int rc = bind_network(ln, net, args, bn, err, err_size);
        if (rc != 0)
            return rc;
    }
    return 0;
}

int pn_iomap_bind(const pn_iomap_t *map, const cJSON *layout, plugin_runtime_args_t *args,
                  pn_bound_map_t *out, char *err, size_t err_size)
{
    pn_iomap_unbind(out);
    int rc = bind_networks(map, layout, args, out, err, err_size);
    if (rc != 0)
        pn_iomap_unbind(out);
    return rc;
}

/* --- per-frame copies ----------------------------------------------------------------------- */

/* PROFINET IO data is big-endian; a bit is numbered from the least significant of its octet. */
static uint64_t read_value(const uint8_t *payload, const pn_xfer_t *x)
{
    if (x->size == IEC_SIZE_BIT)
        return iec_io_read_field(payload, x->bit_offset, 1);
    const uint8_t *p = payload + x->bit_offset / 8u;
    uint64_t v = 0;
    for (int i = 0; i < iec_io_size_bits(x->size) / 8; i++)
        v = (v << 8) | p[i];
    return v;
}

static void write_value(uint8_t *payload, const pn_xfer_t *x, uint64_t v)
{
    if (x->size == IEC_SIZE_BIT) {
        iec_io_write_field(payload, x->bit_offset, 1, v);
        return;
    }
    uint8_t *p = payload + x->bit_offset / 8u;
    int bytes = iec_io_size_bits(x->size) / 8;
    for (int i = 0; i < bytes; i++)
        p[i] = (uint8_t)(v >> (8 * (bytes - 1 - i)));
}

void pn_iomap_publish_inputs(const pn_bound_device_t *dev, const uint8_t *payload,
                             plugin_runtime_args_t *args)
{
    const pn_safe_state_t safe = dev->source->safe_state;
    for (int i = 0; i < dev->input_count; i++) {
        const pn_xfer_t *x = &dev->inputs[i];
        if (!x->has_iops || (payload[x->iops_byte] & PN_IOPS_GOOD) != 0)
            iec_io_journal_input(args, x->size, x->index, x->bit, read_value(payload, x));
        else if (safe != PN_SAFE_FREEZE)
            iec_io_journal_input(args, x->size, x->index, x->bit,
                                 safe == PN_SAFE_VALUE ? x->safe_value : 0);
    }
}

void pn_iomap_apply_safe_state(const pn_iomap_device_t *dev, plugin_runtime_args_t *args)
{
    if (dev->safe_state == PN_SAFE_FREEZE)
        return;
    for (int i = 0; i < dev->entry_count; i++) {
        const pn_iomap_entry_t *e = &dev->entries[i];
        if (e->loc.direction != IEC_DIR_INPUT ||
            (uint32_t)e->loc.byte_index >= iec_io_table_reach(&e->loc, args))
            continue;
        uint64_t v = dev->safe_state == PN_SAFE_VALUE ? e->safe_value : 0;
        iec_io_journal_input(args, e->loc.size, e->loc.byte_index,
                             e->loc.size == IEC_SIZE_BIT ? e->loc.bit_index : 0, v);
    }
}

void pn_iomap_collect_outputs(const pn_bound_network_t *net, uint8_t *payload, size_t len)
{
    memset(payload, 0, len);
    if (len < net->output_bytes)
        return;
    for (int i = 0; i < net->output_count; i++) {
        const pn_xfer_t *x = &net->outputs[i];
        write_value(payload, x, iec_io_load_output(x->size, x->plc_ptr));
    }
}
