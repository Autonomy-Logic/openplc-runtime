// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package hmi

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Wire protocol of docs/HMI.md, web server to host.
const (
	MsgOpen  = 0x01
	MsgClose = 0x02
	MsgShow  = 0x03
	MsgWrite = 0x04
	MsgBit   = 0x05
)

// Wire protocol, host to web server.
const (
	MsgStatus  = 0x81
	MsgOpened  = 0x82
	MsgBusy    = 0x83
	MsgValues  = 0x84
	MsgRefused = 0x85
)

// Limits and codes of hmi_proxy.py.
const (
	MaxMessage = 4 * 1024 * 1024
	// NoID is the tag or screen id an invalid client request is forwarded as.
	NoID                = 0xFFFF
	HostStatusLive      = 0
	HostStatusOutOfDate = 1
	MaxNameBytes        = 64
	MaxID               = 0xFFFE
	MaxValueBytes       = 1024
	MaxBit              = 63
	MaxSequence         = int64(1) << 53
	MaxPending          = 64
)

// RoleCodes is ROLE_CODES: the role byte of OPEN.
var RoleCodes = map[string]int{"admin": 0, "engineer": 1, "operator": 2, "viewer": 3}

var refusedWhat = map[byte]string{0: "show", 1: "write"}

var buildIDRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Event is a client event rebuilt from its whitelisted fields: OpenEvent, ShowEvent, WriteEvent or BitEvent.
type Event interface{ eventName() string }

// OpenEvent asks for the viewer to be opened on the host.
type OpenEvent struct{}

// ShowEvent shows screen Page; NoID when the event was invalid. Build is the HMI build the
// client runs ("" when missing or malformed).
type ShowEvent struct {
	Page  uint16
	Build string
}

// WriteEvent writes Value to tag Tag; NoID and no value when invalid.
type WriteEvent struct {
	Tag   uint16
	Value []byte
	Build string
}

// BitEvent assigns bit Bit of tag Tag to Value (0 or 1).
type BitEvent struct {
	Tag   uint16
	Bit   uint8
	Value uint8
	Build string
}

func (OpenEvent) eventName() string  { return "open" }
func (ShowEvent) eventName() string  { return "show" }
func (WriteEvent) eventName() string { return "write" }
func (BitEvent) eventName() string   { return "write" }

func buildOfEvent(event Event) string {
	switch e := event.(type) {
	case ShowEvent:
		return e.Build
	case WriteEvent:
		return e.Build
	case BitEvent:
		return e.Build
	}
	return ""
}

// integer is _integer: a JSON integer (booleans and floats refused); ok is false otherwise or
// when it does not fit an int64, which every range check here refuses anyway.
func integer(data map[string]any, key string) (int64, bool) {
	number, isNumber := data[key].(json.Number)
	if !isNumber || strings.ContainsAny(number.String(), ".eE") {
		return 0, false
	}
	value, err := strconv.ParseInt(number.String(), 10, 64)
	return value, err == nil
}

// SequenceOf is sequence_of: the event's sequence number n, ok false when missing or out of range.
func SequenceOf(data any) (int64, bool) {
	m, isDict := data.(map[string]any)
	if !isDict {
		return 0, false
	}
	n, ok := integer(m, "n")
	if !ok || n < 0 || n >= MaxSequence {
		return 0, false
	}
	return n, true
}

// buildOf is build_of: the build ID named in h, "" when missing or malformed.
func buildOf(data map[string]any) string {
	build, isString := data["h"].(string)
	if isString && buildIDRE.MatchString(build) {
		return build
	}
	return ""
}

func inRange(value int64, ok bool, low, high int64) bool { return ok && value >= low && value <= high }

// ParseEvent is parse_event: an invalid show, write or bit write names NoID; nil for anything else.
func ParseEvent(data any) Event {
	m, isDict := data.(map[string]any)
	if !isDict {
		return nil
	}
	kind, isString := m["t"].(string)
	if !isString {
		return nil
	}
	if kind == "o" {
		return OpenEvent{}
	}
	build := buildOf(m)
	switch kind {
	case "s":
		page, ok := integer(m, "p")
		if !inRange(page, ok, 0, MaxID) {
			return ShowEvent{NoID, build}
		}
		return ShowEvent{uint16(page), build}
	case "w":
		tag, ok := integer(m, "g")
		value, isBytes := m["v"].([]byte)
		if !inRange(tag, ok, 0, MaxID) || !isBytes || len(value) > MaxValueBytes {
			return WriteEvent{NoID, []byte{}, build}
		}
		return WriteEvent{uint16(tag), value, build}
	case "b":
		tag, tagOK := integer(m, "g")
		bit, bitOK := integer(m, "b")
		on, onOK := integer(m, "v")
		if !inRange(tag, tagOK, 0, MaxID) || !inRange(bit, bitOK, 0, MaxBit) || !inRange(on, onOK, 0, 1) {
			return WriteEvent{NoID, []byte{}, build}
		}
		return BitEvent{uint16(tag), uint8(bit), uint8(on), build}
	}
	return nil
}

