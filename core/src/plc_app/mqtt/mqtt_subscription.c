// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include <string.h>

#include "mqtt_internal.h"
#include "mqtt_topic.h"

void mqtt_subs_init(mqtt_connection *c)
{
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        atomic_init(&s->state, MQTT_SUB_FREE);
        atomic_init(&s->handle, 0);
        atomic_init(&s->last_error, OPENPLC_MQTT_ERR_OK);
        atomic_init(&s->lost_count, 0);
        s->head  = 0;
        s->count = 0;
    }
}

/** Reads a subscription's state. */
static int sub_state(const mqtt_subscription *s)
{
    return atomic_load_explicit(&s->state, memory_order_acquire);
}

void mqtt_subs_end(mqtt_connection *c, mqtt_subscription *s, openplc_mqtt_err code)
{
    s->finished_seq = ++c->finished_seq;
    s->head         = 0;
    s->count        = 0;
    if (code != OPENPLC_MQTT_ERR_OK)
        atomic_store_explicit(&s->last_error, code, memory_order_relaxed);
    atomic_store_explicit(&s->state, MQTT_SUB_ENDED, memory_order_release);
}

void mqtt_subs_reset(mqtt_connection *c)
{
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        if (sub_state(s) == MQTT_SUB_FILLING)
            continue;
        s->head  = 0;
        s->count = 0;
        atomic_store_explicit(&s->handle, 0, memory_order_release);
        atomic_store_explicit(&s->state, MQTT_SUB_FREE, memory_order_release);
    }
}

bool mqtt_subs_packet_id_used(const mqtt_connection *c, uint16_t packet_id)
{
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        const mqtt_subscription *s = &c->subs[i];
        int state                  = sub_state(s);
        if ((state == MQTT_SUB_SENT || state == MQTT_SUB_RESTORE_SENT) && s->packet_id == packet_id)
            return true;
    }
    return false;
}

mqtt_subscription *mqtt_subs_next_to_send(mqtt_connection *c)
{
    mqtt_subscription *oldest = NULL;
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        int state            = sub_state(s);
        if (state == MQTT_SUB_RESTORE)
            return s;
        if (state == MQTT_SUB_QUEUED && (oldest == NULL || (int32_t)(s->order - oldest->order) < 0))
            oldest = s;
    }
    return oldest;
}

void mqtt_subs_sent(mqtt_subscription *s, uint16_t packet_id, uint64_t now)
{
    s->packet_id = packet_id;
    if (sub_state(s) == MQTT_SUB_RESTORE)
    {
        s->start_ms = now;
        atomic_store_explicit(&s->state, MQTT_SUB_RESTORE_SENT, memory_order_release);
        return;
    }
    s->head  = 0;
    s->count = 0;
    atomic_store_explicit(&s->state, MQTT_SUB_SENT, memory_order_release);
}

bool mqtt_subs_on_suback(mqtt_connection *c, uint16_t packet_id, uint8_t code)
{
    if (code != 0x00u && code != 0x01u && code != 0x80u)
        return false;
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        int state            = sub_state(s);
        if ((state != MQTT_SUB_SENT && state != MQTT_SUB_RESTORE_SENT) || s->packet_id != packet_id)
            continue;
        if (code == 0x80u)
            mqtt_subs_end(c, s, OPENPLC_MQTT_ERR_SUBSCRIPTION_REFUSED);
        else
            atomic_store_explicit(&s->state, MQTT_SUB_ACTIVE, memory_order_release);
        return true;
    }
    return true;
}

void mqtt_subs_on_unsuback(mqtt_connection *c, const char *filter, size_t filter_len)
{
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        if (sub_state(s) == MQTT_SUB_ACTIVE && s->filter_len == filter_len &&
            memcmp(s->filter, filter, filter_len) == 0)
            mqtt_subs_end(c, s, OPENPLC_MQTT_ERR_OK);
    }
}

void mqtt_subs_deliver(mqtt_connection *c, const char *topic, size_t topic_len,
                       const uint8_t *payload, size_t payload_len)
{
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        if (sub_state(s) != MQTT_SUB_ACTIVE ||
            !mqtt_topic_matches(s->filter, s->filter_len, topic, topic_len))
            continue;
        if (s->count == MQTT_QUEUE_DEPTH)
        {
            atomic_fetch_add_explicit(&s->lost_count, 1u, memory_order_relaxed);
            if (atomic_load_explicit(&s->last_error, memory_order_relaxed) !=
                OPENPLC_MQTT_ERR_TOO_LONG)
                atomic_store_explicit(&s->last_error, OPENPLC_MQTT_ERR_QUEUE_OVERFLOW,
                                      memory_order_relaxed);
            continue;
        }
        mqtt_message *m = &s->queue[(s->head + s->count) % MQTT_QUEUE_DEPTH];
        memcpy(m->topic, topic, topic_len);
        m->topic_len = (uint16_t)topic_len;
        if (payload_len > 0)
            memcpy(m->payload, payload, payload_len);
        m->payload_len = (uint16_t)payload_len;
        s->count++;
    }
}

void mqtt_subs_refuse_too_long(mqtt_connection *c, const char *topic, size_t topic_len)
{
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        if (sub_state(s) == MQTT_SUB_ACTIVE &&
            mqtt_topic_matches(s->filter, s->filter_len, topic, topic_len))
            atomic_store_explicit(&s->last_error, OPENPLC_MQTT_ERR_TOO_LONG, memory_order_relaxed);
    }
}

void mqtt_subs_refuse_unread_topic(mqtt_connection *c)
{
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        if (sub_state(s) == MQTT_SUB_ACTIVE && mqtt_topic_has_wildcard(s->filter, s->filter_len))
            atomic_store_explicit(&s->last_error, OPENPLC_MQTT_ERR_TOO_LONG, memory_order_relaxed);
    }
}

void mqtt_subs_settle(mqtt_connection *c, uint64_t now)
{
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        int state            = sub_state(s);
        if ((state == MQTT_SUB_QUEUED || state == MQTT_SUB_SENT ||
             state == MQTT_SUB_RESTORE_SENT) &&
            now >= s->start_ms && now - s->start_ms >= MQTT_ACK_TIMEOUT_MS)
            mqtt_subs_end(c, s, OPENPLC_MQTT_ERR_ACK_TIMEOUT);
    }
}

void mqtt_subs_fail_pending(mqtt_connection *c)
{
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        int state            = sub_state(s);
        if (state == MQTT_SUB_QUEUED || state == MQTT_SUB_SENT)
            mqtt_subs_end(c, s, OPENPLC_MQTT_ERR_CONNECTION_LOST);
    }
}

void mqtt_subs_connection_lost(mqtt_connection *c)
{
    mqtt_subs_fail_pending(c);
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        int state            = sub_state(s);
        if (state == MQTT_SUB_ACTIVE || state == MQTT_SUB_RESTORE_SENT)
            atomic_store_explicit(&s->state, MQTT_SUB_RESTORE, memory_order_release);
    }
}

void mqtt_subs_close(mqtt_connection *c)
{
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        mqtt_subscription *s = &c->subs[i];
        int state            = sub_state(s);
        if (state == MQTT_SUB_ENDED && atomic_load_explicit(&s->handle, memory_order_acquire) != 0)
            atomic_store_explicit(&s->last_error, OPENPLC_MQTT_ERR_CONNECTION_LOST,
                                  memory_order_relaxed);
        else if (state != MQTT_SUB_FREE && state != MQTT_SUB_FILLING && state != MQTT_SUB_ENDED)
            mqtt_subs_end(c, s, OPENPLC_MQTT_ERR_CONNECTION_LOST);
    }
}
