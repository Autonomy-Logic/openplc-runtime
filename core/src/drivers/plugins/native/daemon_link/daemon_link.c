// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file daemon_link.c
 * @brief Fieldbus daemon protocol client (control lines and data frames).
 */

#include "daemon_link.h"

#include "cJSON.h"

#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <netinet/in.h>
#include <poll.h>
#include <pthread.h>
#include <sched.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

/* A peer that closed must fail the call, not raise SIGPIPE in plc_main. */
#ifndef MSG_NOSIGNAL
#define MSG_NOSIGNAL 0
#endif

#define KIND_OUTPUTS 1
#define KIND_INPUTS 2
#define PROTOCOL_VERSION 1

/* --- little-endian field helpers ------------------------------------------------------- */

static void put_le(uint8_t *p, uint64_t v, int n)
{
    for (int i = 0; i < n; i++)
        p[i] = (uint8_t)(v >> (8 * i));
}

static uint64_t get_le(const uint8_t *p, int n)
{
    uint64_t v = 0;
    for (int i = n - 1; i >= 0; i--)
        v = (v << 8) | p[i];
    return v;
}

/* --- session file ---------------------------------------------------------------------- */

/* Copy an optional string field of the session file; one that does not fit is an error. */
static int copy_field(const cJSON *item, const char *name, char *out, size_t out_size,
                      const dlink_profile_t *profile, const char *path, char *err, size_t err_size)
{
    if (!cJSON_IsString(item))
        return 0;
    if (strlen(item->valuestring) >= out_size) {
        snprintf(err, err_size, "%s session file %s: '%s' is longer than %zu characters",
                 profile->daemon, path, name, out_size - 1);
        return -1;
    }
    snprintf(out, out_size, "%s", item->valuestring);
    return 0;
}

int dlink_read_session(const dlink_profile_t *profile, const char *path, dlink_session_t *out,
                       char *err, size_t err_size)
{
    memset(out, 0, sizeof(*out));
    FILE *fp = fopen(path, "r");
    if (fp == NULL) {
        snprintf(err, err_size, "cannot open %s session file %s: %s", profile->daemon, path,
                 strerror(errno));
        return -1;
    }
    char text[4096];
    size_t n = fread(text, 1, sizeof(text), fp);
    int read_failed = ferror(fp);
    fclose(fp);
    if (read_failed || n == sizeof(text)) {
        snprintf(err, err_size, "%s session file %s is unreadable or larger than %zu bytes",
                 profile->daemon, path, sizeof(text) - 1);
        return -1;
    }
    text[n] = '\0';

    cJSON *root = cJSON_Parse(text);
    const cJSON *disabled = root ? cJSON_GetObjectItemCaseSensitive(root, "disabled") : NULL;
    if (cJSON_IsString(disabled)) {
        snprintf(err, err_size, "%s is disabled: %s", profile->feature, disabled->valuestring);
        cJSON_Delete(root);
        return DLINK_DISABLED;
    }
    const cJSON *control = root ? cJSON_GetObjectItemCaseSensitive(root, "control") : NULL;
    if (!cJSON_IsString(control)) {
        snprintf(err, err_size, "%s session file %s has no 'control' endpoint", profile->daemon,
                 path);
        cJSON_Delete(root);
        return -1;
    }
    const cJSON *data = cJSON_GetObjectItemCaseSensitive(root, "data");
    out->udp = cJSON_IsString(data) && strcmp(data->valuestring, "udp") == 0;
    int rc = copy_field(control, "control", out->control, sizeof(out->control), profile, path, err,
                        err_size);
    if (rc == 0)
        rc = copy_field(cJSON_GetObjectItemCaseSensitive(root, "token"), "token", out->token,
                        sizeof(out->token), profile, path, err, err_size);
    if (rc == 0)
        rc = copy_field(cJSON_GetObjectItemCaseSensitive(root, "busconfig"), "busconfig",
                        out->busconfig, sizeof(out->busconfig), profile, path, err, err_size);
    cJSON_Delete(root);
    return rc;
}

/* --- control connection ---------------------------------------------------------------- */

void dlink_init(dlink_t *link, const dlink_profile_t *profile)
{
    memset(link, 0, sizeof(*link));
    link->profile = profile;
    link->ctl_fd = -1;
    link->data_fd = -1;
}

