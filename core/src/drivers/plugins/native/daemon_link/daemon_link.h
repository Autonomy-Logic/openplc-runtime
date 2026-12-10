// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file daemon_link.h
 * @brief Client side of a fieldbus daemon: JSON control lines and cyclic data datagrams.
 *
 * EtherDOG and opennet share this protocol shape: a session file that locates the daemon, a
 * stream socket carrying one JSON object per line, and a datagram socket carrying frames with a
 * 24-byte little-endian header. A profile holds what differs between the two.
 */

#ifndef DAEMON_LINK_H
#define DAEMON_LINK_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <sys/socket.h>

/** Most data sessions one link holds (EtherDOG masters, opennet networks). */
#define DLINK_MAX_UNITS 4
#define DLINK_FRAME_HEADER 24
/**
 * Largest payload one data datagram carries: what fits a loopback UDP datagram (65507 bytes)
 * after the frame header, within the header's 16-bit length field.
 */
#define DLINK_MAX_PAYLOAD (65507u - DLINK_FRAME_HEADER)
/** Largest control reply accepted. */
#define DLINK_MAX_REPLY (64u * 1024u * 1024u)

/** dlink_read_session: the webserver disabled the daemon; the error text holds the reason. */
#define DLINK_DISABLED (-2)

/** Frame flag: the payload is valid. */
#define DLINK_FLAG_VALID 0x01

/** What differs between the daemons that speak this protocol. */
typedef struct {
    const char *daemon;        /* daemon name used in error texts */
    const char *feature;       /* fieldbus name used when the session file disables it */
    char magic[4];             /* data frame magic */
    const char *open_data;     /* spelling of the command that opens the data sessions */
    const char *units_key;     /* array of sessions in the open-data reply */
    const char *socket_prefix; /* file name prefix of the client's data socket */
} dlink_profile_t;

typedef struct {
    char control[160];   /* "unix:<path>" or "tcp:127.0.0.1:<port>" */
    char token[160];     /* optional */
    char busconfig[512]; /* bus configuration file, "" when there is none */
    bool udp;            /* data transport: loopback UDP instead of AF_UNIX */
} dlink_session_t;

typedef struct {
    const dlink_profile_t *profile;

    int ctl_fd;
    char *rbuf; /* grows with the longest reply line */
    size_t rcap;
    size_t rlen;

    int data_fd;
    char data_path[108];
    struct sockaddr_storage server[DLINK_MAX_UNITS];
    socklen_t server_len[DLINK_MAX_UNITS];
    uint64_t session[DLINK_MAX_UNITS];
    uint32_t tx_seq[DLINK_MAX_UNITS];
    bool open[DLINK_MAX_UNITS];
    uint8_t *tx_frame; /* output frame buffer, sized by dlink_reserve_outputs */
    size_t tx_payload_cap;
} dlink_t;

/** One accepted input frame; payload points into the receive buffer. */
typedef struct {
    int unit;
    uint8_t flags;
    uint32_t sequence;
    uint16_t count; /* last header field: its meaning belongs to the daemon */
    const uint8_t *payload;
    size_t len;
} dlink_frame_t;

/** Read the webserver's session file. Returns 0, DLINK_DISABLED or -1, with @p err filled. */
int dlink_read_session(const dlink_profile_t *profile, const char *path, dlink_session_t *out,
                       char *err, size_t err_size);

void dlink_init(dlink_t *link, const dlink_profile_t *profile);

/**
 * @brief Connect the control socket and send "hello" (with the token, if any).
 * @param hello_reply when not NULL, set to the accepted reply; the caller frees it
 */
int dlink_connect(dlink_t *link, const dlink_session_t *session, char **hello_reply, char *err,
                  size_t err_size);

/**
 * @brief Send one request line and read one reply line of any length (up to DLINK_MAX_REPLY).
 * @param response set to the reply, heap-allocated; the caller frees it
 * @return 0, or -1 on I/O failure, timeout or a reply over DLINK_MAX_REPLY; the control
 *         connection is then closed, because a late reply would answer the next request
 */
int dlink_call(dlink_t *link, const char *request, char **response, int timeout_ms);

/**
 * @brief Bind a local datagram socket and ask the daemon to open the data sessions.
 *
 * On success every unit listed in the reply has its endpoint and session stored.
 */
int dlink_open_data(dlink_t *link, const dlink_session_t *session, const char *local_dir,
                    char *err, size_t err_size);

/**
 * @brief Wait for one valid input frame.
 * @return 1 on a frame (@p out filled), 0 on timeout or a dropped frame, -1 when poll or recv fails.
 */
int dlink_recv_inputs(dlink_t *link, uint8_t *buf, size_t buf_size, int timeout_ms,
                      dlink_frame_t *out);

/**
 * @brief Size the output frame buffer for payloads up to @p max_payload bytes.
 * @return 0, or -1 when @p max_payload exceeds DLINK_MAX_PAYLOAD or memory runs out
 */
int dlink_reserve_outputs(dlink_t *link, size_t max_payload);

/**
 * Send one output frame to @p unit. @p valid false asks the daemon for the safe state.
 * @p len must not exceed the size given to dlink_reserve_outputs.
 */
int dlink_send_outputs(dlink_t *link, int unit, const uint8_t *payload, size_t len, bool valid);

/** Close the data socket (and unlink its path) and the control connection; frees buffers. */
void dlink_close(dlink_t *link);

/**
 * @brief Forward one raw command line to the daemon over a short connection of its own.
 * @return 0 with the reply in @p response, or -1 with an {"error": ...} object there
 */
int dlink_forward_command(const dlink_profile_t *profile, const char *session_file,
                          const char *command_json, char *response, size_t response_size);

/** Relay priority when the bus configuration gives none; the daemons' own default. */
#define DLINK_DEFAULT_RELAY_PRIORITY 90
/** Highest relay priority: below the runtime's dispatcher (98) and watchdog (99). */
#define DLINK_MAX_RELAY_PRIORITY 97

/** @p priority within 1..DLINK_MAX_RELAY_PRIORITY, or the default when it is below 1. */
int dlink_relay_priority(int priority);

/** Move the calling thread to SCHED_FIFO at @p priority; returns 0 or an errno value. */
int dlink_thread_realtime(int priority);

/** Move the calling thread back to SCHED_OTHER; returns 0 or an errno value. */
int dlink_thread_normal(void);

/** Milliseconds of the monotonic clock. */
uint64_t dlink_now_ms(void);

void dlink_sleep_ms(int ms);

#endif /* DAEMON_LINK_H */
