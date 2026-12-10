// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file fake_daemon.h
 * @brief In-process fake of a fieldbus daemon: a control line server and an input frame feeder.
 *
 * One instance per test process. It serves the daemon link's protocol for EtherDOG or opennet,
 * depending on the configuration it is started with.
 */

#ifndef FAKE_DAEMON_H
#define FAKE_DAEMON_H

#include <stdatomic.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#define FAKE_DAEMON_MAX_PAYLOAD 256

/**
 * Reply to a control line other than the open and close data commands: the text to send, which
 * may be written to @p buf, or NULL for {"error":"unknown"}.
 */
typedef const char *(*fake_daemon_reply_t)(const char *line, char *buf, size_t buf_size);

typedef struct {
    const char *magic;         /* 4 bytes of the data frames */
    const char *open_command;  /* e.g. "open_data" */
    const char *close_command; /* e.g. "close_data" */
    const char *units_key;     /* array name in the open reply, e.g. "masters" */
    int units;                 /* sessions listed in the open reply, indexes 0..units-1 */
    uint64_t session;          /* session id of every unit */
    fake_daemon_reply_t reply;
} fake_daemon_config_t;

/* Knobs, reset by fake_daemon_start. */
extern atomic_bool fake_daemon_feeding;       /* input frames are being sent */
extern atomic_int fake_daemon_feed_unit;      /* unit index the input frames carry */
extern atomic_int fake_daemon_feed_interval_us;
extern atomic_int fake_daemon_junk_per_frame; /* malformed datagrams after each valid frame */
extern atomic_int fake_daemon_frame_flags;    /* flags of the input frames */
extern atomic_int fake_daemon_frame_count;    /* last header field of the input frames */
extern atomic_ullong fake_daemon_feed_session; /* session the input frames carry */
extern atomic_int fake_daemon_outputs_seen;   /* output frames received from the client */
extern atomic_int fake_daemon_open_units;     /* sessions listed in the open reply; -1: config */
extern atomic_bool fake_daemon_drop_clients;  /* set to close every control connection once */
extern atomic_bool fake_daemon_mute;          /* control lines get no reply */

/** Bind the control and data sockets and start serving. Returns 0, or -1 when a bind fails. */
int fake_daemon_start(const fake_daemon_config_t *config, const char *ctl_path,
                      const char *data_path);

/** Stop serving, close and unlink both sockets. */
void fake_daemon_stop(void);

/** Close and unlink the control socket: the daemon is not reachable. */
void fake_daemon_close_control(void);

/** Bind the control socket again. Returns 0, or -1 when the bind fails. */
int fake_daemon_open_control(void);

/** Set the payload of the input frames (at most FAKE_DAEMON_MAX_PAYLOAD bytes). */
void fake_daemon_set_inputs(const uint8_t *payload, size_t len);

/** Copy the payload of the last output frame received; returns its length, -1 when none. */
int fake_daemon_last_output(uint8_t *payload, size_t size, uint8_t *flags);

#endif /* FAKE_DAEMON_H */
