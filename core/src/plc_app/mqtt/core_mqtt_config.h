// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef CORE_MQTT_CONFIG_H
#define CORE_MQTT_CONFIG_H

/**
 * coreMQTT configuration of the runtime. The log macros (LogError, LogWarn,
 * LogInfo, LogDebug) stay undefined, so coreMQTT logs nothing and no packet
 * content can reach the runtime log; every other setting keeps its default.
 */
#define CORE_MQTT_CONFIG_RUNTIME 1

#endif
