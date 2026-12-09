// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "mqtt_topic.h"

#include <string.h>

bool mqtt_topic_has_wildcard(const char *text, size_t len)
{
    return memchr(text, '+', len) != NULL || memchr(text, '#', len) != NULL;
}

bool mqtt_topic_name_valid(const char *topic, size_t len)
{
    if (topic == NULL || len == 0)
        return false;
    return memchr(topic, '\0', len) == NULL && !mqtt_topic_has_wildcard(topic, len);
}

bool mqtt_topic_filter_valid(const char *filter, size_t len)
{
    if (filter == NULL || len == 0)
        return false;
    for (size_t i = 0; i < len; ++i)
    {
        char ch          = filter[i];
        bool level_start = i == 0 || filter[i - 1] == '/';
        bool level_ends  = i + 1 == len || filter[i + 1] == '/';
        if (ch == '\0')
            return false;
        if (ch == '+' && (!level_start || !level_ends))
            return false;
        if (ch == '#' && (!level_start || i + 1 != len))
            return false;
    }
    return true;
}

/** End of the level that starts at `from`: the index of the next '/', or `len`. */
static size_t level_end(const char *text, size_t len, size_t from)
{
    while (from < len && text[from] != '/')
        from++;
    return from;
}

bool mqtt_topic_matches(const char *filter, size_t filter_len, const char *topic, size_t topic_len)
{
    if (filter_len == 0 || topic_len == 0)
        return false;
    if (topic[0] == '$' && (filter[0] == '+' || filter[0] == '#'))
        return false;
    size_t fi = 0;
    size_t ti = 0;
    for (;;)
    {
        if (filter[fi] == '#')
            return true;
        size_t fe   = level_end(filter, filter_len, fi);
        size_t te   = level_end(topic, topic_len, ti);
        bool plus   = fe - fi == 1 && filter[fi] == '+';
        bool equals = fe - fi == te - ti && memcmp(filter + fi, topic + ti, fe - fi) == 0;
        if (!plus && !equals)
            return false;
        if (te == topic_len)
            return fe == filter_len || (fe + 2 == filter_len && filter[fe + 1] == '#');
        if (fe == filter_len)
            return false;
        fi = fe + 1;
        ti = te + 1;
    }
}
