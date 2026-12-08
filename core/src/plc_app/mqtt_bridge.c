// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include <stdatomic.h>
#include <stddef.h>

#include "include/openplc_mqtt.h"
#include "include/openplc_mqtt_bind.h"

/** Weak empty certificate table: one zeroed entry, never read while the count is 0. A generated
 * table overrides it. */
__attribute__((weak)) const openplc_project_cert openplc_project_certs[1] = {{NULL, 0, NULL, 0}};

/** Weak certificate count of 0, overridden with the generated table's count. */
__attribute__((weak)) const size_t openplc_project_certs_count = 0;

/** Operations plc_main bound with openplc_mqtt_bind; NULL while unbound, and every C1 call then
 * answers NOT_SUPPORTED_ON_TARGET. */
static _Atomic(const openplc_mqtt_ops *) g_ops = NULL;

/** Returns the bound operations, or NULL while unbound. */
static const openplc_mqtt_ops *bound_ops(void)
{
    return atomic_load_explicit(&g_ops, memory_order_acquire);
}

int openplc_mqtt_bind(const openplc_mqtt_ops *ops, uint32_t version)
{
    if (ops == NULL)
    {
        atomic_store_explicit(&g_ops, NULL, memory_order_release);
        return 0;
    }
    if (version != OPENPLC_MQTT_API_VERSION)
    {
        atomic_store_explicit(&g_ops, NULL, memory_order_release);
        return -1;
    }
    atomic_store_explicit(&g_ops, ops, memory_order_release);
    return 0;
}

openplc_mqtt_err openplc_mqtt_client_poll(uint8_t *slot, const openplc_mqtt_client_config *cfg,
                                          bool enable, openplc_mqtt_client_status *status_out)
{
    const openplc_mqtt_ops *ops = bound_ops();
    if (ops == NULL)
    {
        if (status_out != NULL)
        {
            status_out->connected  = false;
            status_out->busy       = false;
            status_out->error      = true;
            status_out->error_code = OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
        }
        return OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
    }
    return ops->client_poll(slot, cfg, enable, status_out);
}

openplc_mqtt_err openplc_mqtt_publish_start(uint8_t slot, const char *topic, size_t topic_len,
                                            const uint8_t *payload, size_t payload_len, uint8_t qos,
                                            bool retain, uint16_t *job_out)
{
    const openplc_mqtt_ops *ops = bound_ops();
    if (ops == NULL)
        return OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
    return ops->publish_start(slot, topic, topic_len, payload, payload_len, qos, retain, job_out);
}

openplc_mqtt_err openplc_mqtt_subscribe_start(uint8_t slot, const char *filter, size_t filter_len,
                                              uint8_t qos, uint8_t *sub_out)
{
    const openplc_mqtt_ops *ops = bound_ops();
    if (ops == NULL)
        return OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
    return ops->subscribe_start(slot, filter, filter_len, qos, sub_out);
}

openplc_mqtt_err openplc_mqtt_unsubscribe_start(uint8_t slot, const char *filter, size_t filter_len,
                                                uint16_t *job_out)
{
    const openplc_mqtt_ops *ops = bound_ops();
    if (ops == NULL)
        return OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
    return ops->unsubscribe_start(slot, filter, filter_len, job_out);
}

openplc_mqtt_err openplc_mqtt_job_poll(uint8_t slot, uint16_t job,
                                       openplc_mqtt_job_status *status_out)
{
    const openplc_mqtt_ops *ops = bound_ops();
    if (ops == NULL)
        return OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
    return ops->job_poll(slot, job, status_out);
}

openplc_mqtt_err openplc_mqtt_subscription_poll(uint8_t slot, uint8_t sub,
                                                openplc_mqtt_subscription_status *status_out)
{
    const openplc_mqtt_ops *ops = bound_ops();
    if (ops == NULL)
        return OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
    return ops->subscription_poll(slot, sub, status_out);
}

int openplc_mqtt_receive_pop(uint8_t slot, uint8_t sub, char *topic, size_t topic_cap,
                             size_t *topic_len_out, uint8_t *payload, size_t payload_cap,
                             size_t *payload_len_out)
{
    const openplc_mqtt_ops *ops = bound_ops();
    if (ops == NULL)
        return -(int)OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
    return ops->receive_pop(slot, sub, topic, topic_cap, topic_len_out, payload, payload_cap,
                            payload_len_out);
}
