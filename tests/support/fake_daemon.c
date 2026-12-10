// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file fake_daemon.c
 * @brief In-process fake of a fieldbus daemon for the client plugin tests.
 */

#include "fake_daemon.h"

#include <poll.h>
#include <pthread.h>
#include <stdio.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

#define FRAME_HEADER 24

atomic_bool fake_daemon_feeding;
atomic_int fake_daemon_feed_unit;
atomic_int fake_daemon_feed_interval_us;
atomic_int fake_daemon_junk_per_frame;
atomic_int fake_daemon_frame_flags;
atomic_int fake_daemon_frame_count;
atomic_ullong fake_daemon_feed_session;
atomic_int fake_daemon_outputs_seen;
atomic_int fake_daemon_open_units;
atomic_bool fake_daemon_drop_clients;
atomic_bool fake_daemon_mute;

static fake_daemon_config_t cfg;
static char ctl_path[108], data_path[108];
static int listen_fd = -1;
static int data_fd = -1;
static struct sockaddr_un client_addr;
static atomic_bool serving, alive, have_client;
static pthread_t ctl_thread, feed_thread;

static pthread_mutex_t frame_lock = PTHREAD_MUTEX_INITIALIZER;
static uint8_t inputs[FAKE_DAEMON_MAX_PAYLOAD];
static size_t inputs_len;
static uint8_t last_output[FAKE_DAEMON_MAX_PAYLOAD];
static int last_output_len;
static uint8_t last_output_flags;

static void send_line(int fd, const char *text)
{
    send(fd, text, strlen(text), MSG_NOSIGNAL);
    send(fd, "\n", 1, MSG_NOSIGNAL);
}

static bool has_command(const char *line, const char *command)
{
    char quoted[64];
    snprintf(quoted, sizeof(quoted), "\"%s\"", command);
    return strstr(line, quoted) != NULL;
}

static void reply_open(int fd, const char *line)
{
    const char *ep = strstr(line, "unix:");
    if (ep == NULL) {
        send_line(fd, "{\"error\":\"no endpoint\"}");
        return;
    }
    memset(&client_addr, 0, sizeof(client_addr));
    client_addr.sun_family = AF_UNIX;
    size_t i = 0;
    for (ep += 5; *ep && *ep != '"' && i < sizeof(client_addr.sun_path) - 1; ep++)
        client_addr.sun_path[i++] = *ep;
    atomic_store(&have_client, true);
    atomic_store(&fake_daemon_feeding, true);

    char text[1024];
    int n = snprintf(text, sizeof(text), "{\"status\":\"success\",\"%s\":[", cfg.units_key);
    int listed = atomic_load(&fake_daemon_open_units);
    if (listed < 0)
        listed = cfg.units;
    for (int u = 0; u < listed && n < (int)sizeof(text); u++)
        n += snprintf(text + n, sizeof(text) - (size_t)n,
                      "%s{\"index\":%d,\"endpoint\":\"unix:%s\",\"session\":\"%016llx\"}",
                      u ? "," : "", u, data_path, (unsigned long long)cfg.session);
    if (n < (int)sizeof(text))
        snprintf(text + n, sizeof(text) - (size_t)n, "]}");
    send_line(fd, text);
}

static void handle(int fd, const char *line)
{
    if (atomic_load(&fake_daemon_mute))
        return;
    if (has_command(line, cfg.open_command)) {
        reply_open(fd, line);
        return;
    }
    if (has_command(line, cfg.close_command)) {
        atomic_store(&fake_daemon_feeding, false);
        send_line(fd, "{\"status\":\"success\"}");
        return;
    }
    char buf[2048];
    const char *text = cfg.reply ? cfg.reply(line, buf, sizeof(buf)) : NULL;
    send_line(fd, text ? text : "{\"error\":\"unknown\"}");
}

#define MAX_CLIENTS 8

typedef struct {
    int fd;
    char buf[4096];
    size_t used;
} client_t;

