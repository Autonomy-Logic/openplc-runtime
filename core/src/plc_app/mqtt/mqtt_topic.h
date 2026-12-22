// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef MQTT_TOPIC_H
#define MQTT_TOPIC_H

#include <stdbool.h>
#include <stddef.h>

/**
 * Checks an MQTT 3.1.1 topic name: at least one byte, no NUL and no wildcard.
 *
 * @param topic Topic name, `len` bytes with no terminator assumed.
 * @param len Length in bytes; the caller enforces any maximum.
 * @return true when the name is valid.
 */
bool mqtt_topic_name_valid(const char *topic, size_t len);

/**
 * Tells whether a topic name or filter holds a wildcard, `+` or `#`.
 *
 * @param text Topic name or filter, `len` bytes with no terminator assumed.
 * @param len Length in bytes.
 * @return true when a wildcard is present.
 */
bool mqtt_topic_has_wildcard(const char *text, size_t len);

/**
 * Checks an MQTT 3.1.1 topic filter: at least one byte, no NUL, `+` alone in
 * its level and `#` alone in the last level.
 *
 * @param filter Topic filter, `len` bytes with no terminator assumed.
 * @param len Length in bytes; the caller enforces any maximum.
 * @return true when the filter is valid.
 */
bool mqtt_topic_filter_valid(const char *filter, size_t len);

/**
 * Matches a topic name against a valid topic filter: `+` matches one level and
 * `#` the parent level and every level below it; a filter that starts with a
 * wildcard never matches a topic that starts with `$`.
 *
 * @param filter Valid topic filter, `filter_len` bytes.
 * @param topic Valid topic name, `topic_len` bytes.
 * @return true when the topic matches.
 */
bool mqtt_topic_matches(const char *filter, size_t filter_len, const char *topic, size_t topic_len);

#endif
