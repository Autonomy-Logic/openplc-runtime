// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file dlink_relay.h
 * @brief Relay thread shared by the fieldbus client plugins.
 *
 * The relay keeps the link to the daemon up: session file, connection, the plugin's own setup
 * (configure, start, bind), the data sessions and the frame buffers. For each input frame it
 * calls the plugin to publish the inputs, collects the outputs under the image lock and answers
 * with an output frame. A lost link is brought up again; a configuration error stops the PLC.
 */

#ifndef DLINK_RELAY_H
#define DLINK_RELAY_H

#include <pthread.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "daemon_link.h"
#include "plugin_logger.h"
#include "plugin_types.h"

/** setup result: the configuration cannot run on this bus, so retrying cannot help. */
#define DLINK_RELAY_CONFIG_ERROR (-3)

#define DLINK_RELAY_NAME_LEN 64

/** One data session the plugin bound, by the daemon's unit index. */
typedef struct {
    bool active;
    char name[DLINK_RELAY_NAME_LEN];
    uint32_t input_bytes;
    uint32_t output_bytes;
} dlink_relay_unit_t;

typedef struct dlink_relay dlink_relay_t;

/** What a plugin gives the relay. Every function runs on the relay thread unless noted. */
typedef struct {
    const char *bus;         /* fieldbus name used in log lines */
    const char *daemon;      /* daemon name used in log lines */
    const char *unit_word;   /* what a unit is called: "network", "master" */
    const char *thread_name; /* at most 15 characters */
    const char *inputs_note; /* what the inputs do while the link is down, for the log */
    bool exact_input_len;    /* drop input frames whose length is not the unit's input_bytes */

    /** Initialize a link with the daemon's profile. */
    void (*init_link)(dlink_t *link);
    /** Connect the control socket; also called from the thread that stops the relay. */
    int (*connect)(dlink_t *link, const dlink_session_t *session, char *err, size_t err_size);
    /**
     * Configure and start the bus and bind the layout; fill relay->units and relay->priority.
     * Returns 0, -1 to retry later, or DLINK_RELAY_CONFIG_ERROR.
     */
    int (*setup)(dlink_relay_t *relay, const dlink_session_t *session, char *err, size_t err_size);
    /** Optional: the data sessions are open and the relay is about to exchange frames. */
    void (*linked)(dlink_relay_t *relay);
    /**
     * Close the data sessions and, when asked, stop the bus. Returns 0, or -1 when the daemon
     * did not answer. Also called from the thread that stops the relay.
     */
    int (*teardown)(dlink_t *link, bool stop_bus);
    /** Optional: the link is not available; the plugin drives its inputs to their safe state. */
    void (*unlinked)(dlink_relay_t *relay);
    /** Publish one input frame of an active unit. */
    void (*inputs)(dlink_relay_t *relay, const dlink_frame_t *frame);
    /** Fill the output payload of @p unit; called between image_lock and image_unlock. */
    void (*outputs)(dlink_relay_t *relay, int unit, uint8_t *payload, size_t len);
} dlink_relay_ops_t;

struct dlink_relay {
    const dlink_relay_ops_t *ops;
    plugin_logger_t *logger;
    plugin_runtime_args_t *args;
    char session_file[256];

    dlink_t link; /* relay thread; the stopping thread once the relay has been joined */
    dlink_relay_unit_t units[DLINK_MAX_UNITS];
    int priority;
    uint8_t *rx_frame;
    size_t rx_frame_size;
    uint8_t *out_payload;

    pthread_t thread;
    bool started;
    atomic_bool running;
    atomic_bool linked;
    atomic_uint send_failures; /* output frames the data socket refused */

    pthread_mutex_t lock;
    char down_reason[200]; /* why the link is down, "" while it is up; under lock */
};

/** Static initializer; dlink_relay_init fills the rest. */
#define DLINK_RELAY_INITIALIZER { .lock = PTHREAD_MUTEX_INITIALIZER }

/**
 * @brief Prepare a relay declared with DLINK_RELAY_INITIALIZER.
 * @param session_file default session file path
 * @param session_env environment variable that overrides it, or NULL
 */
void dlink_relay_init(dlink_relay_t *relay, const dlink_relay_ops_t *ops, plugin_logger_t *logger,
                      plugin_runtime_args_t *args, const char *session_file,
                      const char *session_env);

/** Start the relay thread. Returns 0, or -1 with the reason logged. */
int dlink_relay_start(dlink_relay_t *relay);

/** Stop and join the relay thread, close the data sessions and stop the bus. */
void dlink_relay_stop(dlink_relay_t *relay);

/** False once the relay was asked to stop; plugin setup loops poll it. */
bool dlink_relay_running(const dlink_relay_t *relay);

bool dlink_relay_linked(const dlink_relay_t *relay);

/** Copy why the link is down ("" while it is up); callable from any thread. */
void dlink_relay_down_reason(dlink_relay_t *relay, char *out, size_t out_size);

/** Sleep @p ms in slices, returning early once the relay was asked to stop. */
void dlink_relay_sleep(const dlink_relay_t *relay, int ms);

#endif /* DLINK_RELAY_H */
