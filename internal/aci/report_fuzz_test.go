package aci

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
)

// FuzzParsePolicy checks the policy file reader on bytes a peer or user can
// write: an accepted file is one plain JSON value, one reading only, and round
// trips through the same format.
func FuzzParsePolicy(f *testing.F) {
	d := DefaultPolicy.Accept[0]
	file := fmt.Sprintf(`{"accept":[{"name":"my gateway","mrtd":"0x%s","rtmr1":%q,"rtmr2":%q,"compose_hash":%q}]}`,
		strings.ToUpper(d.MRTD), d.RTMR1, d.RTMR2, d.ComposeHash)
	entry := fmt.Sprintf(`{"mrtd":%q,"rtmr1":%q,"rtmr2":%q,"compose_hash":%q}`, d.MRTD, d.RTMR1, d.RTMR2, d.ComposeHash)
	withName := func(name string) string {
		return fmt.Sprintf(`{"mrtd":%q,"rtmr1":%q,"rtmr2":%q,"compose_hash":%q,"name":%q}`, d.MRTD, d.RTMR1, d.RTMR2, d.ComposeHash, name)
	}
	list := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = entry
		}
		return `{"accept":[` + strings.Join(parts, ",") + `]}`
	}
	short := strings.Replace(file, d.RTMR1, d.RTMR1[:90], 1)
	zeros := strings.Repeat("00", 48)
	// The 256/257-build and 1 MB bound seeds are left out: large seeds make
	// fuzzing crawl, and TestParsePolicyBounds already covers those bounds.
	for _, s := range []string{
		// Valid policies from TestParsePolicy and TestParsePolicyBounds.
		file,
		`{"accept":[` + entry + `]}`,
		`{"accept":[` + withName(strings.Repeat("n", 200)) + `]}`,
		list(2),
		" \n\t" + file + "\r\n ",
		// Hostile policies those tests refuse.
		`{"accept":[` + withName(strings.Repeat("n", 201)) + `]}`,
		`{"accept":[]}`,
		`accept everything`,
		`{"accept":{}}`,
		`{"accept":null}`,
		`{"accept":[1]}`,
		`{"accept":["` + d.ComposeHash + `"]}`,
		`{1:2}`,
		strings.Replace(file, `"name"`, `"mrtd_mask"`, 1),
		short,
		strings.Replace(file, d.ComposeHash, strings.Repeat("z", 64), 1),
		strings.Replace(file, d.ComposeHash, strings.Repeat("z", 63), 1),
		file + `{"accept":[]}`,
		strings.Replace(file, `"compose_hash"`, `"name"`, 1),
		strings.Replace(file, `"mrtd"`, `"mrtd":"`+zeros+`","mrtd"`, 1),
		strings.Replace(file, `"mrtd"`, `"mrtd":"`+zeros+`","\u006drtd"`, 1),
		strings.Replace(file, `}]}`, `}],"accept":[]}`, 1),
		strings.Replace(file, `"mrtd"`, `"MRTD"`, 1),
		strings.Replace(file, `"accept"`, `"ACCEPT"`, 1),
		file + `}`,
		file + `] anything`,
		strings.Replace(file, `"name":"my gateway"`, `"name":7`, 1),
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := ParsePolicy(data)
		if err != nil {
			if len(p.Accept) != 0 {
				t.Fatalf("refused a policy but returned %d builds", len(p.Accept))
			}
			return
		}
		if !json.Valid(data) {
			t.Fatalf("accepted a policy that is not valid JSON: %q", data)
		}
		if len(p.Accept) == 0 || len(p.Accept) > maxPolicyBuilds {
			t.Fatalf("accepted %d builds", len(p.Accept))
		}
		for i, m := range p.Accept {
			for _, h := range []struct {
				name string
				v    string
				n    int
			}{{"mrtd", m.MRTD, 96}, {"rtmr1", m.RTMR1, 96}, {"rtmr2", m.RTMR2, 96}, {"compose_hash", m.ComposeHash, 64}} {
				if !fzAciLowerHex(h.v, h.n) {
					t.Fatalf("build %d: %s is %q, want %d lowercase hex characters", i+1, h.name, h.v, h.n)
				}
			}
			if len(m.Name) > 200 {
				t.Fatalf("build %d: name of %d bytes", i+1, len(m.Name))
			}
		}
		if err := fzAciNoDupMembers(data); err != nil {
			t.Fatalf("accepted a policy with %v", err)
		}
		// Writing the parsed builds back in the same shape gives the same policy.
		back, err := json.Marshal(map[string]any{"accept": p.Accept})
		if err != nil {
			t.Fatalf("marshalling accepted policy: %v", err)
		}
		p2, err := ParsePolicy(back)
		if err != nil {
			t.Fatalf("re-parsing accepted policy %s: %v", back, err)
		}
		if !reflect.DeepEqual(p, p2) {
			t.Fatalf("policy changed on re-parse: %+v -> %+v", p, p2)
		}
	})
}

