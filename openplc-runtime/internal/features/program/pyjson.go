// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"strconv"
	"strings"
)

type jsonKind int

const (
	jsonNull jsonKind = iota
	jsonBool
	jsonNumber
	jsonString
	jsonArray
	jsonObject
)

// jsonValue is a value json.loads returns, objects keeping their key order as Python dicts do.
type jsonValue struct {
	kind  jsonKind
	b     bool
	num   string
	str   string
	items []jsonValue
	keys  []string
	vals  map[string]jsonValue
}

func jsonStr(s string) jsonValue { return jsonValue{kind: jsonString, str: s} }

func jsonInt(n int64) jsonValue { return jsonValue{kind: jsonNumber, num: strconv.FormatInt(n, 10)} }

func newJSONObject() jsonValue {
	return jsonValue{kind: jsonObject, vals: map[string]jsonValue{}}
}

// set is dict assignment: a new key goes last, an existing one keeps its place.
func (v *jsonValue) set(key string, value jsonValue) {
	if _, ok := v.vals[key]; !ok {
		v.keys = append(v.keys, key)
	}
	v.vals[key] = value
}

// get is dict.get.
func (v jsonValue) get(key string) (jsonValue, bool) {
	if v.kind != jsonObject {
		return jsonValue{}, false
	}
	value, ok := v.vals[key]
	return value, ok
}

// isInt reports a number json.loads returns as int.
func (v jsonValue) isInt() bool {
	return v.kind == jsonNumber && !strings.ContainsAny(v.num, ".eE")
}

// truthy is bool(value).
func (v jsonValue) truthy() bool {
	switch v.kind {
	case jsonBool:
		return v.b
	case jsonNumber:
		if v.isInt() {
			n, ok := new(big.Int).SetString(v.num, 10)
			return !ok || n.Sign() != 0
		}
		f, _ := strconv.ParseFloat(v.num, 64)
		return f != 0
	case jsonString:
		return v.str != ""
	case jsonArray:
		return len(v.items) > 0
	case jsonObject:
		return len(v.keys) > 0
	}
	return false
}

// pyTypeName is type(value).__name__.
func (v jsonValue) pyTypeName() string {
	switch v.kind {
	case jsonBool:
		return "bool"
	case jsonNumber:
		if v.isInt() {
			return "int"
		}
		return "float"
	case jsonString:
		return "str"
	case jsonArray:
		return "list"
	case jsonObject:
		return "dict"
	}
	return "NoneType"
}

// parseJSON is json.loads for one document.
func parseJSON(data []byte) (jsonValue, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	value, err := decodeJSON(dec)
	if err != nil {
		return jsonValue{}, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return jsonValue{}, errors.New("Extra data")
	}
	return value, nil
}

func decodeJSON(dec *json.Decoder) (jsonValue, error) {
	tok, err := dec.Token()
	if err != nil {
		return jsonValue{}, err
	}
	switch t := tok.(type) {
	case nil:
		return jsonValue{kind: jsonNull}, nil
	case bool:
		return jsonValue{kind: jsonBool, b: t}, nil
	case json.Number:
		return jsonValue{kind: jsonNumber, num: t.String()}, nil
	case string:
		return jsonStr(t), nil
	case json.Delim:
		if t == '[' {
			arr := jsonValue{kind: jsonArray}
			for dec.More() {
				item, err := decodeJSON(dec)
				if err != nil {
					return jsonValue{}, err
				}
				arr.items = append(arr.items, item)
			}
			_, err := dec.Token()
			return arr, err
		}
		obj := newJSONObject()
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return jsonValue{}, err
			}
			key, ok := keyTok.(string)
			if !ok {
				return jsonValue{}, errors.New("Expecting property name enclosed in double quotes")
			}
			value, err := decodeJSON(dec)
			if err != nil {
				return jsonValue{}, err
			}
			obj.set(key, value)
		}
		_, err := dec.Token()
		return obj, err
	}
	return jsonValue{}, fmt.Errorf("unexpected token %v", tok)
}

// dumps is json.dumps(value) with its defaults: ", " and ": " separators and ensure_ascii.
func (v jsonValue) dumps() string {
	var b strings.Builder
	v.writeJSON(&b)
	return b.String()
}

func (v jsonValue) writeJSON(b *strings.Builder) {
	switch v.kind {
	case jsonNull:
		b.WriteString("null")
	case jsonBool:
		if v.b {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case jsonNumber:
		b.WriteString(pyNumber(v.num, true))
	case jsonString:
		b.WriteString(pyJSONString(v.str))
	case jsonArray:
		b.WriteByte('[')
		for i, item := range v.items {
			if i > 0 {
				b.WriteString(", ")
			}
			item.writeJSON(b)
		}
		b.WriteByte(']')
	case jsonObject:
		b.WriteByte('{')
		for i, key := range v.keys {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(pyJSONString(key))
			b.WriteString(": ")
			v.vals[key].writeJSON(b)
		}
		b.WriteByte('}')
	}
}

// pyStr is str(value) of what json.loads returned.
func (v jsonValue) pyStr() string {
	switch v.kind {
	case jsonString:
		return v.str
	case jsonNumber:
		return pyNumber(v.num, false)
	case jsonBool:
		return pyBool(v.b)
	case jsonNull:
		return "None"
	}
	return v.pyRepr()
}

// pyRepr is repr(value) of what json.loads returned.
func (v jsonValue) pyRepr() string {
	switch v.kind {
	case jsonString:
		return pyRepr(v.str)
	case jsonArray:
		parts := make([]string, len(v.items))
		for i, item := range v.items {
			parts[i] = item.pyRepr()
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case jsonObject:
		parts := make([]string, len(v.keys))
		for i, key := range v.keys {
			parts[i] = pyRepr(key) + ": " + v.vals[key].pyRepr()
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return v.pyStr()
}

// pyNumber writes a JSON number literal as Python prints the int or float json.loads made of it.
func pyNumber(literal string, forJSON bool) string {
	if !strings.ContainsAny(literal, ".eE") {
		if n, ok := new(big.Int).SetString(literal, 10); ok {
			return n.String()
		}
		return literal
	}
	f, err := strconv.ParseFloat(literal, 64)
	if err != nil && !math.IsInf(f, 0) {
		return literal
	}
	return pyFloat(f, forJSON)
}

// pyFloat is repr(float), or json.dumps of it when forJSON.
func pyFloat(f float64, forJSON bool) string {
	switch {
	case math.IsInf(f, 1):
		if forJSON {
			return "Infinity"
		}
		return "inf"
	case math.IsInf(f, -1):
		if forJSON {
			return "-Infinity"
		}
		return "-inf"
	case math.IsNaN(f):
		if forJSON {
			return "NaN"
		}
		return "nan"
	}
	sci := strconv.FormatFloat(f, 'e', -1, 64)
	mantissa, expText, _ := strings.Cut(sci, "e")
	exp, _ := strconv.Atoi(expText)
	if exp >= -4 && exp < 16 {
		fixed := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(fixed, ".") {
			fixed += ".0"
		}
		return fixed
	}
	sign := "+"
	if exp < 0 {
		sign = "-"
		exp = -exp
	}
	return fmt.Sprintf("%se%s%02d", mantissa, sign, exp)
}

// pyJSONString is json.dumps(str) with ensure_ascii.
func pyJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r >= 0x20 && r <= 0x7e:
			b.WriteRune(r)
		case r < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		}
	}
	b.WriteByte('"')
	return b.String()
}
