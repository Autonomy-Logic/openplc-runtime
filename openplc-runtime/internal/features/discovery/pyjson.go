// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package discovery

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Values decoded from request bodies follow Python's json module: nil, bool, string, json.Number for
// integers, float64 for numbers with a fraction or exponent (and NaN, Infinity), []any and *object.

// object is a JSON object that keeps its key order, like a Python dict.
type object struct {
	keys   []string
	values map[string]any
}

func newObject() *object { return &object{values: map[string]any{}} }

func (o *object) set(key string, value any) {
	if _, ok := o.values[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.values[key] = value
}

func (o *object) get(key string) (any, bool) {
	value, ok := o.values[key]
	return value, ok
}

// Get and Keys make *object an orderedDict.
func (o *object) Get(key string) (any, bool) { return o.get(key) }

// Keys returns the keys in insertion order.
func (o *object) Keys() []string { return append([]string(nil), o.keys...) }

// orderedDict is a decoded JSON object that keeps its key order, such as the EtherDOG reply records.
type orderedDict interface {
	Get(key string) (any, bool)
	Keys() []string
}

// dictGet is dict lookup; isDict is false when v is not a JSON object.
func dictGet(v any, key string) (value any, found, isDict bool) {
	switch d := v.(type) {
	case map[string]any:
		value, found = d[key]
		return value, found, true
	case orderedDict:
		value, found = d.Get(key)
		return value, found, true
	}
	return nil, false, false
}

// MarshalJSON writes the object in key order.
func (o *object) MarshalJSON() ([]byte, error) {
	var b strings.Builder
	b.WriteByte('{')
	for i, key := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(o.values[key])
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return []byte(b.String()), nil
}

const maxDepth = 900

var (
	errSyntax    = errors.New("invalid JSON")
	errRecursion = errors.New("maximum recursion depth exceeded")
)

type pyParser struct {
	s     string
	pos   int
	depth int
}

// parsePyJSON is json.loads on a request body: UTF-8 (an initial BOM is skipped), NaN and Infinity
// accepted. errRecursion stands for the RecursionError json.loads raises on deep nesting.
func parsePyJSON(raw []byte) (any, error) {
	text := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	if !utf8.ValidString(text) {
		return nil, errSyntax
	}
	p := &pyParser{s: text}
	p.skip()
	value, err := p.value()
	if err != nil {
		return nil, err
	}
	p.skip()
	if p.pos != len(p.s) {
		return nil, errSyntax
	}
	return value, nil
}

func (p *pyParser) skip() {
	for p.pos < len(p.s) && strings.IndexByte(" \t\n\r", p.s[p.pos]) >= 0 {
		p.pos++
	}
}

func (p *pyParser) literal(word string) bool {
	if strings.HasPrefix(p.s[p.pos:], word) {
		p.pos += len(word)
		return true
	}
	return false
}

func (p *pyParser) value() (any, error) {
	if p.pos >= len(p.s) {
		return nil, errSyntax
	}
	switch c := p.s[p.pos]; {
	case c == '"':
		return p.str()
	case c == '{':
		return p.object()
	case c == '[':
		return p.array()
	case p.literal("null"):
		return nil, nil
	case p.literal("true"):
		return true, nil
	case p.literal("false"):
		return false, nil
	case p.literal("NaN"):
		return math.NaN(), nil
	case p.literal("Infinity"):
		return math.Inf(1), nil
	case p.literal("-Infinity"):
		return math.Inf(-1), nil
	case c == '-' || (c >= '0' && c <= '9'):
		return p.number()
	}
	return nil, errSyntax
}

func digits(s string, i int) int {
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i
}

func (p *pyParser) number() (any, error) {
	start, i := p.pos, p.pos
	if p.s[i] == '-' {
		i++
	}
	switch {
	case i < len(p.s) && p.s[i] == '0':
		i++
	case i < len(p.s) && p.s[i] >= '1' && p.s[i] <= '9':
		i = digits(p.s, i)
	default:
		return nil, errSyntax
	}
	integer := true
	if i+1 < len(p.s) && p.s[i] == '.' && p.s[i+1] >= '0' && p.s[i+1] <= '9' {
		i = digits(p.s, i+1)
		integer = false
	}
	if i < len(p.s) && (p.s[i] == 'e' || p.s[i] == 'E') {
		j := i + 1
		if j < len(p.s) && (p.s[j] == '+' || p.s[j] == '-') {
			j++
		}
		if j < len(p.s) && p.s[j] >= '0' && p.s[j] <= '9' {
			i = digits(p.s, j)
			integer = false
		}
	}
	p.pos = i
	text := p.s[start:i]
	if integer {
		return json.Number(text), nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return nil, errSyntax
	}
	return f, nil
}

func (p *pyParser) str() (string, error) {
	i := p.pos + 1
	for i < len(p.s) {
		switch c := p.s[i]; {
		case c == '"':
			var s string
			if err := json.Unmarshal([]byte(p.s[p.pos:i+1]), &s); err != nil {
				return "", errSyntax
			}
			p.pos = i + 1
			return s, nil
		case c == '\\':
			i += 2
		case c < 0x20:
			return "", errSyntax
		default:
			i++
		}
	}
	return "", errSyntax
}

func (p *pyParser) enter() error {
	p.depth++
	if p.depth > maxDepth {
		return errRecursion
	}
	return nil
}

func (p *pyParser) object() (any, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	p.pos++
	obj := newObject()
	p.skip()
	if p.pos < len(p.s) && p.s[p.pos] == '}' {
		p.pos++
		return obj, nil
	}
	for {
		p.skip()
		if p.pos >= len(p.s) || p.s[p.pos] != '"' {
			return nil, errSyntax
		}
		key, err := p.str()
		if err != nil {
			return nil, err
		}
		p.skip()
		if p.pos >= len(p.s) || p.s[p.pos] != ':' {
			return nil, errSyntax
		}
		p.pos++
		p.skip()
		value, err := p.value()
		if err != nil {
			return nil, err
		}
		obj.set(key, value)
		p.skip()
		if p.pos < len(p.s) && p.s[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.s) && p.s[p.pos] == '}' {
			p.pos++
			return obj, nil
		}
		return nil, errSyntax
	}
}

func (p *pyParser) array() (any, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	p.pos++
	list := []any{}
	p.skip()
	if p.pos < len(p.s) && p.s[p.pos] == ']' {
		p.pos++
		return list, nil
	}
	for {
		p.skip()
		value, err := p.value()
		if err != nil {
			return nil, err
		}
		list = append(list, value)
		p.skip()
		if p.pos < len(p.s) && p.s[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.s) && p.s[p.pos] == ']' {
			p.pos++
			return list, nil
		}
		return nil, errSyntax
	}
}

// Python semantics over decoded values. errTypeError stands for the exception Python raises, which
// Flask answers with a 500.

var errTypeError = errors.New("python TypeError")

// truthy is Python's bool(value).
func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case json.Number:
		n, ok := bigInt(v)
		return !ok || n.Sign() != 0
	case float64:
		return v != 0
	case int:
		return v != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	case orderedDict:
		return len(v.Keys()) > 0
	}
	return true
}

