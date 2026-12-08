// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package discovery

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
)

func mustParse(t *testing.T, raw string) any {
	t.Helper()
	value, err := parsePyJSON([]byte(raw))
	if err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return value
}

func validated(t *testing.T, raw string) ValidationResult {
	t.Helper()
	result, err := validateConfig(mustParse(t, raw))
	if err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return result
}

func anyContains(items []string, word string) bool {
	for _, item := range items {
		if strings.Contains(strings.ToLower(item), word) {
			return true
		}
	}
	return false
}

func TestValidateConfig(t *testing.T) {
	valid := validated(t, `{"interface":"eth0","cycle_time_ms":4,"slaves":[{"position":1,"vendor_id":2,"product_code":72100946,
		"pdo_mapping":{"inputs":[{"address":"%IW0","index":24576,"subindex":1}],"outputs":[{"address":"%QW0","index":28672,"subindex":1}]}}]}`)
	if !valid.Valid || len(valid.Errors) != 0 || len(valid.Warnings) != 0 {
		t.Fatalf("%+v", valid)
	}
	cases := []struct {
		raw     string
		valid   bool
		errors  string
		warning string
	}{
		{`{"slaves":[{"position":1}]}`, false, "interface", ""},
		{`{"interface":"eth0"}`, false, "slaves", ""},
		{`{"interface":"eth0","slaves":[{"position":0}]}`, false, "position", ""},
		{`{"interface":"eth0","slaves":[]}`, true, "", "no slaves"},
		{`{"interface":"eth0","slaves":[{"position":1,"product_code":123}]}`, true, "", "vendor_id"},
		{`{"interface":"eth0","slaves":[{"position":1}],"cycle_time_ms":-1}`, false, "cycle_time_ms", ""},
		{`{"interface":"eth0","slaves":[{"position":1}],"cycle_time_ms":0.5}`, true, "", "preempt_rt"},
		{`{"interface":"eth0","slaves":[{"position":1,"pdo_mapping":{"inputs":[{"index":24576}]}}]}`, false, "address", ""},
		{`{"interface":"eth0","slaves":"x"}`, false, "must be a list", ""},
		{`{"interface":"eth0","slaves":[{"position":1.0}]}`, false, "position", ""},
		{`{"interface":"eth0","slaves":[{"position":true}]}`, true, "", ""},
		{`{"interface":"eth0","slaves":[{"position":false}]}`, false, "position", ""},
		{`{"interface":"eth0","slaves":[{"position":1}],"cycle_time_ms":NaN}`, true, "", ""},
		{`{"interface":"eth0","slaves":[{"position":1}],"cycle_time_ms":"4"}`, false, "cycle_time_ms", ""},
		{`{"interface":"eth0","slaves":[{"position":1}],"cycle_time_ms":true}`, true, "", ""},
		{`{"interface":"eth0","slaves":[{"position":1,"pdo_mapping":{"inputs":"ab"}}]}`, false, "inputs[1]", ""},
	}
	for _, c := range cases {
		result := validated(t, c.raw)
		if result.Valid != c.valid || (c.errors != "" && !anyContains(result.Errors, c.errors)) ||
			(c.warning != "" && !anyContains(result.Warnings, c.warning)) {
			t.Errorf("%s: %+v", c.raw, result)
		}
	}
}

func TestValidateConfigFailsWherePythonRaises(t *testing.T) {
	for _, raw := range []string{
		`5`, `["slaves"]`, `{"interface":"eth0","slaves":[5]}`, `{"interface":"eth0","slaves":["position"]}`,
		`{"interface":"eth0","slaves":[{"position":1,"pdo_mapping":["inputs"]}]}`,
		`{"interface":"eth0","slaves":[{"position":1,"pdo_mapping":{"inputs":5}}]}`,
	} {
		if _, err := validateConfig(mustParse(t, raw)); !errors.Is(err, errTypeError) {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestParsePyJSON(t *testing.T) {
	value := mustParse(t, "\xef\xbb\xbf {\"b\": 1, \"a\": [1.5, -0, NaN, -Infinity, true, null, \"\\u00e9\"], \"b\": 2} ")
	obj, ok := value.(*object)
	if !ok || !reflect.DeepEqual(obj.keys, []string{"b", "a"}) || obj.values["b"] != json.Number("2") {
		t.Fatalf("%#v", value)
	}
	list := obj.values["a"].([]any)
	if list[0] != 1.5 || list[1] != json.Number("-0") || !math.IsNaN(list[2].(float64)) || list[3] != math.Inf(-1) || list[6] != "é" {
		t.Fatalf("%#v", list)
	}
	for _, raw := range []string{"", "01", "1.", "{'a':1}", "[1,]", "\"\x01\"", "\xff", "{\"a\" 1}", "nan", "1 2", "-"} {
		if _, err := parsePyJSON([]byte(raw)); err == nil {
			t.Errorf("%q must be refused", raw)
		}
	}
	if v := mustParse(t, "1e400"); v != math.Inf(1) {
		t.Fatalf("1e400 is inf in Python: %v", v)
	}
}

func TestTruthiness(t *testing.T) {
	for raw, want := range map[string]bool{
		`0`: false, `0.0`: false, `""`: false, `[]`: false, `{}`: false, `null`: false, `false`: false,
		`"0"`: true, `NaN`: true, `[0]`: true, `{"a":0}`: true, `-1`: true,
	} {
		if got := truthy(mustParse(t, raw)); got != want {
			t.Errorf("%s: %v", raw, got)
		}
	}
}

func TestPyStr(t *testing.T) {
	for value, want := range map[any]string{
		nil: "None", true: "True", "x": "x", json.Number("-0"): "0", 1.0: "1.0", 1e16: "1e+16", 0.00001: "1e-05", 0.5: "0.5",
	} {
		if got := pyStr(value); got != want {
			t.Errorf("%v: %q", value, got)
		}
	}
}