static int connect_spec(const char *daemon, const char *spec, char *err, size_t err_size)
{
    if (strncmp(spec, "unix:", 5) == 0) {
        struct sockaddr_un addr;
        memset(&addr, 0, sizeof(addr));
        addr.sun_family = AF_UNIX;
        if (strlen(spec + 5) >= sizeof(addr.sun_path)) {
            snprintf(err, err_size, "control socket path too long");
            return -1;
        }
        snprintf(addr.sun_path, sizeof(addr.sun_path), "%s", spec + 5);
        int fd = socket(AF_UNIX, SOCK_STREAM, 0);
        if (fd >= 0 && connect(fd, (struct sockaddr *)&addr, sizeof(addr)) == 0)
            return fd;
        snprintf(err, err_size, "cannot reach %s at %s: %s", daemon, spec, strerror(errno));
        if (fd >= 0)
            close(fd);
        return -1;
    }
    if (strncmp(spec, "tcp:", 4) == 0) {
        char host[64];
        const char *rest = spec + 4;
        const char *colon = strrchr(rest, ':');
        if (colon == NULL || (size_t)(colon - rest) >= sizeof(host)) {
            snprintf(err, err_size, "invalid control endpoint %s", spec);
            return -1;
        }
        memcpy(host, rest, (size_t)(colon - rest));
        host[colon - rest] = '\0';
        struct sockaddr_in addr;
        memset(&addr, 0, sizeof(addr));
        addr.sin_family = AF_INET;
        addr.sin_port = htons((uint16_t)atoi(colon + 1));
        if (inet_pton(AF_INET, host, &addr.sin_addr) != 1) {
            snprintf(err, err_size, "invalid control endpoint %s", spec);
            return -1;
        }
        int fd = socket(AF_INET, SOCK_STREAM, 0);
        if (fd >= 0 && connect(fd, (struct sockaddr *)&addr, sizeof(addr)) == 0)
            return fd;
        snprintf(err, err_size, "cannot reach %s at %s: %s", daemon, spec, strerror(errno));
        if (fd >= 0)
            close(fd);
        return -1;
    }
    snprintf(err, err_size, "unsupported control endpoint %s", spec);
    return -1;
}

/* A request line with at most one string parameter; NULL when memory runs out. Caller frees. */
static char *request_line(const char *command, const char *param, const char *value)
{
    cJSON *req = cJSON_CreateObject();
    cJSON *params = req != NULL && param != NULL ? cJSON_AddObjectToObject(req, "params") : NULL;
    char *line = NULL;
    if (req != NULL && cJSON_AddStringToObject(req, "command", command) != NULL &&
        (param == NULL || (params != NULL && cJSON_AddStringToObject(params, param, value) != NULL)))
        line = cJSON_PrintUnformatted(req);
    cJSON_Delete(req);
    return line;
}

static int exchange(dlink_t *link, const char *request, char **response, int timeout_ms)
{
    size_t len = strlen(request);
    const char *p = request;
    size_t left = len;
    while (left > 0) {
        ssize_t n = send(link->ctl_fd, p, left, MSG_NOSIGNAL);
        if (n < 0) {
            if (errno == EINTR)
                continue;
            return -1;
        }
        p += n;
        left -= (size_t)n;
    }
    if (send(link->ctl_fd, "\n", 1, MSG_NOSIGNAL) != 1)
        return -1;

    for (;;) {
        char *nl = link->rlen > 0 ? memchr(link->rbuf, '\n', link->rlen) : NULL;
        if (nl != NULL) {
            size_t line = (size_t)(nl - link->rbuf);
            char *out = malloc(line + 1);
            if (out == NULL)
                return -1;
            memcpy(out, link->rbuf, line);
            out[line] = '\0';
            memmove(link->rbuf, nl + 1, link->rlen - line - 1);
            link->rlen -= line + 1;
            *response = out;
            return 0;
        }
        if (link->rlen == link->rcap) {
            if (link->rcap >= DLINK_MAX_REPLY)
                return -1;
            size_t cap = link->rcap ? link->rcap * 2 : 64 * 1024;
            char *grown = realloc(link->rbuf, cap);
            if (grown == NULL)
                return -1;
            link->rbuf = grown;
            link->rcap = cap;
        }
        struct pollfd pfd = { .fd = link->ctl_fd, .events = POLLIN };
        int rc = poll(&pfd, 1, timeout_ms);
        if (rc <= 0)
            return -1;
        ssize_t n = recv(link->ctl_fd, link->rbuf + link->rlen, link->rcap - link->rlen, 0);
        if (n <= 0)
            return -1;
        link->rlen += (size_t)n;
    }
}

