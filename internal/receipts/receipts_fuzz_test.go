package receipts

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

// fzStoreKeys is a fixed key pair built from a fixed seed, so the same bytes
// always sign and verify the same way across runs.
type fzStoreKeys struct {
	k  crypto.PrivKey
	id string
}

func fzStoreNewKeys(seed byte) fzStoreKeys {
	var b [32]byte
	for i := range b {
		b[i] = seed*37 + byte(i)
	}
	k, _, err := crypto.GenerateEd25519Key(bytes.NewReader(b[:]))
	if err != nil {
		panic(err)
	}
	id, err := peer.IDFromPrivateKey(k)
	if err != nil {
		panic(err)
	}
	return fzStoreKeys{k, id.String()}
}

var (
	fzStoreClient = fzStoreNewKeys(1)
	fzStoreServer = fzStoreNewKeys(2)
)

var fzStoreServerPeer = func() peer.ID {
	p, err := peer.Decode(fzStoreServer.id)
	if err != nil {
		panic(err)
	}
	return p
}()

// FuzzReceiptValid checks Valid against the documented limits and against
// tampering. Any peer can forge a receipt with two keys it owns; only the
// limits and the two signatures stand between a forged pair and free credits.
func FuzzReceiptValid(f *testing.F) {
	const ts = int64(1_800_000_000)
	f.Add("j1", "m", int64(40), int64(10), int64(20), ts, uint16(0))
	f.Add("j1", "m", int64(40), int64(10), int64(20), ts, uint16(1))
	f.Add("j1", "m", int64(40), int64(10), int64(20), ts, uint16(0xFFFF))
	f.Add("j<&>\u2028模型", "模型/m", int64(4), int64(1), int64(2), ts, uint16(0))
	f.Add(string([]byte{0xff, 'a'}), "m", int64(4), int64(1), int64(2), ts, uint16(0))
	// The bounds and one past each.
	f.Add("j", "m", int64(0), int64(0), int64(0), int64(0), uint16(0))
	f.Add("j", "m", int64(maxJobTokens), int64(maxJobTokens), int64(maxJobTokens/4+maxJobTokens), ts, uint16(0))
	f.Add("j", "m", int64(maxJobTokens+1), int64(0), int64((maxJobTokens+1)/4), ts, uint16(0))
	f.Add("j", "m", int64(0), int64(maxJobTokens+1), int64(maxJobTokens+1), ts, uint16(0))
	f.Add("j", "m", int64(40), int64(10), int64(21), ts, uint16(0))
	f.Add("j", "m", int64(40), int64(10), int64(19), ts, uint16(0))
	f.Add("j", "m", int64(-1), int64(10), int64(10), ts, uint16(0))
	f.Add("j", "m", int64(0), int64(-1), int64(-1), ts, uint16(0))
	f.Add("j", "m", int64(40), int64(10), int64(1<<18), ts, uint16(0))
	f.Add(strings.Repeat("j", 64), "m", int64(4), int64(1), int64(2), ts, uint16(0))
	f.Add(strings.Repeat("j", 65), "m", int64(4), int64(1), int64(2), ts, uint16(0))
	f.Add("j", strings.Repeat("m", 128), int64(4), int64(1), int64(2), ts, uint16(0))
	f.Add("j", strings.Repeat("m", 129), int64(4), int64(1), int64(2), ts, uint16(0))

	f.Fuzz(func(t *testing.T, job, model string, prompt, completion, credits, ts int64, flip uint16) {
		r := Receipt{Job: job, Model: model, Client: fzStoreClient.id, Server: fzStoreServer.id,
			Prompt: prompt, Completion: completion, Credits: credits, Output: "out", TS: ts}
		sr := forge(t, fzStoreClient.k, fzStoreServer.k, r)

		valid := sr.Valid()
		want := prompt >= 0 && prompt <= maxJobTokens && completion >= 0 && completion <= maxJobTokens &&
			credits == prompt/4+completion && len(job) <= 64 && len(model) <= 128
		if valid != want {
			t.Fatalf("Valid() = %v, want %v (prompt=%d completion=%d credits=%d job=%d bytes model=%d bytes)",
				valid, want, prompt, completion, credits, len(job), len(model))
		}

		// JSON keeps the verdict for every string it can carry without loss.
		if utf8.ValidString(job) && utf8.ValidString(model) {
			b, err := json.Marshal(sr)
			if err != nil {
				t.Fatalf("marshal valid UTF-8 receipt: %v", err)
			}
			var back SignedReceipt
			if err := json.Unmarshal(b, &back); err != nil {
				t.Fatalf("unmarshal receipt: %v", err)
			}
			if back.Valid() != valid {
				t.Fatalf("round trip changed Valid() from %v to %v", valid, back.Valid())
			}
		}

		if !valid {
			return
		}

		// One bit flipped in either signature.
		bit := int(flip>>1) % (len(sr.ClientSig) * 8)
		flipped := sr
		if flip&1 == 0 {
			flipped.ClientSig = append([]byte(nil), sr.ClientSig...)
			flipped.ClientSig[bit/8] ^= 1 << (bit % 8)
		} else {
			flipped.ServerSig = append([]byte(nil), sr.ServerSig...)
			flipped.ServerSig[bit/8] ^= 1 << (bit % 8)
		}
		if flipped.Valid() {
			t.Fatalf("Valid() accepted a receipt with bit %d flipped in signature %d", bit, flip&1)
		}

		noServer := sr
		noServer.ServerSig = nil
		if noServer.Valid() {
			t.Fatal("Valid() accepted a receipt with no server signature")
		}

		swapped := sr
		swapped.ClientSig, swapped.ServerSig = sr.ServerSig, sr.ClientSig
		if swapped.Valid() {
			t.Fatal("Valid() accepted a receipt with its signatures swapped")
		}

		for _, c := range []struct {
			name   string
			change func(*Receipt)
		}{
			{"Job", func(r *Receipt) { r.Job += "x" }},
			{"Model", func(r *Receipt) { r.Model += "x" }},
			{"Client", func(r *Receipt) { r.Client = fzStoreServer.id }},
			{"Server", func(r *Receipt) { r.Server = fzStoreClient.id }},
			{"Prompt", func(r *Receipt) { r.Prompt++ }},
			{"Completion", func(r *Receipt) { r.Completion++ }},
			{"Credits", func(r *Receipt) { r.Credits++ }},
			{"Output", func(r *Receipt) { r.Output += "x" }},
			{"TS", func(r *Receipt) { r.TS++ }},
		} {
			bad := sr
			c.change(&bad.Receipt)
			if bad.Receipt == sr.Receipt {
				t.Fatalf("test: changing %s did not change the receipt", c.name)
			}
			if bad.Valid() {
				t.Fatalf("Valid() accepted a receipt with %s changed after signing", c.name)
			}
		}
	})
}

