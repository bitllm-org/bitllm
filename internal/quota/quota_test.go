package quota

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReserveSettleAndReload(t *testing.T) {
	path := t.TempDir() + "/quota.json"
	now := time.Now()
	q := Open(path)
	took, ok := q.Take("alice", 60, 100, now)
	if !ok || took != 60 {
		t.Fatalf("take = %d %v, want 60 true", took, ok)
	}
	if took, ok := q.Take("alice", 60, 100, now); !ok || took != 40 {
		t.Fatalf("second take = %d %v, want the 40 left", took, ok)
	}
	if _, ok := q.Take("alice", 10, 100, now); ok {
		t.Fatal("reserved past the limit")
	}
	q.Settle("alice", 60, 10, now)
	if got := q.Used("alice", now); got != 10 {
		t.Fatalf("used = %d, want 10", got)
	}
	if got := q.Room("alice", 100, now); got != 50 {
		t.Fatalf("room = %d, want 50 (100 - 10 used - 40 reserved)", got)
	}

	// Only served credits are on disk; a restart starts with no reservations.
	if err := q.Flush(); err != nil {
		t.Fatal(err)
	}
	again := Open(path)
	if got := again.Used("alice", now); got != 10 {
		t.Fatalf("after reload: used = %d, want 10", got)
	}
	if got := again.Room("alice", 100, now); got != 90 {
		t.Fatalf("after reload: room = %d, want 90", got)
	}
}

func TestDayRollover(t *testing.T) {
	q := Open(t.TempDir() + "/quota.json")
	today := time.Now()
	q.Add("alice", 25, today)
	if got := q.Used("alice", today); got != 25 {
		t.Fatalf("used = %d, want 25", got)
	}
	tomorrow := today.Add(24 * time.Hour)
	if got := q.Used("alice", tomorrow); got != 0 {
		t.Fatalf("used tomorrow = %d, want 0", got)
	}
	if got := q.Room("alice", 100, tomorrow); got != 100 {
		t.Fatalf("room tomorrow = %d, want 100", got)
	}
}

func TestManySettlesAreOneWrite(t *testing.T) {
	path := t.TempDir() + "/quota.json"
	q := Open(path)
	now := time.Now()
	for range 1000 {
		q.Add("alice", 1, now)
	}
	if got := q.save.Writes(); got != 0 {
		t.Fatalf("%d writes before the flush", got)
	}
	if err := q.Close(); err != nil || q.save.Writes() != 1 {
		t.Fatalf("close: %v, %d writes", err, q.save.Writes())
	}
	if got := Open(path).Used("alice", now); got != 1000 {
		t.Fatalf("after reload: used = %d", got)
	}
}

func TestBadFileDoesNotStopTheNode(t *testing.T) {
	path := t.TempDir() + "/quota.json"
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Open(path).Used("alice", time.Now()); got != 0 {
		t.Fatalf("used = %d", got)
	}
}

func TestUnlimitedRoomAndEmptyKey(t *testing.T) {
	q := Open(t.TempDir() + "/quota.json")
	now := time.Now()
	for _, limit := range []int64{0, -10} {
		if got := q.Room("alice", limit, now); got != 1<<62 {
			t.Fatalf("room with limit %d = %d, want %d", limit, got, int64(1<<62))
		}
		if took, ok := q.Take("alice", 60, limit, now); took != 0 || !ok {
			t.Fatalf("take with limit %d = %d %v, want 0 true", limit, took, ok)
		}
	}
	if got := q.Room("alice", 100, now); got != 100 {
		t.Fatalf("room after unlimited take = %d, want 100 (nothing reserved)", got)
	}
	// Credits served still do not shrink an unlimited room.
	q.Add("alice", 500, now)
	if got := q.Room("alice", 0, now); got != 1<<62 {
		t.Fatalf("unlimited room after use = %d, want %d", got, int64(1<<62))
	}

	// An empty key is admitted with nothing reserved and nothing served.
	if took, ok := q.Take("", 60, 100, now); took != 0 || !ok {
		t.Fatalf("take with empty key = %d %v, want 0 true", took, ok)
	}
	q.Drop("", 30, now)
	q.Add("", 60, now)
	if got := q.Room("", 100, now); got != 100 {
		t.Fatalf("room for empty key = %d, want 100", got)
	}
	if got := q.Used("", now); got != 0 {
		t.Fatalf("used for empty key = %d, want 0", got)
	}
	if err := q.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := q.save.Writes(); got != 1 {
		t.Fatalf("writes = %d, want 1 (only alice's add is saved)", got)
	}
}