// encode is one message: u32 length | u8 type | payload.
func encode(msgType byte, payload []byte) []byte {
	out := binary.LittleEndian.AppendUint32(make([]byte, 0, 5+len(payload)), uint32(len(payload)+1))
	out = append(out, msgType)
	return append(out, payload...)
}

// WireName is wire_name: C0, DEL, C1 and surrogates (and bytes that are not UTF-8) become '?'.
func WireName(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); {
		r, size := utf8.DecodeRuneInString(name[i:])
		i += size
		if (r == utf8.RuneError && size <= 1) || r < 0x20 || (r >= 0x7F && r <= 0x9F) || (r >= 0xD800 && r <= 0xDFFF) {
			b.WriteByte('?')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// EncodeOpen is encode_open: the name through WireName, cut to 64 bytes on a character boundary.
func EncodeOpen(viewer uint32, role int, name string) []byte {
	raw := WireName(name)
	if len(raw) > MaxNameBytes {
		raw = raw[:MaxNameBytes]
		for len(raw) > 0 && !utf8.ValidString(raw) {
			raw = raw[:len(raw)-1]
		}
	}
	payload := binary.LittleEndian.AppendUint32(nil, viewer)
	payload = append(payload, byte(role), byte(len(raw)))
	return encode(MsgOpen, append(payload, raw...))
}

func encodeClose(viewer uint32) []byte {
	return encode(MsgClose, binary.LittleEndian.AppendUint32(nil, viewer))
}

// EncodeEvent is encode_event: the SHOW, WRITE or BIT message of a client event.
func EncodeEvent(viewer uint32, event Event) []byte {
	payload := binary.LittleEndian.AppendUint32(nil, viewer)
	switch e := event.(type) {
	case ShowEvent:
		return encode(MsgShow, binary.LittleEndian.AppendUint16(payload, e.Page))
	case BitEvent:
		payload = binary.LittleEndian.AppendUint16(payload, e.Tag)
		return encode(MsgBit, append(payload, e.Bit, e.Value))
	case WriteEvent:
		payload = binary.LittleEndian.AppendUint16(payload, e.Tag)
		payload = binary.LittleEndian.AppendUint16(payload, uint16(len(e.Value)))
		return encode(MsgWrite, append(payload, e.Value...))
	}
	return nil
}

// ValuesBatch holds values not yet delivered: their screen, the host's count of the viewer's
// writes and the newest value of each tag.
type ValuesBatch struct {
	Page   uint16
	Writes uint32
	Values map[uint16][]byte
}

// Pack is the hmi_values payload: u16 page, u32 writes, u16 count and the records by tag.
func (b *ValuesBatch) Pack() []byte {
	tags := make([]int, 0, len(b.Values))
	size := 8
	for tag, value := range b.Values {
		tags = append(tags, int(tag))
		size += 4 + len(value)
	}
	sort.Ints(tags)
	out := binary.LittleEndian.AppendUint16(make([]byte, 0, size), b.Page)
	out = binary.LittleEndian.AppendUint32(out, b.Writes)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(b.Values)))
	for _, tag := range tags {
		value := b.Values[uint16(tag)]
		out = binary.LittleEndian.AppendUint16(out, uint16(tag))
		out = binary.LittleEndian.AppendUint16(out, uint16(len(value)))
		out = append(out, value...)
	}
	return out
}

// ProtocolError is a malformed message from the host.
type ProtocolError struct{ msg string }

func (e *ProtocolError) Error() string { return e.msg }

// ParseValues is parse_values: the viewer and batch of a VALUES payload.
func ParseValues(payload []byte) (uint32, *ValuesBatch, error) {
	if len(payload) < 12 {
		return 0, nil, &ProtocolError{"VALUES too short"}
	}
	le := binary.LittleEndian
	viewer := le.Uint32(payload)
	batch := &ValuesBatch{Page: le.Uint16(payload[4:]), Writes: le.Uint32(payload[6:]), Values: map[uint16][]byte{}}
	count := int(le.Uint16(payload[10:]))
	off := 12
	for range count {
		if len(payload)-off < 4 {
			return 0, nil, &ProtocolError{"VALUES record cut short"}
		}
		tag, size := le.Uint16(payload[off:]), int(le.Uint16(payload[off+2:]))
		off += 4
		if len(payload)-off < size {
			return 0, nil, &ProtocolError{"VALUES value cut short"}
		}
		batch.Values[tag] = append([]byte(nil), payload[off:off+size]...)
		off += size
	}
	if off != len(payload) {
		return 0, nil, &ProtocolError{"VALUES with trailing bytes"}
	}
	return viewer, batch, nil
}

func unknownType(msgType byte) *ProtocolError {
	return &ProtocolError{fmt.Sprintf("unknown type 0x%02x", msgType)}
}