// FuzzScanLines checks the line scanner against an independent split of the
// input. The receipts file is read back through it, and a file can hold bytes
// from any writer, including lines past maxLine and a last line cut short.
func FuzzScanLines(f *testing.F) {
	lineOf := func(n int) []byte {
		b := bytes.Repeat([]byte("a"), n-1)
		return append(b, '\n')
	}
	f.Add([]byte(nil), uint32(0), int64(0))
	f.Add([]byte{}, uint32(0), int64(0))
	f.Add([]byte("a"), uint32(0), int64(0))
	f.Add([]byte("a\n"), uint32(0), int64(0))
	f.Add([]byte("a\nb"), uint32(0), int64(0))
	f.Add([]byte("a\nb\n"), uint32(0), int64(0))
	f.Add([]byte("\n\n\n"), uint32(0), int64(0))
	f.Add([]byte("a\nb\nc\n"), uint32(1), int64(0))
	f.Add([]byte("a\nb\nc\n"), uint32(2), int64(0))
	f.Add([]byte("a\nb\nc\n"), uint32(3), int64(0))
	f.Add([]byte("a\nb\n"), uint32(0), int64(7))
	f.Add([]byte("a\nb\n"), uint32(0), int64(-5))
	f.Add([]byte("a\nb\n"), uint32(0), int64(1<<40))
	// The scanner's buffer is 64 KiB; the longest line is maxLine.
	f.Add([]byte{}, uint32(65535), int64(0))
	f.Add([]byte{}, uint32(65536), int64(0))
	f.Add([]byte{}, uint32(65537), int64(0))
	f.Add([]byte("x\ny\n"), uint32(maxLine-1), int64(0))
	f.Add([]byte("x\ny\n"), uint32(maxLine), int64(0))
	f.Add([]byte("x\ny\n"), uint32(maxLine+10), int64(0))
	f.Add([]byte("x\ny\n"), uint32(maxLine+63), int64(0))
	f.Add(lineOf(64<<10), uint32(0), int64(0))
	f.Add(lineOf(64<<10+1), uint32(0), int64(0))
	f.Add(lineOf(maxLine), uint32(0), int64(0))
	f.Add(lineOf(maxLine+1), uint32(0), int64(0))

	f.Fuzz(func(t *testing.T, data []byte, pad uint32, start int64) {
		// A pad line in the middle reaches the long-line paths without needing
		// a huge seed.
		padLen := int(pad % uint32(maxLine+64))
		padLine := bytes.Repeat([]byte("p"), padLen)
		padLine = append(padLine, '\n')
		mid := len(data) / 2
		input := make([]byte, 0, len(data)+len(padLine))
		input = append(input, data[:mid]...)
		input = append(input, padLine...)
		input = append(input, data[mid:]...)

		type scanned struct {
			off, end int64
			line     []byte
		}
		var got []scanned
		err := scanLines(bytes.NewReader(input), start, func(off, end int64, line []byte) error {
			var cp []byte
			if line != nil {
				cp = append([]byte(nil), line...)
			}
			got = append(got, scanned{off, end, cp})
			return nil
		})
		if err != nil {
			t.Fatalf("scanLines: %v", err)
		}

		// The calls cover the input exactly: no gap, no overlap, no short tail.
		prev := start
		for i, s := range got {
			if s.off != prev {
				t.Fatalf("line %d starts at %d, previous ended at %d", i, s.off, prev)
			}
			if s.end <= s.off {
				t.Fatalf("line %d has off %d, end %d", i, s.off, s.end)
			}
			relStart, relEnd := s.off-start, s.end-start
			if relStart < 0 || relEnd > int64(len(input)) || relStart >= relEnd {
				t.Fatalf("line %d at [%d,%d) outside input of %d bytes", i, relStart, relEnd, len(input))
			}
			want := input[int(relStart):int(relEnd)]
			if s.line == nil {
				if len(want) <= maxLine {
					t.Fatalf("line %d of %d bytes passed as nil, maxLine is %d", i, len(want), maxLine)
				}
			} else if !bytes.Equal(s.line, want) {
				t.Fatalf("line %d = %q, want %q", i, s.line, want)
			}
			// A line ends at its first newline; only the last may lack one.
			if nl := bytes.IndexByte(want, '\n'); nl >= 0 && nl != len(want)-1 {
				t.Fatalf("line %d has a newline at %d of %d bytes", i, nl, len(want))
			}
			if i != len(got)-1 && want[len(want)-1] != '\n' {
				t.Fatalf("line %d (not the last) does not end in a newline", i)
			}
			prev = s.end
		}
		if wantEnd := start + int64(len(input)); prev != wantEnd {
			t.Fatalf("scan ended at %d, want %d", prev, wantEnd)
		}

		// An error from the callback stops the scan and comes back unchanged.
		if len(got) > 0 {
			stopAt := int(pad % uint32(len(got)))
			sentinel := errors.New("fzStore stop")
			calls := 0
			err := scanLines(bytes.NewReader(input), start, func(off, end int64, line []byte) error {
				if calls == stopAt {
					calls++
					return sentinel
				}
				calls++
				return nil
			})
			if err != sentinel {
				t.Fatalf("callback error %v came back as %v", sentinel, err)
			}
			if calls != stopAt+1 {
				t.Fatalf("callback ran %d times after stopping at %d", calls, stopAt)
			}
		}
	})
}