int dlink_call(dlink_t *link, const char *request, char **response, int timeout_ms)
{
    *response = NULL;
    if (link->ctl_fd < 0)
        return -1;
    if (exchange(link, request, response, timeout_ms) == 0)
        return 0;
    close(link->ctl_fd);
    link->ctl_fd = -1;
    link->rlen = 0;
    return -1;
}

int dlink_connect(dlink_t *link, const dlink_session_t *session, char **hello_reply, char *err,
                  size_t err_size)
{
    if (hello_reply != NULL)
        *hello_reply = NULL;
    dlink_close(link);
    link->ctl_fd = connect_spec(link->profile->daemon, session->control, err, err_size);
    if (link->ctl_fd < 0)
        return -1;

    char *line = request_line("hello", session->token[0] != '\0' ? "token" : NULL, session->token);
    if (line == NULL) {
        snprintf(err, err_size, "out of memory");
        return -1;
    }

    char *resp = NULL;
    int rc = dlink_call(link, line, &resp, 5000);
    free(line);
    if (rc != 0 || strstr(resp, "\"error\"") != NULL) {
        snprintf(err, err_size, "%s refused the connection: %.300s", link->profile->daemon,
                 rc ? "no reply" : resp);
        free(resp);
        dlink_close(link);
        return -1;
    }
    if (hello_reply != NULL)
        *hello_reply = resp;
    else
        free(resp);
    return 0;
}

/* --- data session ---------------------------------------------------------------------- */

static int parse_server(const char *spec, struct sockaddr_storage *out, socklen_t *len)
{
    memset(out, 0, sizeof(*out));
    if (strncmp(spec, "unix:", 5) == 0) {
        struct sockaddr_un *un = (struct sockaddr_un *)out;
        if (strlen(spec + 5) >= sizeof(un->sun_path))
            return -1;
        un->sun_family = AF_UNIX;
        snprintf(un->sun_path, sizeof(un->sun_path), "%s", spec + 5);
        *len = sizeof(*un);
        return 0;
    }
    if (strncmp(spec, "udp:", 4) == 0) {
        char host[64];
        const char *rest = spec + 4;
        const char *colon = strrchr(rest, ':');
        if (colon == NULL || (size_t)(colon - rest) >= sizeof(host))
            return -1;
        memcpy(host, rest, (size_t)(colon - rest));
        host[colon - rest] = '\0';
        struct sockaddr_in *in = (struct sockaddr_in *)out;
        in->sin_family = AF_INET;
        in->sin_port = htons((uint16_t)atoi(colon + 1));
        if (inet_pton(AF_INET, host, &in->sin_addr) != 1)
            return -1;
        *len = sizeof(*in);
        return 0;
    }
    return -1;
}

