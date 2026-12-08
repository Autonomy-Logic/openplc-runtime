// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package hmi

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func num(s string) json.Number { return json.Number(s) }

func m(pairs ...any) map[string]any {
	out := map[string]any{}
	for i := 0; i < len(pairs); i += 2 {
		key, _ := pairs[i].(string)
		out[key] = pairs[i+1]
	}
	return out
}

func sameEvent(a, b Event) bool {
	// Builds are not compared, as the Python dataclasses do not.
	strip := func(e Event) Event {
		switch v := e.(type) {
		case ShowEvent:
			v.Build = ""
			return v
		case WriteEvent:
			v.Build = ""
			if v.Value == nil {
				v.Value = []byte{}
			}
			return v
		case BitEvent:
			v.Build = ""
			return v
		}
		return e
	}
	return reflect.DeepEqual(strip(a), strip(b))
}

func TestValidEventsAreRebuilt(t *testing.T) {
	cases := []struct {
		data any
		want Event
	}{
		{m("t", "o"), OpenEvent{}},
		{m("t", "s", "p", num("0")), ShowEvent{Page: 0}},
		{m("t", "s", "p", num("65534"), "extra", "ignored"), ShowEvent{Page: 0xFFFE}},
		{m("t", "w", "g", num("3"), "v", []byte{1}), WriteEvent{Tag: 3, Value: []byte{1}}},
		{m("t", "w", "g", num("0"), "v", []byte{}), WriteEvent{Tag: 0, Value: []byte{}}},
		{m("t", "w", "g", num("1"), "v", bytes.Repeat([]byte("x"), 1024)), WriteEvent{Tag: 1, Value: bytes.Repeat([]byte("x"), 1024)}},
		{m("t", "b", "g", num("4"), "b", num("2"), "v", num("1")), BitEvent{Tag: 4, Bit: 2, Value: 1}},
		{m("t", "b", "g", num("4"), "b", num("63"), "v", num("0")), BitEvent{Tag: 4, Bit: 63, Value: 0}},
	}
	for _, tc := range cases {
		if got := ParseEvent(tc.data); !sameEvent(got, tc.want) {
			t.Errorf("%v: %#v", tc.data, got)
		}
	}
}

func TestInvalidShowAndWriteEventsBecomeRequestsTheHostRefuses(t *testing.T) {
	noShow, noWrite := ShowEvent{Page: NoID}, WriteEvent{Tag: NoID, Value: []byte{}}
	cases := []struct {
		data any
		want Event
	}{
		{m("t", "s"), noShow},
		{m("t", "s", "p", num("-1")), noShow},
		{m("t", "s", "p", num("65535")), noShow},
		{m("t", "s", "p", true), noShow},
		{m("t", "s", "p", num("1.0")), noShow},
		{m("t", "w", "g", num("1")), noWrite},
		{m("t", "w", "g", num("1"), "v", "text"), noWrite},
		{m("t", "w", "g", num("1"), "v", []any{num("1"), num("2")}), noWrite},
		{m("t", "w", "g", num("1"), "v", bytes.Repeat([]byte("x"), 1025)), noWrite},
		{m("t", "w", "g", num("65536"), "v", []byte{1}), noWrite},
		{m("t", "w", "g", false, "v", []byte{1}), noWrite},
		{m("t", "b", "g", num("4"), "b", num("64"), "v", num("1")), noWrite},
		{m("t", "b", "g", num("4"), "b", num("2"), "v", num("2")), noWrite},
		{m("t", "b", "g", num("4"), "b", num("2"), "v", true), noWrite},
		{m("t", "b", "g", num("4"), "v", num("1")), noWrite},
	}
	for _, tc := range cases {
		if got := ParseEvent(tc.data); !sameEvent(got, tc.want) {
			t.Errorf("%v: %#v", tc.data, got)
		}
	}
}

