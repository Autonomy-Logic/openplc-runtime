// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file profinet_iomap.h
 * @brief Binds PROFINET submodule data to PLC located variables.
 *
 * The mapping file (profinet_iomapping.json) names each I/O point by (network, device reference,
 * slot, subslot, direction) and an offset inside that submodule's data, and gives its IEC
 * location. opennet's "layout" reply says where the submodule's data sits in the exchanged
 * regions. Joining the two yields the transfer lists the relay thread runs every frame.
 */

#ifndef PROFINET_IOMAP_H
#define PROFINET_IOMAP_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "cJSON.h"
#include "daemon_link/daemon_link.h"
#include "daemon_link/iec_io.h"
#include "plugin_types.h"

#define PN_IOMAP_MAX_NETWORKS DLINK_MAX_UNITS
#define PN_IOMAP_NAME_LEN 64

/* pn_iomap_bind result: the mapping cannot bind to this layout, so retrying cannot help. */
#define PN_IOMAP_CONFIG_ERROR (-2)

/** DataState bit of an IOPS octet: the submodule's data is good. */
#define PN_IOPS_GOOD 0x80

/** What a device's inputs do while the device is not exchanging valid data. */
typedef enum { PN_SAFE_ZERO, PN_SAFE_FREEZE, PN_SAFE_VALUE } pn_safe_state_t;

/** Whether a lost device degrades the plugin's reported state. */
typedef enum { PN_LOSS_DEGRADE, PN_LOSS_IGNORE } pn_on_loss_t;

/** One mapping file entry. */
typedef struct {
    uint16_t slot;
    uint16_t subslot;
    uint32_t byte; /* offset inside the submodule's data */
    uint8_t bit;
    char iec_location[16];
    iec_location_t loc;
    uint64_t safe_value;
} pn_iomap_entry_t;

typedef struct {
    char reference[PN_IOMAP_NAME_LEN];
    int ordinal; /* position among all the devices of the file */
    pn_safe_state_t safe_state;
    pn_on_loss_t on_loss;
    pn_iomap_entry_t *entries; /* heap */
    int entry_count;
} pn_iomap_device_t;

typedef struct {
    char name[PN_IOMAP_NAME_LEN];
    pn_iomap_device_t *devices; /* heap */
    int device_count;
} pn_iomap_network_t;

typedef struct {
    pn_iomap_network_t networks[PN_IOMAP_MAX_NETWORKS];
    int network_count;
    int device_total;
} pn_iomap_t;

/** One resolved copy between a frame payload and a PLC variable. */
typedef struct {
    uint32_t bit_offset; /* in the direction's region */
    iec_size_t size;
    void *plc_ptr; /* outputs: variable read under image_lock */
    int index;     /* inputs: element of the %I table */
    int bit;
    bool has_iops;       /* inputs: the layout gives the submodule's provider status */
    uint32_t iops_byte;  /* inputs: its octet in the input region */
    uint64_t safe_value; /* inputs: the entry's safe_value */
} pn_xfer_t;

typedef struct {
    const pn_iomap_device_t *source; /* the mapping must outlive the bound map */
    uint32_t status_byte; /* device_status octet in the input region */
    pn_xfer_t *inputs;    /* heap */
    int input_count;
} pn_bound_device_t;

typedef struct {
    bool active;
    char name[PN_IOMAP_NAME_LEN];
    uint32_t input_bytes;
    uint32_t output_bytes;
    pn_bound_device_t *devices; /* heap */
    int device_count;
    pn_xfer_t *outputs; /* heap */
    int output_count;
} pn_bound_network_t;

/** Networks by opennet's index. */
typedef struct {
    pn_bound_network_t networks[PN_IOMAP_MAX_NETWORKS];
} pn_bound_map_t;

/**
 * Load and validate the mapping file into @p map, which must be zeroed or previously loaded
 * (its old content is freed). Returns 0, or -1 with @p err naming the failing field.
 */
int pn_iomap_load(const char *path, pn_iomap_t *map, char *err, size_t err_size);

/** Free a loaded mapping and zero it. */
void pn_iomap_free(pn_iomap_t *map);

/**
 * Join the mapping with opennet's layout into @p out, which must be zeroed or previously bound
 * (its old lists are freed). Returns 0, -1 when a mapped network is missing or not ready yet, or
 * PN_IOMAP_CONFIG_ERROR when the mapping cannot bind to this layout. On failure @p out holds
 * nothing to free.
 */
int pn_iomap_bind(const pn_iomap_t *map, const cJSON *layout, plugin_runtime_args_t *args,
                  pn_bound_map_t *out, char *err, size_t err_size);

/** Free the transfer lists of a bound map and zero it. */
void pn_iomap_unbind(pn_bound_map_t *bound);

/**
 * Publish one device's inputs from an input frame into the %I image (lock-free). An input whose
 * submodule reports a bad provider status takes the device's safe state instead of its data.
 */
void pn_iomap_publish_inputs(const pn_bound_device_t *dev, const uint8_t *payload,
                             plugin_runtime_args_t *args);

/**
 * Drive one device's mapped inputs to its safe state (lock-free); a no-op for PN_SAFE_FREEZE.
 * Works without a layout, so it also applies while opennet is unreachable.
 */
void pn_iomap_apply_safe_state(const pn_iomap_device_t *dev, plugin_runtime_args_t *args);

/** Fill @p payload (zeroed first) from the %Q image. Call between image_lock/unlock. */
void pn_iomap_collect_outputs(const pn_bound_network_t *net, uint8_t *payload, size_t len);

#endif /* PROFINET_IOMAP_H */
