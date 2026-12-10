// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file test_profinet_iomap.c
 * @brief PROFINET I/O mapping: validation, binding to opennet's layout, copies and safe states.
 */

#include "profinet_iomap.h"
#include "unity.h"

#include <stdio.h>
#include <string.h>

TEST_SOURCE_FILE("core/src/drivers/plugins/native/cjson/cJSON.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/daemon_link/iec_io.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/plugin_image_sizes.c")

static const char *TMPFILE = "test_profinet_iomap_tmp.json";

/* io-1: status at input byte 0, slot 1 input word at bytes 1-2, slot 2 input bits at byte 4,
 * slot 3 output word at output bytes 0-1. */
static const char *LAYOUT =
    "{\"status\":\"success\",\"networks\":[{\"index\":0,\"name\":\"pn0\",\"state\":\"STARTED\","
    "\"ready\":true,\"period_us\":2000,\"input_bytes\":7,\"output_bytes\":2,\"entries\":["
    "{\"device\":\"io-1\",\"kind\":\"device_status\",\"direction\":\"input\",\"bit_offset\":0,"
    "\"bit_length\":8},"
    "{\"device\":\"io-1\",\"slot\":1,\"subslot\":1,\"kind\":\"data\",\"direction\":\"input\","
    "\"bit_offset\":8,\"bit_length\":16},"
    "{\"device\":\"io-1\",\"slot\":1,\"subslot\":1,\"kind\":\"iops\",\"direction\":\"input\","
    "\"bit_offset\":24,\"bit_length\":8},"
    "{\"device\":\"io-1\",\"slot\":2,\"subslot\":1,\"kind\":\"data\",\"direction\":\"input\","
    "\"bit_offset\":32,\"bit_length\":8},"
    "{\"device\":\"io-1\",\"slot\":2,\"subslot\":1,\"kind\":\"iops\",\"direction\":\"input\","
    "\"bit_offset\":40,\"bit_length\":8},"
    "{\"device\":\"io-1\",\"slot\":3,\"subslot\":1,\"kind\":\"data\",\"direction\":\"output\","
    "\"bit_offset\":0,\"bit_length\":16},"
    "{\"device\":\"io-1\",\"slot\":3,\"subslot\":1,\"kind\":\"iocs\",\"direction\":\"input\","
    "\"bit_offset\":48,\"bit_length\":8}]}]}";

#define ENTRIES                                                                                    \
    "{\"slot\":1,\"subslot\":1,\"direction\":\"input\",\"byte\":0,\"bit_length\":16,"             \
    "\"iec_location\":\"%%IW2\"%s},"                                                               \
    "{\"slot\":2,\"subslot\":1,\"direction\":\"input\",\"byte\":0,\"bit\":3,\"bit_length\":1,"    \
    "\"iec_location\":\"%%IX1.3\"%s},"                                                             \
    "{\"slot\":3,\"subslot\":1,\"direction\":\"output\",\"byte\":0,\"bit_length\":16,"            \
    "\"iec_location\":\"%%QW4\"}"

/* --- fake runtime image and journal ---------------------------------------------------- */

#define BUF 16
static IEC_BOOL bool_vals[BUF][8];
static IEC_BOOL *bool_ptrs[BUF][8];
static IEC_UINT int_vals[BUF];
static IEC_UINT *int_ptrs[BUF];
static plugin_runtime_args_t args;

static int bool_writes, int_writes;
static int last_bool_index, last_bool_bit, last_bool_value;
static int last_int_index;
static unsigned last_int_value;

static int fake_bool(int type, int index, int bit, int value)
{
    (void)type;
    last_bool_index = index;
    last_bool_bit = bit;
    last_bool_value = value;
    bool_writes++;
    return 0;
}
static int fake_int(int type, int index, int v)
{
    (void)type;
    last_int_index = index;
    last_int_value = (unsigned)v;
    int_writes++;
    return 0;
}
static int fake_byte(int type, int index, int v) { (void)type; (void)index; (void)v; return 0; }
static IEC_UDINT dint_vals[BUF];
static IEC_UDINT *dint_ptrs[BUF];
static int last_dint_index;
static unsigned last_dint_value;
static int fake_dint(int type, int index, unsigned int v)
{
    (void)type;
    last_dint_index = index;
    last_dint_value = v;
    return 0;
}
static int fake_lint(int t, int i, unsigned long long v) { (void)t; (void)i; (void)v; return 0; }

