// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef OPENPLC_MQTT_BIND_H
#define OPENPLC_MQTT_BIND_H

#include <stdint.h>

#include "openplc_mqtt.h"

#ifdef __cplusplus
extern "C"
{
#endif

    /**
     * The MQTT client operations plc_main hands to a program: one function per C1
     * call of openplc_mqtt.h, with the same signature, named after the call
     * without its openplc_mqtt_ prefix.
     */
    typedef struct openplc_mqtt_ops
    {
        openplc_mqtt_err (*client_poll)(uint8_t *slot, const openplc_mqtt_client_config *cfg,
                                        bool enable, openplc_mqtt_client_status *status_out);
        openplc_mqtt_err (*publish_start)(uint8_t slot, const char *topic, size_t topic_len,
                                          const uint8_t *payload, size_t payload_len, uint8_t qos,
                                          bool retain, uint16_t *job_out);
        openplc_mqtt_err (*subscribe_start)(uint8_t slot, const char *filter, size_t filter_len,
                                            uint8_t qos, uint8_t *sub_out);
        openplc_mqtt_err (*unsubscribe_start)(uint8_t slot, const char *filter, size_t filter_len,
                                              uint16_t *job_out);
        openplc_mqtt_err (*job_poll)(uint8_t slot, uint16_t job,
                                     openplc_mqtt_job_status *status_out);
        openplc_mqtt_err (*subscription_poll)(uint8_t slot, uint8_t sub,
                                              openplc_mqtt_subscription_status *status_out);
        int (*receive_pop)(uint8_t slot, uint8_t sub, char *topic, size_t topic_cap,
                           size_t *topic_len_out, uint8_t *payload, size_t payload_cap,
                           size_t *payload_len_out);
    } openplc_mqtt_ops;

    /**
     * Binds the program's MQTT bridge to plc_main's operations; exported by the
     * program .so and resolved by symbols_init.
     *
     * @param ops The operations table, or NULL to unbind.
     * @param version The caller's OPENPLC_MQTT_API_VERSION.
     * @return 0 when bound or unbound; -1 when `version` differs from the bridge's,
     *         which then stays unbound. Unbound, every C1 call answers
     *         OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET and never reaches a table.
     */
    int openplc_mqtt_bind(const openplc_mqtt_ops *ops, uint32_t version);

#ifdef __cplusplus
}
#endif

#endif