func TestDropReleasesReservation(t *testing.T) {
	q := Open(t.TempDir() + "/quota.json")
	now := time.Now()
	if took, ok := q.Take("alice", 70, 100, now); !ok || took != 70 {
		t.Fatalf("take = %d %v, want 70 true", took, ok)
	}
	q.Drop("alice", 50, now)
	if got := q.Room("alice", 100, now); got != 80 {
		t.Fatalf("room after drop = %d, want 80 (100 - 20 reserved)", got)
	}
	// Dropping more than was reserved stops at zero instead of adding room.
	q.Drop("alice", 100, now)
	if got := q.Room("alice", 100, now); got != 100 {
		t.Fatalf("room after over-drop = %d, want 100", got)
	}
	// A drop for an empty key, a key with no reservation, or a non-positive
	// amount changes nothing.
	q.Drop("alice", 30, now)
	q.Drop("alice", 0, now)
	q.Drop("alice", -30, now)
	q.Drop("bob", 30, now)
	if got := q.Room("alice", 100, now); got != 100 {
		t.Fatalf("room after no-op drops = %d, want 100", got)
	}
	if got := q.Room("bob", 100, now); got != 100 {
		t.Fatalf("room for bob = %d, want 100", got)
	}
}

func TestDropAfterRollover(t *testing.T) {
	q := Open(t.TempDir() + "/quota.json")
	now := time.Now()
	q.Take("alice", 60, 100, now)
	tomorrow := now.Add(24 * time.Hour)
	// The new day starts empty, so the drop has nothing to give back.
	q.Drop("alice", 60, tomorrow)
	if got := q.Used("alice", tomorrow); got != 0 {
		t.Fatalf("used tomorrow = %d, want 0", got)
	}
	if got := q.Room("alice", 100, tomorrow); got != 100 {
		t.Fatalf("room tomorrow = %d, want 100", got)
	}
}

func TestTakeClampsToRoom(t *testing.T) {
	q := Open(t.TempDir() + "/quota.json")
	now := time.Now()
	q.Add("alice", 30, now)
	if took, ok := q.Take("alice", 90, 100, now); !ok || took != 70 {
		t.Fatalf("take = %d %v, want the 70 left", took, ok)
	}
	if took, ok := q.Take("alice", 10, 100, now); ok || took != 0 {
		t.Fatalf("take past the limit = %d %v, want 0 false", took, ok)
	}

	// A negative or zero request still passes while the day has room, but
	// reserves nothing.
	if took, ok := q.Take("bob", -5, 100, now); !ok || took != 0 {
		t.Fatalf("negative take = %d %v, want 0 true", took, ok)
	}
	if took, ok := q.Take("bob", 0, 100, now); !ok || took != 0 {
		t.Fatalf("zero take = %d %v, want 0 true", took, ok)
	}
	if got := q.Room("bob", 100, now); got != 100 {
		t.Fatalf("room for bob = %d, want 100 (nothing reserved)", got)
	}

	// Once usage is already over the limit, nothing is admitted.
	q.Add("carol", 120, now)
	if took, ok := q.Take("carol", 1, 100, now); ok || took != 0 {
		t.Fatalf("take over the limit = %d %v, want 0 false", took, ok)
	}
}

func TestSettleClampsReservationAndRolls(t *testing.T) {
	q := Open(t.TempDir() + "/quota.json")
	now := time.Now()
	q.Take("alice", 40, 100, now)
	// Settling more than was reserved gives back only what is held.
	q.Settle("alice", 60, 10, now)
	if got := q.Room("alice", 100, now); got != 90 {
		t.Fatalf("room = %d, want 90 (100 - 10 used)", got)
	}
	// A second settle does not push the reservation below zero.
	q.Settle("alice", 60, 5, now)
	if got := q.Room("alice", 100, now); got != 85 {
		t.Fatalf("room = %d, want 85", got)
	}

	// Settling on a later day drops the earlier day's counts, gives
	// back the reservation, and charges only the new day.
	tomorrow := now.Add(24 * time.Hour)
	q.Settle("alice", 40, 7, tomorrow)
	if got := q.Used("alice", tomorrow); got != 7 {
		t.Fatalf("used tomorrow = %d, want 7", got)
	}
	if got := q.Room("alice", 100, tomorrow); got != 93 {
		t.Fatalf("room tomorrow = %d, want 93 (reservation given back)", got)
	}
}