static pn_iomap_t map;
static pn_bound_map_t bound;
static char err[512];

void setUp(void)
{
    memset(&args, 0, sizeof(args));
    memset(bool_vals, 0, sizeof(bool_vals));
    memset(int_vals, 0, sizeof(int_vals));
    for (int i = 0; i < BUF; i++) {
        for (int b = 0; b < 8; b++)
            bool_ptrs[i][b] = &bool_vals[i][b];
        int_ptrs[i] = &int_vals[i];
        dint_ptrs[i] = &dint_vals[i];
    }
    memset(dint_vals, 0, sizeof(dint_vals));
    args.dint_input = dint_ptrs;
    args.dint_output = dint_ptrs;
    last_dint_index = -1;
    last_dint_value = 0;
    args.bool_input = bool_ptrs;
    args.bool_output = bool_ptrs;
    args.int_input = int_ptrs;
    args.int_output = int_ptrs;
    args.buffer_size = BUF;
    args.journal_write_bool = fake_bool;
    args.journal_write_byte = fake_byte;
    args.journal_write_int = fake_int;
    args.journal_write_dint = fake_dint;
    args.journal_write_lint = fake_lint;
    bool_writes = int_writes = 0;
    last_bool_index = last_bool_bit = last_bool_value = last_int_index = -1;
    last_int_value = 0xFFFFFFFFu;
    memset(&map, 0, sizeof(map));
    memset(&bound, 0, sizeof(bound));
    err[0] = '\0';
}

void tearDown(void)
{
    pn_iomap_unbind(&bound);
    pn_iomap_free(&map);
    remove(TMPFILE);
}

static int load_text(const char *json)
{
    FILE *fp = fopen(TMPFILE, "w");
    TEST_ASSERT_NOT_NULL(fp);
    fputs(json, fp);
    fclose(fp);
    return pn_iomap_load(TMPFILE, &map, err, sizeof(err));
}

/* The reference device with @p device_fields and a safe_value text for each of its inputs. */
static int load_device(const char *device_fields, const char *word_safe, const char *bit_safe)
{
    char json[2048];
    snprintf(json, sizeof(json),
             "{\"version\":1,\"networks\":[{\"name\":\"pn0\",\"devices\":[{\"reference\":\"io-1\"%s,"
             "\"entries\":[" ENTRIES "]}]}]}",
             device_fields, word_safe, bit_safe);
    return load_text(json);
}

static int bind_text(const char *text)
{
    cJSON *layout = cJSON_Parse(text);
    TEST_ASSERT_NOT_NULL(layout);
    int rc = pn_iomap_bind(&map, layout, &args, &bound, err, sizeof(err));
    cJSON_Delete(layout);
    return rc;
}

static int bind_layout(void)
{
    cJSON *layout = cJSON_Parse(LAYOUT);
    TEST_ASSERT_NOT_NULL(layout);
    int rc = pn_iomap_bind(&map, layout, &args, &bound, err, sizeof(err));
    cJSON_Delete(layout);
    return rc;
}

void test_valid_mapping_loads_with_defaults_and_binds(void)
{
    TEST_ASSERT_EQUAL_INT_MESSAGE(0, load_device("", "", ""), err);
    TEST_ASSERT_EQUAL_INT(PN_SAFE_ZERO, map.networks[0].devices[0].safe_state);
    TEST_ASSERT_EQUAL_INT(PN_LOSS_DEGRADE, map.networks[0].devices[0].on_loss);

    TEST_ASSERT_EQUAL_INT_MESSAGE(0, bind_layout(), err);
    const pn_bound_network_t *bn = &bound.networks[0];
    TEST_ASSERT_TRUE(bn->active);
    TEST_ASSERT_EQUAL_UINT32(7, bn->input_bytes);
    TEST_ASSERT_EQUAL_INT(1, bn->device_count);
    TEST_ASSERT_EQUAL_UINT32(0, bn->devices[0].status_byte);
    TEST_ASSERT_EQUAL_INT(2, bn->devices[0].input_count);
    TEST_ASSERT_EQUAL_UINT32(8, bn->devices[0].inputs[0].bit_offset);
    TEST_ASSERT_EQUAL_UINT32(35, bn->devices[0].inputs[1].bit_offset);
    TEST_ASSERT_EQUAL_INT(1, bn->output_count);
}