// fzAciLowerHex reports whether s is n lowercase hex characters.
func fzAciLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// fzAciNoDupMembers walks the JSON in data and refuses any object that names
// a member twice, including when the names differ only in their escaping.
func fzAciNoDupMembers(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var walk func() error
	walk = func() error {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return err
				}
				key, ok := kt.(string)
				if !ok {
					return fmt.Errorf("member name is not a string")
				}
				if seen[key] {
					return fmt.Errorf("member %q twice", key)
				}
				seen[key] = true
				if err := walk(); err != nil {
					return err
				}
			}
			end, err := d.Token()
			if err != nil || end != json.Delim('}') {
				return fmt.Errorf("object not closed: %v %v", end, err)
			}
		case '[':
			for d.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			end, err := d.Token()
			if err != nil || end != json.Delim(']') {
				return fmt.Errorf("list not closed: %v %v", end, err)
			}
		}
		return nil
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("text after the JSON value")
	}
	return nil
}

// fzAciEvent is one event of a dstack event log for the seeds.
type fzAciEvent struct {
	imr     int
	typ     uint32
	name    string
	payload string // hex
}

// fzAciBuildLog makes an IMR 3 event log and the RTMR3 it extends to, with
// each digest computed correctly. Events of another IMR are written to the log
// but do not extend the RTMR.
func fzAciBuildLog(events []fzAciEvent) (string, []byte) {
	wire := make([]map[string]any, 0, len(events))
	rtmr := make([]byte, 48)
	for _, e := range events {
		payload, err := hex.DecodeString(e.payload)
		if err != nil {
			panic("fzAciBuildLog: bad hex payload " + e.payload)
		}
		h := sha512.New384()
		binary.Write(h, binary.LittleEndian, e.typ)
		h.Write([]byte(":" + e.name + ":"))
		h.Write(payload)
		dg := h.Sum(nil)
		wire = append(wire, map[string]any{
			"imr": e.imr, "event_type": e.typ, "digest": hex.EncodeToString(dg),
			"event": e.name, "event_payload": e.payload,
		})
		if e.imr == 3 {
			ext := sha512.Sum384(append(rtmr, dg...))
			rtmr = ext[:]
		}
	}
	b, err := json.Marshal(wire)
	if err != nil {
		panic(err)
	}
	return string(b), rtmr
}