func TestRolloverKeepsReservations(t *testing.T) {
	q := Open(t.TempDir() + "/quota.json")
	now := time.Now()
	q.Take("alice", 60, 100, now)
	q.Add("alice", 20, now)
	if got := q.Room("alice", 100, now); got != 20 {
		t.Fatalf("room = %d, want 20", got)
	}
	tomorrow := now.Add(24 * time.Hour)
	if got := q.Room("alice", 100, tomorrow); got != 40 {
		t.Fatalf("room tomorrow = %d, want 100 less the 60 still reserved", got)
	}
	if got := q.Used("alice", tomorrow); got != 0 {
		t.Fatalf("used tomorrow = %d, want 0", got)
	}
	// Asking about the old day again rolls back to it, without what was used.
	if got := q.Room("alice", 100, now); got != 40 {
		t.Fatalf("room on old day after roll = %d, want 40", got)
	}
	if got := q.Used("alice", now); got != 0 {
		t.Fatalf("used on old day after roll = %d, want 0", got)
	}
}

func TestOpenDropsOtherDays(t *testing.T) {
	path := t.TempDir() + "/quota.json"
	now := time.Now()
	write := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	old, err := json.Marshal(fileQuota{Day: utcDay(now) - 1, Used: map[string]int64{"alice": 42}})
	if err != nil {
		t.Fatal(err)
	}
	write(old)
	if got := Open(path).Used("alice", now); got != 0 {
		t.Fatalf("used from yesterday = %d, want 0", got)
	}

	// Today's day with no used map also starts empty.
	write([]byte(`{"day":` + strconv.FormatInt(utcDay(now), 10) + `}`))
	if got := Open(path).Used("alice", now); got != 0 {
		t.Fatalf("used with a missing map = %d, want 0", got)
	}

	// Today's counts load.
	today, err := json.Marshal(fileQuota{Day: utcDay(now), Used: map[string]int64{"alice": 42}})
	if err != nil {
		t.Fatal(err)
	}
	write(today)
	if got := Open(path).Used("alice", now); got != 42 {
		t.Fatalf("used today = %d, want 42", got)
	}
	if got := Open(path).Room("alice", 100, now); got != 58 {
		t.Fatalf("room today = %d, want 58", got)
	}
}

func TestConcurrentTakeAdmitsUpToLimit(t *testing.T) {
	q := Open(t.TempDir() + "/quota.json")
	now := time.Now()
	var wg sync.WaitGroup
	var admitted atomic.Int64
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if took, ok := q.Take("alice", 10, 100, now); ok {
				admitted.Add(took)
			}
		}()
	}
	wg.Wait()
	if got := admitted.Load(); got != 100 {
		t.Fatalf("admitted = %d, want exactly 100", got)
	}
	if got := q.Room("alice", 100, now); got != 0 {
		t.Fatalf("room = %d, want 0", got)
	}
}

func TestFlushErrorKeepsChangesForRetry(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/sub/quota.json"
	q := Open(path)
	now := time.Now()
	q.Add("alice", 5, now)
	if err := q.Flush(); err == nil {
		t.Fatal("flush into a missing directory succeeded, want an error")
	}
	if err := os.Mkdir(dir+"/sub", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := q.Flush(); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	if got := Open(path).Used("alice", now); got != 5 {
		t.Fatalf("after reload: used = %d, want 5", got)
	}
}

// A job that runs over midnight gives back its own reservation, not one that a
// job of the new day holds.
func TestReservationOverMidnight(t *testing.T) {
	q := Open(filepath.Join(t.TempDir(), "quota.json"))
	defer q.Close()
	eve := time.Date(2026, 12, 21, 23, 59, 0, 0, time.UTC)
	day := eve.Add(2 * time.Minute)
	q.Take("a", 60, 100, eve)
	if got, ok := q.Take("a", 30, 100, day); !ok || got != 30 {
		t.Fatalf("took %d, %v on the new day", got, ok)
	}
	q.Settle("a", 60, 10, day) // the old job ends
	if room := q.Room("a", 100, day); room != 60 {
		t.Fatalf("room %d, want 100 less 10 used and 30 still reserved", room)
	}
	q.Drop("a", 30, day)
	if len(q.reserved) != 0 {
		t.Fatalf("left over: %v", q.reserved)
	}
}