void test_validation_names_the_failing_field(void)
{
    TEST_ASSERT_EQUAL_INT(-1, load_device(",\"saef_state\":\"zero\"", "", ""));
    TEST_ASSERT_NOT_NULL(strstr(err, "unknown field 'saef_state'"));

    TEST_ASSERT_EQUAL_INT(-1, load_device(",\"input_safe_state\":\"hold\"", "", ""));
    TEST_ASSERT_NOT_NULL(strstr(err, "'input_safe_state' must be one of 'zero', 'freeze', 'value'"));

    TEST_ASSERT_EQUAL_INT(-1, load_device("", ",\"safe_value\":7", ""));
    TEST_ASSERT_NOT_NULL(strstr(err, "entry 0: 'safe_value' is only valid"));

    TEST_ASSERT_EQUAL_INT(-1, load_device(",\"input_safe_state\":\"value\"", "", ",\"safe_value\":2"));
    TEST_ASSERT_NOT_NULL(strstr(err, "entry 1: 'safe_value' must be a whole number from 0 to 1"));

    TEST_ASSERT_EQUAL_INT(
        -1, load_text("{\"version\":1,\"networks\":[{\"name\":\"pn0\",\"devices\":[{"
                      "\"reference\":\"io-1\",\"entries\":["
                      "{\"slot\":1,\"subslot\":1,\"direction\":\"output\",\"byte\":0,"
                      "\"bit_length\":16,\"iec_location\":\"%IW2\"}]}]}]}"));
    TEST_ASSERT_NOT_NULL(strstr(err, "'direction' is output but 'iec_location' %IW2 is %I"));
}

void test_a_location_mapped_twice_is_refused(void)
{
    TEST_ASSERT_EQUAL_INT(
        -1, load_text("{\"version\":1,\"networks\":[{\"name\":\"pn0\",\"devices\":["
                      "{\"reference\":\"io-1\",\"entries\":[{\"slot\":1,\"subslot\":1,"
                      "\"direction\":\"input\",\"byte\":0,\"bit_length\":16,"
                      "\"iec_location\":\"%IW2\"}]},"
                      "{\"reference\":\"io-2\",\"entries\":[{\"slot\":4,\"subslot\":1,"
                      "\"direction\":\"input\",\"byte\":0,\"bit_length\":16,"
                      "\"iec_location\":\"%IW2\"}]}]}]}"));
    TEST_ASSERT_NOT_NULL(strstr(err, "%IW2 is already mapped to device 'io-1' slot 1 subslot 1"));
}

void test_bind_names_the_device_slot_and_subslot_missing_from_the_layout(void)
{
    TEST_ASSERT_EQUAL_INT(
        0, load_text("{\"version\":1,\"networks\":[{\"name\":\"pn0\",\"devices\":[{"
                     "\"reference\":\"io-1\",\"entries\":[{\"slot\":9,\"subslot\":1,"
                     "\"direction\":\"input\",\"byte\":0,\"bit_length\":16,"
                     "\"iec_location\":\"%IW2\"}]}]}]}"));
    TEST_ASSERT_EQUAL_INT(PN_IOMAP_CONFIG_ERROR, bind_layout());
    TEST_ASSERT_NOT_NULL(strstr(err, "device 'io-1', slot 9, subslot 1"));
    TEST_ASSERT_FALSE(bound.networks[0].active);

    TEST_ASSERT_EQUAL_INT(0, load_text("{\"version\":1,\"networks\":[{\"name\":\"pn1\",\"devices\":[]}]}"));
    TEST_ASSERT_EQUAL_INT(-1, bind_layout()); /* not started yet: worth a retry */
}

