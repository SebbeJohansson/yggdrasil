package sindri

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestShotsSince(t *testing.T) {
	dir := t.TempDir()
	if shotsSince(dir, 1) {
		t.Error("an empty folder has pictures")
	}
	shot := filepath.Join(dir, "home-desktop.png")
	if err := os.WriteFile(shot, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(shot, old, old)
	if shotsSince(dir, time.Now().Unix()) {
		t.Error("a picture older than the commit counts")
	}
	if !shotsSince(dir, old.Unix()) {
		t.Error("a picture of the commit does not count")
	}
	if shotsSince(dir, 0) {
		t.Error("an unknown commit time counts")
	}
}

func TestTurnStart(t *testing.T) {
	a := &Agent{}
	if turnStart(a) != 0 {
		t.Error("a turn without a prompt has a start")
	}
	a.Log = []LogEntry{{At: 1_000_000, Kind: "prompt"}, {At: 2_000_000, Kind: "prompt"}, {At: 3_000_000, Kind: "text"}, {At: 4_000_000, Kind: "tool"}}
	if got := turnStart(a); got != 2_000 {
		t.Errorf("turn started at %d, want the last prompt 2000", got)
	}
}