int dlink_open_data(dlink_t *link, const dlink_session_t *session, const char *local_dir,
                  char *err, size_t err_size)
{
    char endpoint[160];
    if (link->data_fd >= 0) {
        close(link->data_fd);
        link->data_fd = -1;
    }
    if (link->data_path[0] != '\0') {
        unlink(link->data_path);
        link->data_path[0] = '\0';
    }

    if (session->udp) {
        link->data_fd = socket(AF_INET, SOCK_DGRAM, 0);
        struct sockaddr_in local;
        memset(&local, 0, sizeof(local));
        local.sin_family = AF_INET;
        local.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
        socklen_t len = sizeof(local);
        if (link->data_fd < 0 || bind(link->data_fd, (struct sockaddr *)&local, sizeof(local)) != 0 ||
            getsockname(link->data_fd, (struct sockaddr *)&local, &len) != 0) {
            snprintf(err, err_size, "cannot bind data socket: %s", strerror(errno));
            return -1;
        }
        snprintf(endpoint, sizeof(endpoint), "udp:127.0.0.1:%u", (unsigned)ntohs(local.sin_port));
    } else {
        struct sockaddr_un local;
        memset(&local, 0, sizeof(local));
        local.sun_family = AF_UNIX;
        int n = snprintf(local.sun_path, sizeof(local.sun_path), "%s/%s-%ld.sock", local_dir,
                         link->profile->socket_prefix, (long)getpid());
        if (n < 0 || (size_t)n >= sizeof(local.sun_path)) {
            snprintf(err, err_size, "data socket path too long");
            return -1;
        }
        unlink(local.sun_path);
        link->data_fd = socket(AF_UNIX, SOCK_DGRAM, 0);
        if (link->data_fd < 0 || fchmod(link->data_fd, 0600) != 0 ||
            bind(link->data_fd, (struct sockaddr *)&local, sizeof(local)) != 0) {
            snprintf(err, err_size, "cannot bind %s: %s", local.sun_path, strerror(errno));
            return -1;
        }
        snprintf(link->data_path, sizeof(link->data_path), "%s", local.sun_path);
        snprintf(endpoint, sizeof(endpoint), "unix:%s", local.sun_path);
    }

    char *line = request_line(link->profile->open_data, "endpoint", endpoint);
    char *resp = NULL;
    int rc = line ? dlink_call(link, line, &resp, 5000) : -1;
    free(line);
    if (rc != 0) {
        snprintf(err, err_size, "no reply to %s", link->profile->open_data);
        return -1;
    }

    cJSON *root = cJSON_Parse(resp);
    const cJSON *e = root ? cJSON_GetObjectItemCaseSensitive(root, "error") : NULL;
    const cJSON *units =
        root ? cJSON_GetObjectItemCaseSensitive(root, link->profile->units_key) : NULL;
    if (cJSON_IsString(e) || !cJSON_IsArray(units)) {
        snprintf(err, err_size, "%s refused: %.300s", link->profile->open_data,
                 cJSON_IsString(e) ? e->valuestring : resp);
        cJSON_Delete(root);
        free(resp);
        return -1;
    }
    free(resp);
    memset(link->open, 0, sizeof(link->open));
    const cJSON *m;
    cJSON_ArrayForEach(m, units)
    {
        const cJSON *idx = cJSON_GetObjectItemCaseSensitive(m, "index");
        const cJSON *ep = cJSON_GetObjectItemCaseSensitive(m, "endpoint");
        const cJSON *ses = cJSON_GetObjectItemCaseSensitive(m, "session");
        if (!cJSON_IsNumber(idx) || !cJSON_IsString(ep) || !cJSON_IsString(ses))
            continue;
        int i = idx->valueint;
        if (i < 0 || i >= DLINK_MAX_UNITS ||
            parse_server(ep->valuestring, &link->server[i], &link->server_len[i]) != 0)
            continue;
        link->session[i] = strtoull(ses->valuestring, NULL, 16);
        link->tx_seq[i] = 0;
        link->open[i] = true;
    }
    cJSON_Delete(root);
    return 0;
}

int dlink_recv_inputs(dlink_t *link, uint8_t *buf, size_t buf_size, int timeout_ms,
                      dlink_frame_t *out)
{
    if (link->data_fd < 0)
        return -1;
    struct pollfd pfd = { .fd = link->data_fd, .events = POLLIN };
    int rc = poll(&pfd, 1, timeout_ms);
    if (rc == 0)
        return 0;
    if (rc < 0)
        return errno == EINTR ? 0 : -1;

    ssize_t n = recv(link->data_fd, buf, buf_size, 0);
    if (n < 0)
        return errno == EINTR || errno == EAGAIN ? 0 : -1;
    if (n < DLINK_FRAME_HEADER)
        return 0;
    if (memcmp(buf, link->profile->magic, 4) != 0 || buf[4] != PROTOCOL_VERSION ||
        buf[5] != KIND_INPUTS)
        return 0;
    int unit = buf[6];
    uint16_t len = (uint16_t)get_le(buf + 20, 2);
    if (unit >= DLINK_MAX_UNITS || !link->open[unit] ||
        get_le(buf + 8, 8) != link->session[unit] || (size_t)n != DLINK_FRAME_HEADER + (size_t)len)
        return 0;

    out->unit = unit;
    out->flags = buf[7];
    out->sequence = (uint32_t)get_le(buf + 16, 4);
    out->count = (uint16_t)get_le(buf + 22, 2);
    out->payload = buf + DLINK_FRAME_HEADER;
    out->len = len;
    return 1;
}

int dlink_reserve_outputs(dlink_t *link, size_t max_payload)
{
    if (max_payload > DLINK_MAX_PAYLOAD)
        return -1;
    if (link->tx_frame != NULL && link->tx_payload_cap >= max_payload)
        return 0;
    uint8_t *frame = realloc(link->tx_frame, DLINK_FRAME_HEADER + max_payload);
    if (frame == NULL)
        return -1;
    link->tx_frame = frame;
    link->tx_payload_cap = max_payload;
    return 0;
}