func TestShowsAndWritesKeepTheBuildIDTheyName(t *testing.T) {
	cases := []struct {
		data any
		want string
	}{
		{m("t", "s", "p", num("1"), "h", strings.Repeat("a", 64)), strings.Repeat("a", 64)},
		{m("t", "w", "g", num("1"), "v", []byte{1}, "h", strings.Repeat("0f", 32)), strings.Repeat("0f", 32)},
		{m("t", "b", "g", num("1"), "b", num("0"), "v", num("1"), "h", strings.Repeat("1", 64)), strings.Repeat("1", 64)},
		{m("t", "w", "g", num("1"), "h", strings.Repeat("2", 64)), strings.Repeat("2", 64)},
		{m("t", "s", "p", num("1")), ""},
		{m("t", "s", "p", num("1"), "h", strings.Repeat("A", 64)), ""},
		{m("t", "s", "p", num("1"), "h", strings.Repeat("a", 63)), ""},
		{m("t", "s", "p", num("1"), "h", num("7")), ""},
	}
	for _, tc := range cases {
		event := ParseEvent(tc.data)
		if _, isOpen := event.(OpenEvent); isOpen || event == nil || buildOfEvent(event) != tc.want {
			t.Errorf("%v: %#v", tc.data, event)
		}
	}
}

func TestOtherEventsAreDropped(t *testing.T) {
	for _, data := range []any{nil, []any{num("1")}, "o", m("t", "x"), m("t", "v", "w", num("1")), m("g", num("1"))} {
		if ParseEvent(data) != nil {
			t.Errorf("%v parsed", data)
		}
	}
}

func TestSequenceNumbersAreRangeChecked(t *testing.T) {
	cases := []struct {
		data any
		want int64
		ok   bool
	}{
		{m("n", num("0")), 0, true},
		{m("n", num("9007199254740991")), 1<<53 - 1, true},
		{m("n", num("9007199254740992")), 0, false},
		{m("n", num("-1")), 0, false},
		{m("n", true), 0, false},
		{m("n", num("1.0")), 0, false},
		{m("n", "1"), 0, false},
		{m(), 0, false},
		{[]any{}, 0, false},
		{m("n", num("123456789012345678901234567890")), 0, false},
	}
	for _, tc := range cases {
		if n, ok := SequenceOf(tc.data); n != tc.want || ok != tc.ok {
			t.Errorf("%v: %d %v", tc.data, n, ok)
		}
	}
}

func le(parts ...any) []byte {
	var buf bytes.Buffer
	for _, part := range parts {
		_ = binary.Write(&buf, binary.LittleEndian, part)
	}
	return buf.Bytes()
}

func TestMessagesAreEncodedAsTheWireProtocol(t *testing.T) {
	if got := EncodeEvent(7, ShowEvent{Page: 2}); !bytes.Equal(got, le(uint32(7), uint8(0x03), uint32(7), uint16(2))) {
		t.Errorf("show %x", got)
	}
	if got := EncodeEvent(7, BitEvent{Tag: 4, Bit: 2, Value: 1}); !bytes.Equal(got, le(uint32(9), uint8(0x05), uint32(7), uint16(4), uint8(2), uint8(1))) {
		t.Errorf("bit %x", got)
	}
	want := append(le(uint32(11), uint8(0x04), uint32(7), uint16(3), uint16(2)), 'a', 'b')
	if got := EncodeEvent(7, WriteEvent{Tag: 3, Value: []byte("ab")}); !bytes.Equal(got, want) {
		t.Errorf("write %x", got)
	}
	open := EncodeOpen(9, 2, "op")
	if !bytes.Equal(open[:5], le(uint32(len(open)-4), uint8(0x01))) || decodeOpen(t, open[5:]) != (opened{9, 2, "op"}) {
		t.Errorf("open %x", open)
	}
}

func TestALongNameIsCutTo64BytesOnACharacterBoundary(t *testing.T) {
	name := "a" + strings.Repeat("é", 40)
	sent := decodeOpen(t, EncodeOpen(1, 0, name)[5:]).name
	if len(sent) != 63 || !strings.HasPrefix(name, sent) || !utf8.ValidString(sent) {
		t.Fatalf("%q (%d)", sent, len(sent))
	}
}

