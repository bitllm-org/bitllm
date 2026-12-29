package quota

import (
	"path/filepath"
	"testing"
	"time"
)

// A clock that ran some hours ahead (a PC whose hardware clock holds local time)
// showed tomorrow; NTP then sets it right. What was used must not count against
// both today and the whole of tomorrow.
func TestClockSetRightAcrossMidnight(t *testing.T) {
	q := Open(filepath.Join(t.TempDir(), "q.json"))
	defer q.Close()
	noon := time.Now().UTC().Truncate(24 * time.Hour).Add(20 * time.Hour)
	q.Add("a", 100, noon.Add(8*time.Hour)) // wrong clock: 04:00 tomorrow
	q.Used("a", noon)                      // set right: 20:00 today
	q.Add("a", 60, noon.Add(time.Hour))    // really today
	tomorrow := noon.Add(12 * time.Hour)
	if u := q.Used("a", tomorrow); u != 0 {
		t.Fatalf("a new UTC day starts with %d credits used", u)
	}
}