func bigInt(n json.Number) (*big.Int, bool) {
	text := string(n)
	if strings.ContainsAny(text, ".eE") {
		return nil, false
	}
	value, ok := new(big.Int).SetString(text, 10)
	return value, ok
}

func bigOf(n int64) *big.Int { return big.NewInt(n) }

// pyInt returns value as an integer when Python types it int; bool counts when withBool is set.
func pyInt(value any, withBool bool) (*big.Int, bool) {
	switch v := value.(type) {
	case bool:
		if !withBool {
			return nil, false
		}
		if v {
			return big.NewInt(1), true
		}
		return big.NewInt(0), true
	case json.Number:
		return bigInt(v)
	case int:
		return big.NewInt(int64(v)), true
	case int64:
		return big.NewInt(v), true
	}
	return nil, false
}

// replyInt is pyInt(value, false) for EtherDOG replies, which also takes an integral float64 in case
// the reply was decoded without json.Decoder.UseNumber.
func replyInt(value any) (*big.Int, bool) {
	if f, ok := value.(float64); ok {
		if f == math.Trunc(f) && math.Abs(f) < 1<<53 {
			return big.NewInt(int64(f)), true
		}
		return nil, false
	}
	return pyInt(value, false)
}

// pyUint is _is_uint over a reply value: an int that is not a bool, from 0 to maximum.
func pyUint(value any, maximum int64) (int64, bool) {
	n, ok := replyInt(value)
	if !ok || n.Sign() < 0 || n.Cmp(big.NewInt(maximum)) > 0 {
		return 0, false
	}
	return n.Int64(), true
}

// pyFloat returns float values (not ints) as float64.
func pyFloat(value any) (float64, bool) {
	if _, isInt := pyInt(value, true); isInt {
		return 0, false
	}
	switch v := value.(type) {
	case float64:
		return v, true
	case json.Number:
		f, err := strconv.ParseFloat(string(v), 64)
		return f, err == nil || errors.Is(err, strconv.ErrRange)
	}
	return 0, false
}

// contains is Python's "key in container" for a string key.
func contains(container any, key string) (bool, error) {
	if _, found, isDict := dictGet(container, key); isDict {
		return found, nil
	}
	switch c := container.(type) {
	case []any:
		for _, item := range c {
			if s, ok := item.(string); ok && s == key {
				return true, nil
			}
		}
		return false, nil
	case string:
		return strings.Contains(c, key), nil
	}
	return false, errTypeError
}

// item is container[key] after a successful "key in container" check.
func item(container any, key string) (any, error) {
	if value, found, _ := dictGet(container, key); found {
		return value, nil
	}
	return nil, errTypeError
}

// getOr is dict.get(key, fallback); errTypeError when container is not a dict.
func getOr(container any, key string, fallback any) (any, error) {
	value, found, isDict := dictGet(container, key)
	if !isDict {
		return nil, errTypeError
	}
	if !found {
		return fallback, nil
	}
	return value, nil
}

// iterate is Python iteration: list items, string characters, dict keys.
func iterate(value any) ([]any, error) {
	switch v := value.(type) {
	case []any:
		return v, nil
	case string:
		out := make([]any, 0, len(v))
		for _, r := range v {
			out = append(out, string(r))
		}
		return out, nil
	case orderedDict:
		keys := v.Keys()
		out := make([]any, len(keys))
		for i, key := range keys {
			out[i] = key
		}
		return out, nil
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		out := make([]any, len(keys))
		for i, key := range keys {
			out[i] = key
		}
		return out, nil
	}
	return nil, errTypeError
}

// pyStr is str(value) for the values an f-string meets in these routes.
func pyStr(value any) string {
	switch v := value.(type) {
	case nil:
		return "None"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case string:
		return v
	case json.Number:
		if n, ok := bigInt(v); ok {
			return n.String()
		}
		return string(v)
	case float64:
		return pyFloatRepr(v)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(raw)
}

func pyFloatRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	if abs := math.Abs(f); abs != 0 && (abs >= 1e16 || abs < 1e-4) {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		mantissa, exp, _ := strings.Cut(s, "e")
		sign := exp[0]
		exp = strings.TrimLeft(exp[1:], "0")
		if len(exp) < 2 {
			exp = strings.Repeat("0", 2-len(exp)) + exp
		}
		return mantissa + "e" + string(sign) + exp
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}