/* Read what one client sent and answer each complete line; false when it closed. */
static bool serve_client(client_t *c)
{
    ssize_t n = recv(c->fd, c->buf + c->used, sizeof(c->buf) - 1 - c->used, 0);
    if (n <= 0)
        return false;
    c->used += (size_t)n;
    c->buf[c->used] = '\0';
    char *nl;
    while ((nl = strchr(c->buf, '\n')) != NULL) {
        *nl = '\0';
        handle(c->fd, c->buf);
        c->used -= (size_t)(nl + 1 - c->buf);
        memmove(c->buf, nl + 1, c->used + 1);
    }
    return true;
}

static void *serve_control(void *arg)
{
    (void)arg;
    static client_t clients[MAX_CLIENTS];
    int count = 0;
    while (atomic_load(&serving)) {
        struct pollfd p[MAX_CLIENTS + 1];
        p[0] = (struct pollfd){ .fd = listen_fd, .events = count < MAX_CLIENTS ? POLLIN : 0 };
        for (int i = 0; i < count; i++)
            p[i + 1] = (struct pollfd){ .fd = clients[i].fd, .events = POLLIN };
        if (atomic_exchange(&fake_daemon_drop_clients, false)) {
            for (int i = 0; i < count; i++)
                close(clients[i].fd);
            count = 0;
            continue;
        }
        if (poll(p, (nfds_t)count + 1, 50) <= 0)
            continue;
        for (int i = count - 1; i >= 0; i--) {
            if (p[i + 1].revents == 0 || serve_client(&clients[i]))
                continue;
            close(clients[i].fd);
            clients[i] = clients[--count];
        }
        if (p[0].revents & POLLIN) {
            int fd = accept(listen_fd, NULL, NULL);
            if (fd >= 0) {
                clients[count].fd = fd;
                clients[count].used = 0;
                count++;
            }
        }
    }
    for (int i = 0; i < count; i++)
        close(clients[i].fd);
    return NULL;
}

static void put_le(uint8_t *p, uint64_t v, int n)
{
    for (int i = 0; i < n; i++)
        p[i] = (uint8_t)(v >> (8 * i));
}

static void take_outputs(void)
{
    uint8_t f[FRAME_HEADER + FAKE_DAEMON_MAX_PAYLOAD];
    ssize_t n;
    while ((n = recv(data_fd, f, sizeof(f), MSG_DONTWAIT)) >= FRAME_HEADER) {
        pthread_mutex_lock(&frame_lock);
        last_output_len = (int)n - FRAME_HEADER;
        last_output_flags = f[7];
        memcpy(last_output, f + FRAME_HEADER, (size_t)last_output_len);
        pthread_mutex_unlock(&frame_lock);
        atomic_fetch_add(&fake_daemon_outputs_seen, 1);
    }
}

static void *feed_inputs(void *arg)
{
    (void)arg;
    uint32_t seq = 0;
    while (atomic_load(&alive)) {
        take_outputs();
        if (atomic_load(&fake_daemon_feeding) && atomic_load(&have_client)) {
            uint8_t f[FRAME_HEADER + FAKE_DAEMON_MAX_PAYLOAD];
            pthread_mutex_lock(&frame_lock);
            size_t len = inputs_len;
            memcpy(f + FRAME_HEADER, inputs, len);
            pthread_mutex_unlock(&frame_lock);
            memcpy(f, cfg.magic, 4);
            f[4] = 1;
            f[5] = 2;
            f[6] = (uint8_t)atomic_load(&fake_daemon_feed_unit);
            f[7] = (uint8_t)atomic_load(&fake_daemon_frame_flags);
            put_le(f + 8, atomic_load(&fake_daemon_feed_session), 8);
            put_le(f + 16, ++seq, 4);
            put_le(f + 20, len, 2);
            put_le(f + 22, (uint64_t)atomic_load(&fake_daemon_frame_count), 2);
            sendto(data_fd, f, FRAME_HEADER + len, 0, (struct sockaddr *)&client_addr,
                   sizeof(client_addr));
            for (int j = atomic_load(&fake_daemon_junk_per_frame); j > 0; j--) {
                const uint8_t junk[4] = { 'J', 'U', 'N', 'K' };
                sendto(data_fd, junk, sizeof(junk), 0, (struct sockaddr *)&client_addr,
                       sizeof(client_addr));
            }
        }
        usleep((useconds_t)atomic_load(&fake_daemon_feed_interval_us));
    }
    return NULL;
}

