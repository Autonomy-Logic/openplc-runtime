// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Record is a JSON object that keeps the key order of a Python dict.
type Record struct {
	keys   []string
	values map[string]any
}

// NewRecord returns an empty record.
func NewRecord() *Record { return &Record{values: map[string]any{}} }

// Get returns the value of key.
func (r *Record) Get(key string) (any, bool) {
	value, ok := r.values[key]
	return value, ok
}

// Set assigns key, keeping the position of an existing key.
func (r *Record) Set(key string, value any) {
	if _, ok := r.values[key]; !ok {
		r.keys = append(r.keys, key)
	}
	r.values[key] = value
}

// SetDefault is dict.setdefault.
func (r *Record) SetDefault(key string, value any) {
	if _, ok := r.values[key]; !ok {
		r.Set(key, value)
	}
}

// Keys returns the keys in insertion order.
func (r *Record) Keys() []string { return append([]string(nil), r.keys...) }

// Len is the number of keys.
func (r *Record) Len() int { return len(r.keys) }

func (r *Record) clone() *Record {
	out := &Record{keys: append([]string(nil), r.keys...), values: make(map[string]any, len(r.values))}
	for k, v := range r.values {
		out.values[k] = v
	}
	return out
}

// MarshalJSON writes the keys sorted, as flask.jsonify does.
func (r *Record) MarshalJSON() ([]byte, error) {
	keys := r.Keys()
	sort.Strings(keys)
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		name, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		buf.Write(name)
		buf.WriteByte(':')
		value, err := json.Marshal(r.values[key])
		if err != nil {
			return nil, err
		}
		buf.Write(value)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// decodeJSON is json.loads: a top-level object becomes a *Record, numbers stay json.Number.
func decodeJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value any
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	if len(trimmed) > 0 && trimmed[0] == '{' {
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		record := NewRecord()
		for dec.More() {
			token, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := token.(string)
			if !ok {
				return nil, errors.New("invalid object key")
			}
			var item any
			if err := dec.Decode(&item); err != nil {
				return nil, err
			}
			record.Set(key, item)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		value = record
	} else if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("Extra data")
	}
	return value, nil
}

// pyTruthy is bool(value) for a decoded JSON value.
func pyTruthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case json.Number:
		f, err := v.Float64()
		return err != nil || f != 0
	case float64:
		return v != 0
	case int64:
		return v != 0
	case int:
		return v != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	case *Record:
		return v.Len() > 0
	}
	return true
}

// pyStr is str(value) for a decoded JSON value.
func pyStr(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	return pyRepr(value)
}

