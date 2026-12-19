package aci

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// FuzzOpenV21 checks a v2.1 client session opening answer bytes a relay made:
// nothing may panic, and unless the TEE's MAC covers the document nothing is
// accepted. A relay does not know the session's MAC key, so the test checks
// the MAC itself.
func FuzzOpenV21(f *testing.F) {
	const mac1 = "902a797ccc56ecd1574b988d207f3866072f4752cd1d748968b085eb4426fb5b"
	// The vectors event with its members and choice keys out of canonical order:
	// still the same document, covered by the same MAC.
	content1 := vecEvent1[strings.Index(vecEvent1, `"content":"`)+len(`"content":"`):]
	content1 = content1[:strings.IndexByte(content1, '"')]
	reordered := `{"id":"chatcmpl-123","e2ee_mac":"` + mac1 + `","choices":[{"delta":{"content":"` + content1 + `"},"index":0}]}`
	noMAC := strings.Replace(vecEvent1, `"e2ee_mac":"`+mac1+`",`, "", 1)
	macNumber := strings.Replace(vecEvent1, `"e2ee_mac":"`+mac1+`"`, `"e2ee_mac":7`, 1)
	badMAC := strings.Replace(vecEvent1, `"e2ee_mac":"902a`, `"e2ee_mac":"003a`, 1)
	badContent := strings.Replace(vecEvent1, `97c3b10b4d6c`, `87c3b10b4d6c`, 1)
	badIndex := strings.Replace(vecEvent1, `"index":0`, `"index":1`, 1)
	badID := strings.Replace(vecEvent1, `"id":"chatcmpl-123"`, `"id":"chatcmpl-124"`, 1)
	badFinish := strings.Replace(vecEvent2, `"finish_reason":"stop"`, `"finish_reason":"length"`, 1)
	CRInside := strings.Replace(vecEvent1, `"id"`, "\r\"id\"", 1)
	buffered := `{"choices":[{"index":0,"message":{"content":"` + vecAnswerField + `","role":"assistant"}}],"e2ee_mac":"` + vecAnswerMAC + `","id":"chatcmpl-123"}`
	bufferedBadMAC := strings.Replace(buffered, `"e2ee_mac":"139c`, `"e2ee_mac":"039c`, 1)
	bufferedBadContent := strings.Replace(buffered, `"content":"57db4b35`, `"content":"47db4b35`, 1)
	bufferedBadIndex := strings.Replace(buffered, `"index":0`, `"index":1`, 1)
	bufferedBadID := strings.Replace(buffered, `"id":"chatcmpl-123"`, `"id":"chatcmpl-124"`, 1)
	bufferedNoMAC := strings.Replace(buffered, `"e2ee_mac":"`+vecAnswerMAC+`",`, "", 1)
	bufferedMACNumber := strings.Replace(buffered, `"e2ee_mac":"`+vecAnswerMAC+`"`, `"e2ee_mac":7`, 1)
	deep := `{"a":` + strings.Repeat(`{"a":`, 150) + `1` + strings.Repeat(`}`, 150) + `}`

	lines := []string{
		// Valid single lines of the vector stream.
		"data: " + vecEvent1 + "\n",
		"data: " + vecEvent2 + "\n",
		"data: " + reordered + "\n",
		"data: " + vecEvent1,
		// One thing changed in an otherwise good event.
		"data: " + badContent + "\n",
		"data: " + badMAC + "\n",
		"data: " + badIndex + "\n",
		"data: " + badID + "\n",
		"data: " + badFinish + "\n",
		"data: " + noMAC + "\n",
		"data: " + macNumber + "\n",
		// Hostile lines.
		"data: not json\n",
		"data: " + strings.Repeat("[", 200) + "\n",
		"data: " + deep + "\n",
		"data: " + CRInside + "\n",
		"data: " + vecEvent1 + "\r\n",
		": keep-alive\n",
		":\n",
		"data: [DONE]\n",
		"data: [DONE]\n\n",
		"data:\n",
		"data: \n",
		" data: " + vecEvent1 + "\n",
		"event: message\n",
		"line\n",
		"\n",
		"\r\n",
		"",
	}
	for _, line := range lines {
		for _, stream := range []bool{true, false} {
			f.Add([]byte(line), stream)
		}
	}
	bodies := []string{
		// The buffered vector answer and changes to it.
		buffered,
		bufferedBadMAC,
		bufferedBadContent,
		bufferedBadIndex,
		bufferedBadID,
		bufferedNoMAC,
		bufferedMACNumber,
		// A stream event is a document too, though its field is sealed to the
		// client's key and the plaintext is a chunk.
		vecEvent1,
		badMAC,
		// Hostile bodies.
		"not json",
		`[]`,
		`null`,
		deep,
		buffered + `{}`,
		buffered + ` `,
		"",
		"data: " + vecEvent1,
	}
	for _, body := range bodies {
		for _, stream := range []bool{false, true} {
			f.Add([]byte(body), stream)
		}
	}
	f.Fuzz(func(t *testing.T, line []byte, stream bool) {
		s := vecSession(t, stream)
		macKey := append([]byte(nil), s.macKey...)
		var out []byte
		var err error
		if stream {
			out, err = s.OpenSSELine(line)
		} else {
			out, err = s.OpenBody(line)
		}
		if err != nil {
			return
		}
		if stream {
			fzAciCheckOpenedLine(t, line, out, macKey)
		} else {
			fzAciCheckOpenedBody(t, line, out, macKey)
		}
	})
}