static int bind_unix(int type, const char *path)
{
    struct sockaddr_un a;
    memset(&a, 0, sizeof(a));
    a.sun_family = AF_UNIX;
    snprintf(a.sun_path, sizeof(a.sun_path), "%s", path);
    unlink(path);
    int fd = socket(AF_UNIX, type, 0);
    if (fd < 0 || bind(fd, (struct sockaddr *)&a, sizeof(a)) != 0 ||
        (type == SOCK_STREAM && listen(fd, 4) != 0)) {
        if (fd >= 0)
            close(fd);
        return -1;
    }
    return fd;
}

int fake_daemon_open_control(void)
{
    listen_fd = bind_unix(SOCK_STREAM, ctl_path);
    if (listen_fd < 0)
        return -1;
    atomic_store(&serving, true);
    pthread_create(&ctl_thread, NULL, serve_control, NULL);
    return 0;
}

void fake_daemon_close_control(void)
{
    if (!atomic_exchange(&serving, false))
        return;
    pthread_join(ctl_thread, NULL);
    close(listen_fd);
    listen_fd = -1;
    unlink(ctl_path);
}

int fake_daemon_start(const fake_daemon_config_t *config, const char *control, const char *data)
{
    cfg = *config;
    snprintf(ctl_path, sizeof(ctl_path), "%s", control);
    snprintf(data_path, sizeof(data_path), "%s", data);

    atomic_store(&fake_daemon_feeding, false);
    atomic_store(&have_client, false);
    atomic_store(&fake_daemon_feed_unit, 0);
    atomic_store(&fake_daemon_feed_interval_us, 5000);
    atomic_store(&fake_daemon_junk_per_frame, 0);
    atomic_store(&fake_daemon_frame_flags, 0x01);
    atomic_store(&fake_daemon_frame_count, 1);
    atomic_store(&fake_daemon_feed_session, cfg.session);
    atomic_store(&fake_daemon_outputs_seen, 0);
    atomic_store(&fake_daemon_open_units, -1);
    atomic_store(&fake_daemon_drop_clients, false);
    atomic_store(&fake_daemon_mute, false);
    inputs[0] = 0x01;
    inputs_len = 1;
    last_output_len = -1;

    data_fd = bind_unix(SOCK_DGRAM, data_path);
    if (data_fd < 0 || fake_daemon_open_control() != 0)
        return -1;
    atomic_store(&alive, true);
    pthread_create(&feed_thread, NULL, feed_inputs, NULL);
    return 0;
}

void fake_daemon_stop(void)
{
    fake_daemon_close_control();
    if (atomic_exchange(&alive, false))
        pthread_join(feed_thread, NULL);
    if (data_fd >= 0)
        close(data_fd);
    data_fd = -1;
    unlink(data_path);
}

void fake_daemon_set_inputs(const uint8_t *payload, size_t len)
{
    if (len > FAKE_DAEMON_MAX_PAYLOAD)
        len = FAKE_DAEMON_MAX_PAYLOAD;
    pthread_mutex_lock(&frame_lock);
    memcpy(inputs, payload, len);
    inputs_len = len;
    pthread_mutex_unlock(&frame_lock);
}

int fake_daemon_last_output(uint8_t *payload, size_t size, uint8_t *flags)
{
    pthread_mutex_lock(&frame_lock);
    int len = last_output_len;
    if (len >= 0) {
        memcpy(payload, last_output, (size_t)len < size ? (size_t)len : size);
        *flags = last_output_flags;
    }
    pthread_mutex_unlock(&frame_lock);
    return len;
}