void test_words_cross_the_wire_big_endian(void)
{
    TEST_ASSERT_EQUAL_INT(0, load_device("", "", ""));
    TEST_ASSERT_EQUAL_INT(0, bind_layout());
    const pn_bound_network_t *bn = &bound.networks[0];

    const uint8_t in[7] = { 0x05, 0x12, 0x34, 0x80, 0x08, 0x80, 0x80 };
    pn_iomap_publish_inputs(&bn->devices[0], in, &args);
    TEST_ASSERT_EQUAL_INT(2, last_int_index);
    TEST_ASSERT_EQUAL_HEX16(0x1234, last_int_value);
    TEST_ASSERT_EQUAL_INT(1, last_bool_index);
    TEST_ASSERT_EQUAL_INT(3, last_bool_bit);
    TEST_ASSERT_EQUAL_INT(1, last_bool_value);

    int_vals[4] = 0xBEEF;
    uint8_t out[2] = { 0xFF, 0xFF };
    pn_iomap_collect_outputs(bn, out, sizeof(out));
    TEST_ASSERT_EQUAL_HEX8(0xBE, out[0]);
    TEST_ASSERT_EQUAL_HEX8(0xEF, out[1]);
}

void test_safe_states_zero_freeze_and_value(void)
{
    TEST_ASSERT_EQUAL_INT(0, load_device("", "", ""));
    TEST_ASSERT_EQUAL_INT(0, bind_layout());
    pn_iomap_apply_safe_state(&map.networks[0].devices[0], &args);
    TEST_ASSERT_EQUAL_HEX16(0, last_int_value);
    TEST_ASSERT_EQUAL_INT(0, last_bool_value);

    TEST_ASSERT_EQUAL_INT(0, load_device(",\"input_safe_state\":\"freeze\"", "", ""));
    TEST_ASSERT_EQUAL_INT(0, bind_layout());
    bool_writes = int_writes = 0;
    pn_iomap_apply_safe_state(&map.networks[0].devices[0], &args);
    TEST_ASSERT_EQUAL_INT(0, bool_writes + int_writes);

    TEST_ASSERT_EQUAL_INT_MESSAGE(0, load_device(",\"input_safe_state\":\"value\",\"on_loss\":\"ignore\"",
                                                 ",\"safe_value\":4660", ",\"safe_value\":1"),
                                  err);
    TEST_ASSERT_EQUAL_INT(PN_LOSS_IGNORE, map.networks[0].devices[0].on_loss);
    TEST_ASSERT_EQUAL_INT(0, bind_layout());
    pn_iomap_apply_safe_state(&map.networks[0].devices[0], &args);
    TEST_ASSERT_EQUAL_HEX16(0x1234, last_int_value);
    TEST_ASSERT_EQUAL_INT(1, last_bool_value);
}

/* One device with a 32-bit input at @p in_bit and a 32-bit output, on opennet network @p index. */
static int bind_dwords(int index, int in_bit, int in_bits)
{
    char layout[1024];
    snprintf(layout, sizeof(layout),
             "{\"status\":\"success\",\"networks\":[{\"index\":%d,\"name\":\"pn0\",\"ready\":true,"
             "\"input_bytes\":6,\"output_bytes\":4,\"entries\":["
             "{\"device\":\"io-1\",\"kind\":\"device_status\",\"direction\":\"input\","
             "\"bit_offset\":0,\"bit_length\":8},"
             "{\"device\":\"io-1\",\"slot\":1,\"subslot\":1,\"kind\":\"data\",\"direction\":\"input\","
             "\"bit_offset\":%d,\"bit_length\":%d},"
             "{\"device\":\"io-1\",\"slot\":2,\"subslot\":1,\"kind\":\"data\",\"direction\":\"output\","
             "\"bit_offset\":0,\"bit_length\":32}]}]}",
             index, in_bit, in_bits);
    TEST_ASSERT_EQUAL_INT_MESSAGE(
        0,
        load_text("{\"version\":1,\"networks\":[{\"name\":\"pn0\",\"devices\":[{\"reference\":\"io-1\","
                  "\"entries\":[{\"slot\":1,\"subslot\":1,\"direction\":\"input\",\"byte\":0,"
                  "\"bit_length\":32,\"iec_location\":\"%ID3\"},"
                  "{\"slot\":2,\"subslot\":1,\"direction\":\"output\",\"byte\":0,\"bit_length\":32,"
                  "\"iec_location\":\"%QD5\"}]}]}]}"),
        err);
    return bind_text(layout);
}

