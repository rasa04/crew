package storetest

import (
	"sync"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/flow"
)

// Every test binary of cli and api, and each daemon one starts, installs the plugin into one folder of the machine,
// with the tests of other worktrees beside them. A daemon reading its flow in that moment must not find it empty: it
// would run its whole test without a track.
func TestInstallAgainNeverShowsAnEmptyFlow(t *testing.T) {
	cfg := t.TempDir()
	if err := Install(cfg); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					Install(cfg)
				}
			}
		})
	}
	n := 0
	for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); n++ {
		if got := len(flow.Load(cfg).Track); got != len(Track) {
			close(stop)
			wg.Wait()
			t.Fatalf("read %d: a track of %d steps, not %d", n, got, len(Track))
		}
	}
	close(stop)
	wg.Wait()
}