// pyRepr is repr(value) for a decoded JSON value.
func pyRepr(value any) string {
	switch v := value.(type) {
	case nil:
		return "None"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case string:
		return pyQuote(v)
	case json.Number:
		return pyNumber(v)
	case float64:
		return pyFloat(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case int:
		return strconv.Itoa(v)
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = pyRepr(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []string:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = pyQuote(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = pyQuote(k) + ": " + pyRepr(v[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case *Record:
		parts := make([]string, len(v.keys))
		for i, k := range v.keys {
			parts[i] = pyQuote(k) + ": " + pyRepr(v.values[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprint(value)
}

// pyNumber is the str() of the int or float json.loads makes of a JSON number.
func pyNumber(n json.Number) string {
	text := string(n)
	if !strings.ContainsAny(text, ".eE") {
		return text
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return text
	}
	return pyFloat(f)
}

// pyFloat is float.__repr__.
func pyFloat(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	sci := strconv.FormatFloat(f, 'e', -1, 64)
	mantissa, expText, _ := strings.Cut(sci, "e")
	exp, err := strconv.Atoi(expText)
	if err != nil {
		return sci
	}
	sign := ""
	if strings.HasPrefix(mantissa, "-") {
		sign, mantissa = "-", mantissa[1:]
	}
	digits := strings.Replace(mantissa, ".", "", 1)
	if exp < -4 || exp >= 16 {
		out := digits[:1]
		if len(digits) > 1 {
			out += "." + digits[1:]
		}
		expSign := "+"
		if exp < 0 {
			expSign, exp = "-", -exp
		}
		return fmt.Sprintf("%s%se%s%02d", sign, out, expSign, exp)
	}
	if exp < 0 {
		return sign + "0." + strings.Repeat("0", -exp-1) + digits
	}
	if len(digits) <= exp+1 {
		return sign + digits + strings.Repeat("0", exp+1-len(digits)) + ".0"
	}
	return sign + digits[:exp+1] + "." + digits[exp+1:]
}

// pyQuote is repr(str).
func pyQuote(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, "\"") {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, "\\udc%02x", s[i])
			i++
			continue
		}
		i += size
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(quote):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == ' ' || (r >= 0x20 && r < 0x7f):
			b.WriteRune(r)
		case r < 0x100 && !unicode.IsPrint(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		case !unicode.IsPrint(r) && r < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, r)
		case !unicode.IsPrint(r):
			fmt.Fprintf(&b, `\U%08x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// pyDumps is json.dumps with its defaults: ", " and ": " separators, ASCII only.
func pyDumps(value any) (string, error) {
	var b strings.Builder
	if err := writePyJSON(&b, value); err != nil {
		return "", err
	}
	return b.String(), nil
}

func writePyJSON(b *strings.Builder, value any) error {
	switch v := value.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if v {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		b.WriteString(pyJSONString(v))
	case json.Number:
		b.WriteString(pyJSONNumber(v))
	case float64:
		b.WriteString(pyJSONFloat(v))
	case int:
		b.WriteString(strconv.Itoa(v))
	case int64:
		b.WriteString(strconv.FormatInt(v, 10))
	case []any:
		b.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				b.WriteString(", ")
			}
			if err := writePyJSON(b, item); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case []string:
		b.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(pyJSONString(item))
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(pyJSONString(k))
			b.WriteString(": ")
			if err := writePyJSON(b, v[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	case *Record:
		b.WriteByte('{')
		for i, k := range v.keys {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(pyJSONString(k))
			b.WriteString(": ")
			if err := writePyJSON(b, v.values[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		generic, err := decodeJSON(raw)
		if err != nil {
			return err
		}
		return writePyJSON(b, generic)
	}
	return nil
}

func pyJSONNumber(n json.Number) string {
	text := string(n)
	if !strings.ContainsAny(text, ".eE") {
		return text
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return text
	}
	return pyJSONFloat(f)
}

func pyJSONFloat(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case math.IsNaN(f):
		return "NaN"
	}
	return pyFloat(f)
}

// pyJSONString escapes like json.dumps with ensure_ascii=True.
func pyJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20 || (r >= 0x7f && r < 0x10000):
				if r >= 0x20 && r < 0x7f {
					b.WriteRune(r)
				} else {
					fmt.Fprintf(&b, `\u%04x`, r)
				}
			case r >= 0x10000:
				r -= 0x10000
				fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// pyISO is datetime.isoformat() of an aware datetime.
func pyISO(t time.Time) string {
	out := t.Format("2006-01-02T15:04:05")
	if micro := t.Nanosecond() / 1000; micro != 0 {
		out += fmt.Sprintf(".%06d", micro)
	}
	_, offset := t.Zone()
	return out + formatOffset(offset, true)
}

// formatOffset writes a UTC offset as isoformat (colon) or %z (no colon) does.
func formatOffset(offset int, colon bool) string {
	sign := "+"
	if offset < 0 {
		sign, offset = "-", -offset
	}
	h, m, s := offset/3600, offset%3600/60, offset%60
	sep := ""
	if colon {
		sep = ":"
	}
	out := fmt.Sprintf("%s%02d%s%02d", sign, h, sep, m)
	if s != 0 {
		out += fmt.Sprintf("%s%02d", sep, s)
	}
	return out
}

// isoTime is the result of datetime.fromisoformat.
type isoTime struct {
	t     time.Time
	aware bool
}

// fromISOFormat is datetime.fromisoformat (Python 3.11 and later) for the common forms.
func fromISOFormat(s string) (isoTime, error) {
	invalid := fmt.Errorf("Invalid isoformat string: %s", pyQuote(s))
	datePart, rest, ok := parseISODate(s)
	if !ok {
		return isoTime{}, invalid
	}
	year, month, day := datePart[0], datePart[1], datePart[2]
	hour, minute, second, nanos := 0, 0, 0, 0
	loc := time.UTC
	aware := false
	if rest != "" {
		_, size := utf8.DecodeRuneInString(rest)
		timeText := rest[size:]
		var tz string
		if i := strings.IndexAny(timeText, "+-Z"); i >= 0 {
			timeText, tz = timeText[:i], timeText[i:]
		}
		var good bool
		hour, minute, second, nanos, good = parseISOClock(timeText)
		if !good {
			return isoTime{}, invalid
		}
		if tz != "" {
			offset, good := parseISOOffset(tz)
			if !good {
				return isoTime{}, invalid
			}
			loc = time.FixedZone("", offset)
			aware = true
		}
	}
	if month < 1 || month > 12 || day < 1 || day > daysIn(year, month) || hour > 23 || minute > 59 || second > 59 || year < 1 {
		return isoTime{}, invalid
	}
	return isoTime{t: time.Date(year, time.Month(month), day, hour, minute, second, nanos, loc), aware: aware}, nil
}

func daysIn(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func digits(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func parseISODate(s string) ([3]int, string, bool) {
	var out [3]int
	var y, m, d string
	var rest string
	switch {
	case len(s) >= 10 && s[4] == '-' && s[7] == '-':
		y, m, d, rest = s[:4], s[5:7], s[8:10], s[10:]
	case len(s) >= 8:
		y, m, d, rest = s[:4], s[4:6], s[6:8], s[8:]
	default:
		return out, "", false
	}
	var ok bool
	if out[0], ok = digits(y); !ok {
		return out, "", false
	}
	if out[1], ok = digits(m); !ok {
		return out, "", false
	}
	if out[2], ok = digits(d); !ok {
		return out, "", false
	}
	return out, rest, true
}

func parseISOClock(s string) (hour, minute, second, nanos int, ok bool) {
	clock, fraction, hasFraction := strings.Cut(s, ".")
	if !hasFraction {
		clock, fraction, hasFraction = strings.Cut(s, ",")
	}
	if strings.Contains(clock, ":") {
		parts := strings.Split(clock, ":")
		if len(parts) > 3 {
			return 0, 0, 0, 0, false
		}
		for _, part := range parts {
			if len(part) != 2 {
				return 0, 0, 0, 0, false
			}
		}
		clock = strings.Join(parts, "")
	}
	switch len(clock) {
	case 2, 4, 6:
	default:
		return 0, 0, 0, 0, false
	}
	if hour, ok = digits(clock[:2]); !ok {
		return
	}
	if len(clock) >= 4 {
		if minute, ok = digits(clock[2:4]); !ok {
			return
		}
	}
	if len(clock) == 6 {
		if second, ok = digits(clock[4:6]); !ok {
			return
		}
	}
	if hasFraction {
		if len(clock) != 6 {
			return 0, 0, 0, 0, false
		}
		if _, ok = digits(fraction); !ok {
			return
		}
		if len(fraction) > 6 {
			fraction = fraction[:6]
		}
		micro, _ := strconv.Atoi(fraction + strings.Repeat("0", 6-len(fraction)))
		nanos = micro * 1000
	}
	return hour, minute, second, nanos, true
}

func parseISOOffset(tz string) (int, bool) {
	if tz == "Z" {
		return 0, true
	}
	sign := 1
	if tz[0] == '-' {
		sign = -1
	} else if tz[0] != '+' {
		return 0, false
	}
	h, m, s, nanos, ok := parseISOClock(tz[1:])
	if !ok || h > 23 || m > 59 || s > 59 || nanos != 0 {
		return 0, false
	}
	return sign * (h*3600 + m*60 + s), true
}
