// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Host test: the runtime's copy of openplc_mqtt.h declares API version 1 and the
// error code values the editor, the blocks and every target share.

#include "include/openplc_mqtt.h"

#include <cstdio>

static int g_failures = 0;

#define CHECK(cond, what)                                                                          \
    do                                                                                             \
    {                                                                                              \
        if (!(cond))                                                                               \
        {                                                                                          \
            std::printf("  FAIL  %s\n", what);                                                     \
            g_failures++;                                                                          \
        }                                                                                          \
    } while (0)

struct CodeRow
{
    int value;
    int declared;
    const char *name;
};

/** C9: the fixed value of every error code, in order, as the shared contract numbers them. */
static const CodeRow CODES[] = {
    {0, OPENPLC_MQTT_ERR_OK, "OK"},
    {1, OPENPLC_MQTT_ERR_NAME_RESOLUTION, "NAME_RESOLUTION"},
    {2, OPENPLC_MQTT_ERR_BROKER_UNREACHABLE, "BROKER_UNREACHABLE"},
    {3, OPENPLC_MQTT_ERR_AUTH_REFUSED, "AUTH_REFUSED"},
    {4, OPENPLC_MQTT_ERR_CERT_INVALID, "CERT_INVALID"},
    {5, OPENPLC_MQTT_ERR_CERT_NAME_UNKNOWN, "CERT_NAME_UNKNOWN"},
    {6, OPENPLC_MQTT_ERR_CLIENT_KEY_MISMATCH, "CLIENT_KEY_MISMATCH"},
    {7, OPENPLC_MQTT_ERR_CLIENT_CERT_REQUIRES_TLS, "CLIENT_CERT_REQUIRES_TLS"},
    {8, OPENPLC_MQTT_ERR_TLS_HANDSHAKE_FAILED, "TLS_HANDSHAKE_FAILED"},
    {9, OPENPLC_MQTT_ERR_HOST_NAME_NOT_SUPPORTED, "HOST_NAME_NOT_SUPPORTED"},
    {10, OPENPLC_MQTT_ERR_NOT_CONNECTED, "NOT_CONNECTED"},
    {11, OPENPLC_MQTT_ERR_TOO_LONG, "TOO_LONG"},
    {12, OPENPLC_MQTT_ERR_QUEUE_OVERFLOW, "QUEUE_OVERFLOW"},
    {13, OPENPLC_MQTT_ERR_LIMIT_REACHED, "LIMIT_REACHED"},
    {14, OPENPLC_MQTT_ERR_SUBSCRIPTION_REFUSED, "SUBSCRIPTION_REFUSED"},
    {15, OPENPLC_MQTT_ERR_ACK_TIMEOUT, "ACK_TIMEOUT"},
    {16, OPENPLC_MQTT_ERR_PROTOCOL_VIOLATION, "PROTOCOL_VIOLATION"},
    {17, OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET, "NOT_SUPPORTED_ON_TARGET"},
    {18, OPENPLC_MQTT_ERR_NOT_AVAILABLE_IN_SIMULATOR, "NOT_AVAILABLE_IN_SIMULATOR"},
    {19, OPENPLC_MQTT_ERR_CONNECTION_LOST, "CONNECTION_LOST"},
    {20, OPENPLC_MQTT_ERR_CONNECT_REFUSED, "CONNECT_REFUSED"},
    {21, OPENPLC_MQTT_ERR_INVALID_INPUT, "INVALID_INPUT"},
};

int main()
{
    std::printf("openplc_mqtt.h: the runtime copy pins API version 1 and the C9 error codes\n");

    CHECK(OPENPLC_MQTT_API_VERSION == 1, "OPENPLC_MQTT_API_VERSION is 1");
    for (const CodeRow &row : CODES)
    {
        if (row.declared != row.value)
        {
            std::printf("  FAIL  OPENPLC_MQTT_ERR_%s is %d, expected %d\n", row.name, row.declared, row.value);
            g_failures++;
        }
    }

    if (g_failures == 0)
        std::printf("all cases passed\n");
    return g_failures == 0 ? 0 : 1;
}