// fzAciDecodeObject reads one whole JSON object with numbers left as written.
func fzAciDecodeObject(t *testing.T, b []byte) map[string]any {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var doc map[string]any
	if err := d.Decode(&doc); err != nil || doc == nil {
		t.Fatalf("not one JSON object: %q (%v)", b, err)
	}
	if _, err := d.Token(); err != io.EOF {
		t.Fatalf("text after the JSON object: %q", b)
	}
	return doc
}

// fzAciMACCovered checks that doc carries a string e2ee_mac equal to the
// HMAC-SHA256 under macKey of the canonical form of the rest of doc.
func fzAciMACCovered(t *testing.T, doc map[string]any, macKey []byte) {
	t.Helper()
	got, ok := doc[macMember].(string)
	if !ok {
		t.Fatalf("accepted a document without a string %s: %v", macMember, doc[macMember])
	}
	rest := make(map[string]any, len(doc))
	for k, v := range doc {
		if k != macMember {
			rest[k] = v
		}
	}
	jcs, err := canonical(rest)
	if err != nil {
		t.Fatalf("canonical of an accepted document: %v", err)
	}
	h := hmac.New(sha256.New, macKey)
	h.Write(jcs)
	if want := hex.EncodeToString(h.Sum(nil)); !hmac.Equal([]byte(got), []byte(want)) {
		t.Fatalf("accepted a document whose MAC does not cover it: got %s, want %s over %s", got, want, jcs)
	}
}

// fzAciCheckOpenedLine checks what OpenSSELine returned for one line of a
// fresh stream session.
func fzAciCheckOpenedLine(t *testing.T, line, out, macKey []byte) {
	t.Helper()
	trimmed := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
	switch {
	case len(out) == 0:
		if len(trimmed) != 0 {
			t.Fatalf("line %q passed on as nothing", line)
		}
	case bytes.Equal(out, []byte(":\n\n")):
		if !bytes.HasPrefix(trimmed, []byte(":")) {
			t.Fatalf("line %q passed on as a comment", line)
		}
	case bytes.Equal(out, []byte("data: [DONE]\n\n")):
		// A fresh session has seen no finish_reason, so [DONE] proves nothing.
		t.Fatalf("a fresh session accepted [DONE] for line %q", line)
	default:
		if !bytes.HasPrefix(out, []byte("data: ")) || !bytes.HasSuffix(out, []byte("\n\n")) {
			t.Fatalf("line %q returned unexpected output %q", line, out)
		}
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			t.Fatalf("line %q was read as a data line", line)
		}
		payload := bytes.TrimSpace(trimmed[len("data:"):])
		if bytes.Equal(payload, []byte("[DONE]")) {
			t.Fatalf("a fresh session accepted [DONE] for line %q", line)
		}
		fzAciMACCovered(t, fzAciDecodeObject(t, payload), macKey)
		sent := fzAciDecodeObject(t, out[len("data: "):len(out)-2])
		if _, ok := sent[macMember]; ok {
			t.Fatalf("the opened event still holds %s: %s", macMember, sent)
		}
	}
}

// fzAciCheckOpenedBody checks what OpenBody returned for one buffered answer.
func fzAciCheckOpenedBody(t *testing.T, body, out, macKey []byte) {
	t.Helper()
	fzAciMACCovered(t, fzAciDecodeObject(t, body), macKey)
	sent := fzAciDecodeObject(t, out)
	if _, ok := sent[macMember]; ok {
		t.Fatalf("the opened answer still holds %s: %s", macMember, sent)
	}
}