// FuzzReplayRTMR3 checks the event log replay against an independent replay:
// an accepted log extends 48 zero bytes with the digest of each IMR 3 event to
// want, has one compose-hash before any system-ready, and returns it.
func FuzzReplayRTMR3(f *testing.F) {
	compose := strings.Repeat("aa", 32)
	otherCompose := strings.Repeat("bb", 32)
	ev := func(typ uint32, name, payload string) fzAciEvent {
		return fzAciEvent{3, typ, name, payload}
	}
	add := func(events ...fzAciEvent) {
		log, want := fzAciBuildLog(events)
		f.Add(log, want)
	}
	// Good logs.
	log, want := fzAciBuildLog([]fzAciEvent{ev(1, "compose-hash", compose)})
	f.Add(log, want)
	add(
		fzAciEvent{0, 7, "other", "0102"},
		ev(1, "app-id", "abcd"),
		ev(2, "key-provider", hex.EncodeToString([]byte(`{"name":"kms","id":"1"}`))),
		ev(1, "compose-hash", compose),
		ev(1, "system-ready", ""),
		ev(5, "app-event", "00ff"),
		fzAciEvent{0, 9, "compose-hash", "ee"},
	)
	add(ev(1, "compose-hash", strings.ToUpper(compose)), ev(1, "key-provider", "ABCD"))
	add(ev(1, "compose-hash", compose), ev(1, "system-ready", ""), ev(1, "system-ready", ""))
	// Logs that break one rule each, with want correct for the log so only the
	// rule under test can refuse them.
	add(ev(1, "compose-hash", compose), ev(1, "compose-hash", otherCompose))
	add(ev(1, "system-ready", ""), ev(1, "compose-hash", compose))
	add(ev(1, "app-id", "abcd"), ev(1, "key-provider", "aa"), ev(1, "system-ready", ""))
	add(ev(1, "app-id", "ab"), ev(1, "app-id", "ab"), ev(1, "compose-hash", compose))
	add(ev(1, "compose-hash", compose), ev(1, "system-ready", ""), ev(1, "app-id", "ab"))
	add(ev(1, "key-provider", "aa"), ev(1, "key-provider", "aa"), ev(1, "compose-hash", compose))
	add(ev(1, "compose-hash", compose), ev(1, "system-ready", ""), ev(1, "key-provider", "aa"))
	// Bad want, bad JSON and bad events.
	log, want = fzAciBuildLog([]fzAciEvent{ev(1, "compose-hash", compose)})
	wrongWant := append([]byte(nil), want...)
	wrongWant[0] ^= 1
	f.Add(log, wrongWant)
	// One digest does not match its event, and nothing else is wrong.
	f.Add(strings.Replace(log, `"digest":"`, `"digest":"00`, 1), want)
	f.Add(log, []byte(nil))
	f.Add("not json", []byte(nil))
	f.Add(`[]`, make([]byte, 48))
	f.Add(`[{"imr":3,"event_type":1,"digest":"00","event":"x","event_payload":"zz"}]`, []byte(nil))
	f.Add(`[{"imr":3,"event_type":1,"digest":"00","event":"x","event_payload":""}]`, []byte(nil))

	f.Fuzz(func(t *testing.T, log string, want []byte) {
		ev, err := replayRTMR3(log, want)
		if err != nil {
			return
		}
		var events []struct {
			IMR     int    `json:"imr"`
			Type    uint32 `json:"event_type"`
			Digest  string `json:"digest"`
			Event   string `json:"event"`
			Payload string `json:"event_payload"`
		}
		if err := json.Unmarshal([]byte(log), &events); err != nil {
			t.Fatalf("accepted a log that is not a list of events: %v", err)
		}
		// Independent replay: extend 48 zero bytes with the digest of each IMR 3
		// event, computed from the event's own contents.
		rtmr := make([]byte, 48)
		count := map[string]int{}
		first := map[string]int{}
		systemReadyAt := -1
		for i, e := range events {
			if e.IMR != 3 {
				continue
			}
			payload, err := hex.DecodeString(e.Payload)
			if err != nil {
				t.Fatalf("accepted an event whose payload is not hex: %q", e.Payload)
			}
			h := sha512.New384()
			binary.Write(h, binary.LittleEndian, e.Type)
			h.Write([]byte(":" + e.Event + ":"))
			h.Write(payload)
			dg := h.Sum(nil)
			if hex.EncodeToString(dg) != e.Digest {
				t.Fatalf("accepted event %q with a wrong digest", e.Event)
			}
			ext := sha512.Sum384(append(rtmr, dg...))
			rtmr = ext[:]
			if e.Event == "system-ready" && systemReadyAt < 0 {
				systemReadyAt = i
			}
			for _, name := range []string{"compose-hash", "app-id", "key-provider"} {
				if e.Event == name {
					count[name]++
					if count[name] == 1 {
						first[name] = i
					}
				}
			}
		}
		if !bytes.Equal(rtmr, want) {
			t.Fatalf("accepted a log that replays to %x, not want %x", rtmr, want)
		}
		if count["compose-hash"] != 1 {
			t.Fatalf("accepted a log with %d compose-hash events", count["compose-hash"])
		}
		if count["app-id"] > 1 || count["key-provider"] > 1 {
			t.Fatalf("accepted repeated app events: app-id %d, key-provider %d", count["app-id"], count["key-provider"])
		}
		if systemReadyAt >= 0 {
			for _, name := range []string{"compose-hash", "app-id", "key-provider"} {
				if count[name] > 0 && first[name] > systemReadyAt {
					t.Fatalf("accepted %s event after system-ready", name)
				}
			}
		}
		// compose is the compose-hash event's payload in lowercase hex.
		var composePayload []byte
		for _, e := range events {
			if e.IMR == 3 && e.Event == "compose-hash" {
				composePayload, _ = hex.DecodeString(e.Payload)
				break
			}
		}
		if got, want := ev.compose, hex.EncodeToString(composePayload); got != want {
			t.Fatalf("compose = %q, want %q", got, want)
		}
	})
}