int dlink_send_outputs(dlink_t *link, int unit, const uint8_t *payload, size_t len, bool valid)
{
    if (link->data_fd < 0 || unit < 0 || unit >= DLINK_MAX_UNITS || !link->open[unit] ||
        link->tx_frame == NULL || len > link->tx_payload_cap)
        return -1;
    uint8_t *frame = link->tx_frame;
    memcpy(frame, link->profile->magic, 4);
    frame[4] = PROTOCOL_VERSION;
    frame[5] = KIND_OUTPUTS;
    frame[6] = (uint8_t)unit;
    frame[7] = valid ? DLINK_FLAG_VALID : 0;
    put_le(frame + 8, link->session[unit], 8);
    put_le(frame + 16, ++link->tx_seq[unit], 4);
    put_le(frame + 20, len, 2);
    put_le(frame + 22, 0, 2);
    if (len > 0)
        memcpy(frame + DLINK_FRAME_HEADER, payload, len);
    ssize_t n = sendto(link->data_fd, frame, DLINK_FRAME_HEADER + len, MSG_DONTWAIT,
                       (const struct sockaddr *)&link->server[unit], link->server_len[unit]);
    return n < 0 ? -1 : 0;
}

void dlink_close(dlink_t *link)
{
    if (link->data_fd >= 0)
        close(link->data_fd);
    if (link->data_path[0] != '\0')
        unlink(link->data_path);
    if (link->ctl_fd >= 0)
        close(link->ctl_fd);
    link->data_fd = -1;
    link->ctl_fd = -1;
    link->data_path[0] = '\0';
    free(link->rbuf);
    link->rbuf = NULL;
    link->rcap = 0;
    link->rlen = 0;
    free(link->tx_frame);
    link->tx_frame = NULL;
    link->tx_payload_cap = 0;
    memset(link->open, 0, sizeof(link->open));
}

int dlink_forward_command(const dlink_profile_t *profile, const char *session_file,
                          const char *command_json, char *response, size_t response_size)
{
    dlink_session_t session;
    dlink_t link;
    char err[512];
    dlink_init(&link, profile);
    if (dlink_read_session(profile, session_file, &session, err, sizeof(err)) != 0 ||
        dlink_connect(&link, &session, NULL, err, sizeof(err)) != 0) {
        cJSON *resp = cJSON_CreateObject();
        char *text = resp != NULL && cJSON_AddStringToObject(resp, "error", err) != NULL
                         ? cJSON_PrintUnformatted(resp)
                         : NULL;
        if (text != NULL)
            snprintf(response, response_size, "%s", text);
        else
            snprintf(response, response_size, "{\"error\":\"%s unavailable\"}", profile->daemon);
        free(text);
        cJSON_Delete(resp);
        return -1;
    }
    char *reply = NULL;
    int rc = dlink_call(&link, command_json, &reply, 30000);
    dlink_close(&link);
    if (rc != 0) {
        snprintf(response, response_size, "{\"error\":\"no reply from %s\"}", profile->daemon);
        return -1;
    }
    size_t len = strlen(reply);
    if (len >= response_size) {
        snprintf(response, response_size,
                 "{\"error\":\"%s reply is %zu bytes, larger than the %zu-byte buffer\"}",
                 profile->daemon, len, response_size);
        free(reply);
        return -1;
    }
    memcpy(response, reply, len + 1);
    free(reply);
    return strstr(response, "\"error\"") != NULL ? -1 : 0;
}

/* --- relay thread helpers -------------------------------------------------------------- */

int dlink_relay_priority(int priority)
{
    if (priority < 1)
        return DLINK_DEFAULT_RELAY_PRIORITY;
    return priority > DLINK_MAX_RELAY_PRIORITY ? DLINK_MAX_RELAY_PRIORITY : priority;
}

int dlink_thread_realtime(int priority)
{
    struct sched_param sp = { .sched_priority = priority };
    return pthread_setschedparam(pthread_self(), SCHED_FIFO, &sp);
}

int dlink_thread_normal(void)
{
    struct sched_param sp = { .sched_priority = 0 };
    return pthread_setschedparam(pthread_self(), SCHED_OTHER, &sp);
}

uint64_t dlink_now_ms(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (uint64_t)ts.tv_sec * 1000u + (uint64_t)ts.tv_nsec / 1000000u;
}

void dlink_sleep_ms(int ms)
{
    struct timespec ts = { ms / 1000, (long)(ms % 1000) * 1000000L };
    nanosleep(&ts, NULL);
}