func TestAnAccountNameTheHostWouldRefuseIsSentWithThoseCharactersReplaced(t *testing.T) {
	name := "op\x01er\x7fat\u0085or\xed\xa0\x80é"
	if sent := decodeOpen(t, EncodeOpen(1, 2, name)[5:]).name; sent != "op?er?at?or???é" {
		t.Fatalf("%q", sent)
	}
}

func TestValuesAreParsedAndRepacked(t *testing.T) {
	viewer, batch, err := ParseValues(valuesPayload(5, 1, 7, []uint16{2, 0}, [][]byte{{1}, []byte("abc")}))
	if err != nil || viewer != 5 || batch.Page != 1 || batch.Writes != 7 {
		t.Fatalf("%d %+v %v", viewer, batch, err)
	}
	if string(batch.Values[2]) != "\x01" || string(batch.Values[0]) != "abc" {
		t.Fatalf("values %v", batch.Values)
	}
	got := unpackValues(t, batch.Pack())
	if got.page != 1 || got.writes != 7 || got.values[0] != "abc" || got.values[2] != "\x01" {
		t.Fatalf("repacked %+v", got)
	}
	if packed := batch.Pack(); binary.LittleEndian.Uint16(packed[8:]) != 0 {
		t.Fatal("records not sorted by tag")
	}
}

func TestMalformedValuesAreAProtocolError(t *testing.T) {
	good := valuesPayload(5, 0, 0, []uint16{1}, [][]byte{[]byte("ab")})
	for _, payload := range [][]byte{
		make([]byte, 11), good[:len(good)-1], append(append([]byte{}, good...), 0),
		append(le(uint32(5), uint16(0), uint32(0), uint16(1)), 1, 0),
	} {
		if _, _, err := ParseValues(payload); err == nil {
			t.Errorf("%x accepted", payload)
		}
	}
}

func TestValuesNotYetDeliveredAreMergedAndAnotherScreenReplacesThem(t *testing.T) {
	v := newViewer("sid", 1, "admin", "admin", "token")
	v.offerValues(&ValuesBatch{0, 0, map[uint16][]byte{0: []byte("a"), 1: []byte("b")}})
	v.offerValues(&ValuesBatch{0, 2, map[uint16][]byte{1: []byte("c")}})
	if v.batch.Page != 0 || v.batch.Writes != 2 || string(v.batch.Values[0]) != "a" || string(v.batch.Values[1]) != "c" {
		t.Fatalf("merged %+v", v.batch)
	}
	v.offerValues(&ValuesBatch{3, 2, map[uint16][]byte{5: []byte("z")}})
	if v.batch.Page != 3 || len(v.batch.Values) != 1 || string(v.batch.Values[5]) != "z" {
		t.Fatalf("replaced %+v", v.batch)
	}
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestEventsAreReleasedInSequenceOrder(t *testing.T) {
	v := newViewer("sid", 1, "admin", "admin", "token")
	a, b, c := ShowEvent{Page: 1}, ShowEvent{Page: 2}, ShowEvent{Page: 3}
	steps := []struct {
		n     int64
		event Event
		want  []Event
	}{
		{1, b, nil}, {2, c, nil}, {0, a, []Event{a, b, c}}, {1, b, nil}, {3, nil, nil}, {4, a, []Event{a}},
		{6, a, nil}, {6, b, nil},
	}
	for i, step := range steps {
		if got := v.order(step.n, step.event, quiet()); !reflect.DeepEqual(got, step.want) {
			t.Fatalf("step %d: %v", i, got)
		}
	}
}

func TestAFullPendingWindowSkipsTheMissingEventAndLogs(t *testing.T) {
	v := newViewer("sid", 1, "admin", "admin", "token")
	captured := &logs{}
	var events, released []Event
	for i := range MaxPending + 1 {
		events = append(events, ShowEvent{Page: uint16(i + 1)})
	}
	for i, event := range events {
		released = append(released, v.order(int64(i+1), event, slog.New(captured))...)
	}
	if !reflect.DeepEqual(released, events) || v.nextN != MaxPending+2 || !captured.has("never arrived") {
		t.Fatalf("released %d, next %d", len(released), v.nextN)
	}
}