void test_double_words_cross_the_wire_big_endian(void)
{
    TEST_ASSERT_EQUAL_INT_MESSAGE(0, bind_dwords(1, 8, 32), err);
    const pn_bound_network_t *bn = &bound.networks[1];
    const uint8_t in[6] = { 0x05, 0x12, 0x34, 0x56, 0x78, 0x00 };
    pn_iomap_publish_inputs(&bn->devices[0], in, &args);
    TEST_ASSERT_EQUAL_INT(3, last_dint_index);
    TEST_ASSERT_EQUAL_HEX32(0x12345678, last_dint_value);

    dint_vals[5] = 0xCAFEBABE;
    uint8_t out[4] = { 0 };
    pn_iomap_collect_outputs(bn, out, sizeof(out));
    const uint8_t expected[4] = { 0xCA, 0xFE, 0xBA, 0xBE };
    TEST_ASSERT_EQUAL_HEX8_ARRAY(expected, out, 4);
}

void test_a_layout_the_mapping_cannot_use_is_a_configuration_error(void)
{
    TEST_ASSERT_EQUAL_INT(PN_IOMAP_CONFIG_ERROR, bind_dwords(0, 8, 16));
    TEST_ASSERT_NOT_NULL_MESSAGE(strstr(err, "byte 0 is outside the 2 byte(s) of input data"), err);

    TEST_ASSERT_EQUAL_INT(PN_IOMAP_CONFIG_ERROR, bind_dwords(0, 12, 32));
    TEST_ASSERT_NOT_NULL_MESSAGE(strstr(err, "at bit 12, not on an octet"), err);

    TEST_ASSERT_EQUAL_INT(PN_IOMAP_CONFIG_ERROR, bind_dwords(0, 24, 32));
    TEST_ASSERT_NOT_NULL_MESSAGE(strstr(err, "layout offset out of range"), err);

    TEST_ASSERT_EQUAL_INT(PN_IOMAP_CONFIG_ERROR, bind_dwords(4, 8, 32));
    TEST_ASSERT_NOT_NULL_MESSAGE(strstr(err, "first 4 networks of the bus configuration only"), err);

    args.buffer_size = 3;
    TEST_ASSERT_EQUAL_INT(PN_IOMAP_CONFIG_ERROR, bind_dwords(0, 8, 32));
    TEST_ASSERT_NOT_NULL_MESSAGE(strstr(err, "%ID3 is outside the 3 element(s)"), err);
}

void test_an_input_whose_submodule_status_is_bad_takes_the_safe_state(void)
{
    TEST_ASSERT_EQUAL_INT_MESSAGE(0, load_device(",\"input_safe_state\":\"value\"",
                                                 ",\"safe_value\":4660", ",\"safe_value\":1"),
                                  err);
    TEST_ASSERT_EQUAL_INT(0, bind_layout());
    const pn_bound_device_t *bd = &bound.networks[0].devices[0];

    /* slot 1 bad (IOPS at byte 3), slot 2 good (IOPS at byte 5) with its bit clear */
    const uint8_t in[7] = { 0x05, 0xAA, 0xBB, 0x00, 0x00, 0x80, 0x80 };
    pn_iomap_publish_inputs(bd, in, &args);
    TEST_ASSERT_EQUAL_HEX16(0x1234, last_int_value);
    TEST_ASSERT_EQUAL_INT(0, last_bool_value);

    TEST_ASSERT_EQUAL_INT(0, load_device(",\"input_safe_state\":\"freeze\"", "", ""));
    TEST_ASSERT_EQUAL_INT(0, bind_layout());
    int_writes = 0;
    pn_iomap_publish_inputs(&bound.networks[0].devices[0], in, &args);
    TEST_ASSERT_EQUAL_INT(0, int_writes);
    TEST_ASSERT_EQUAL_INT(1, bool_writes > 0);
}