// FuzzOpenReceipts checks what a receipts file from disk adds up to. The file
// can hold bytes any writer left there: blank lines, junk, a cut-short line, a
// line over maxLine, or the same receipt twice.
func FuzzOpenReceipts(f *testing.F) {
	f.Add([]byte{}, uint8(0))
	f.Add([]byte{}, uint8(7))
	f.Add([]byte{}, uint8(80)) // one duplicate line among five, left uncompacted
	f.Add([]byte{}, uint8(192))
	f.Add([]byte{}, uint8(255))
	f.Add([]byte("not json\n"), uint8(0))
	f.Add([]byte("not json\n\n"), uint8(7))
	f.Add([]byte("\n"), uint8(80))
	f.Add([]byte(`{"total":{"credits":3}}`), uint8(3))
	f.Add([]byte(`{"receipt":{"job":"cut sho`), uint8(5))
	// A receipt with the right numbers that nobody signed must not count.
	forged, _ := json.Marshal(SignedReceipt{Receipt: Receipt{Job: "forged", Model: "m", Client: fzStoreClient.id,
		Server: fzStoreServer.id, Prompt: 4, Completion: 1, Credits: Price(4, 1), Output: "x", TS: time.Now().Unix()}})
	f.Add(forged, uint8(80))
	f.Add([]byte(`{"total":{"server":"x","credits":3,"jobs":1}}`), uint8(80))
	f.Add(bytes.Repeat([]byte("x"), maxLine+10), uint8(4))
	f.Add(bytes.Repeat([]byte("x"), 64<<10), uint8(9))

	f.Fuzz(func(t *testing.T, data []byte, pick uint8) {
		// data is written raw as lines of its own. A folded total line adds to a
		// server's tally, which this file does not model, so such inputs are
		// not in this target's domain.
		for _, line := range bytes.Split(data, []byte("\n")) {
			var fl fileLine
			if json.Unmarshal(line, &fl) == nil && fl.Total != nil {
				t.Skip("data holds a folded total line")
			}
		}

		now := time.Now().Unix()
		const poolSize = 8
		pool := make([]SignedReceipt, poolSize)
		raw := make([][]byte, poolSize)
		for i := range pool {
			pool[i] = forge(t, fzStoreClient.k, fzStoreServer.k, Receipt{
				Job: "job-" + string(rune('0'+i)), Model: "m",
				Client: fzStoreClient.id, Server: fzStoreServer.id,
				Prompt: 4, Completion: int64(i + 1), Credits: Price(4, int64(i+1)), Output: "x", TS: now,
			})
			line, err := json.Marshal(pool[i])
			if err != nil {
				t.Fatalf("marshal receipt: %v", err)
			}
			raw[i] = line
		}

		// pick chooses how many receipts are written, in what order, and which
		// repeat; data sits at a position pick also chooses.
		n := 2 + int(pick%7)
		first := int(pick & 7)
		stride := int((pick >> 3) & 7)
		var buf bytes.Buffer
		chosen := make([]int, n)
		dataAt := int(pick) % (n + 1)
		for i := 0; i < n; i++ {
			if i == dataAt && len(data) > 0 {
				buf.Write(data)
				buf.WriteByte('\n')
			}
			idx := (first + i*stride) % poolSize
			chosen[i] = idx
			buf.Write(raw[idx])
			buf.WriteByte('\n')
		}
		if dataAt == n && len(data) > 0 {
			buf.Write(data)
			buf.WriteByte('\n')
		}
		content := buf.Bytes()

		// The tally expected from the file as written: each distinct valid
		// receipt counts once, whatever else the file holds.
		want := map[string]ServerCredits{}
		seenJob := map[string]bool{}
		for _, line := range bytes.Split(content, []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var fl fileLine
			if json.Unmarshal(line, &fl) != nil || fl.Total != nil {
				continue
			}
			sr := fl.SignedReceipt
			if !sr.Valid() || seenJob[sr.Receipt.Job] {
				continue
			}
			seenJob[sr.Receipt.Job] = true
			st := want[sr.Receipt.Server]
			st.Credits += sr.Receipt.Credits
			st.Jobs++
			want[sr.Receipt.Server] = st
		}

		path := filepath.Join(t.TempDir(), "receipts.jsonl")
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatalf("write receipts file: %v", err)
		}
		rs, err := Open(path, fzStoreClient.k, fzStoreServerPeer, nil)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(rs.Close)
		if got := rs.Tally(); !reflect.DeepEqual(got, want) {
			t.Fatalf("Tally() = %+v, want %+v", got, want)
		}

		// All and Stream hand out the raw lines the file holds, duplicates and
		// bad signatures included when the file was not compacted. A receiver
		// verifies each one and dedupes by job, so the valid receipts in All
		// must be exactly the distinct valid receipts in the file: nothing lost,
		// nothing invented.
		gotJobs := map[string]bool{}
		for _, sr := range rs.All() {
			if sr.Valid() {
				gotJobs[sr.Receipt.Job] = true
			}
		}
		if !reflect.DeepEqual(gotJobs, seenJob) {
			t.Fatalf("valid job ids in All() = %v, want %v", gotJobs, seenJob)
		}

		// Stream from the start without limits sends only lines the file holds
		// after Open, and ends at End.
		end, id := rs.End()
		var emitted [][]byte
		cur, more, err := rs.Stream(0, rs.StoreID(), math.MaxInt, math.MaxInt64, func(line []byte) error {
			emitted = append(emitted, append([]byte(nil), line...))
			return nil
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if more {
			t.Fatalf("Stream reported more with an unlimited limit")
		}
		if cur != end || id != rs.StoreID() {
			t.Fatalf("Stream ended at %d (%q), End() is %d (%q)", cur, rs.StoreID(), end, id)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read file after Open: %v", err)
		}
		var fileLines [][]byte
		for _, l := range bytes.SplitAfter(after, []byte("\n")) {
			if len(l) > 0 {
				fileLines = append(fileLines, l)
			}
		}
		for _, line := range emitted {
			found := false
			for _, l := range fileLines {
				if bytes.Equal(line, l) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("Stream emitted %q, which is not a line of the file after Open", line)
			}
		}

		// Add of a receipt already in the file is refused.
		if rs.Add(pool[chosen[0]]) {
			t.Fatalf("Add accepted receipt %q, already in the file", pool[chosen[0]].Receipt.Job)
		}

		// A receipt added after Open is there after Close and Open again.
		added := forge(t, fzStoreClient.k, fzStoreServer.k, Receipt{
			Job: "job-added", Model: "m", Client: fzStoreClient.id, Server: fzStoreServer.id,
			Prompt: 4, Completion: 5, Credits: Price(4, 5), Output: "x", TS: now,
		})
		if !rs.Add(added) {
			t.Fatal("Add refused a new valid receipt")
		}
		rs.Close()
		again, err := Open(path, fzStoreClient.k, fzStoreServerPeer, nil)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		t.Cleanup(again.Close)
		gotTally, wantTally := again.Tally()[fzStoreServer.id], want[fzStoreServer.id]
		if gotTally.Jobs != wantTally.Jobs+1 || gotTally.Credits != wantTally.Credits+added.Receipt.Credits {
			t.Fatalf("after reopen tally %+v, want %+v plus one job", gotTally, wantTally)
		}
		found := false
		for _, sr := range again.All() {
			if sr.Receipt.Job == added.Receipt.Job {
				found = true
			}
		}
		if !found {
			t.Fatal("receipt added before Close is missing after reopen")
		}
	})
}
