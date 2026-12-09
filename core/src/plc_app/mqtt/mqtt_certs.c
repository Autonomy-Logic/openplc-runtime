// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include <pthread.h>
#include <string.h>

#include "mqtt_internal.h"
#include "mqtt_service.h"
#include "utils/rt_mutex.h"

/** Guards the table pointer and its count, so they are always read together. */
static pthread_mutex_t g_certs_lock = PTHREAD_MUTEX_INITIALIZER;

/** The loaded program's certificate table, or NULL. */
static const openplc_project_cert *g_certs;

/** Entries of g_certs to read. */
static size_t g_certs_count;

/** Gives g_certs_lock priority inheritance where the platform has it. */
__attribute__((constructor)) static void certs_lock_init_pi(void)
{
    rt_mutex_upgrade_static(&g_certs_lock, "mqtt_certs_lock");
}

void mqtt_service_set_project_certs(const openplc_project_cert *table, size_t count)
{
    pthread_mutex_lock(&g_certs_lock);
    g_certs       = table != NULL && count > 0 ? table : NULL;
    g_certs_count = g_certs != NULL ? count : 0;
    pthread_mutex_unlock(&g_certs_lock);
}

openplc_mqtt_err mqtt_certs_read(const char *name, size_t name_len, mqtt_cert_reader read,
                                 void *arg)
{
    openplc_mqtt_err result = OPENPLC_MQTT_ERR_CERT_NAME_UNKNOWN;
    pthread_mutex_lock(&g_certs_lock);
    for (size_t i = 0; i < g_certs_count; ++i)
    {
        const openplc_project_cert *entry = &g_certs[i];
        if (entry->name != NULL && entry->name_len == name_len &&
            memcmp(entry->name, name, name_len) == 0)
        {
            result = read(entry->pem, entry->pem != NULL ? entry->pem_len : 0, arg);
            break;
        }
    }
    pthread_mutex_unlock(&g_certs_lock);
    return result;
}
