package storage

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestTillCapsApply(t *testing.T) {
	var c tillCaps
	assert.Equal(t, int64(9), c.apply("a", 9, 5), "no ceiling leaves the till")

	c.set("a", 7)
	assert.Equal(t, int64(7), c.apply("a", 9, 5), "till above the ceiling is capped")
	assert.Equal(t, int64(6), c.apply("a", 6, 5), "till below the ceiling is kept")
	assert.Equal(t, int64(8), c.apply("a", 9, 8), "never below since")
	assert.Equal(t, int64(9), c.apply("b", 9, 5), "other keys are not capped")

	c.lift()
	assert.Equal(t, int64(9), c.apply("a", 9, 5), "lifted")
}

func TestRestoreCapActiveAndLiftRace(t *testing.T) {
	splits := &ProxySplitStorageImpl{}
	rbs := &ProxyRuleBasedSegmentsStorageImpl{}
	segments := &ProxySegmentStorageImpl{}

	assert.False(t, splits.RestoreCapActive(), "flags start without a restore cap")
	assert.False(t, rbs.RestoreCapActive(), "rule-based segments start without a restore cap")
	assert.False(t, segments.RestoreCapActive(), "regular segments start without a restore cap")

	splits.CapServedTill(10)
	rbs.CapServedTill(20)
	segments.CapServedTill("first", 30)
	segments.CapServedTill("second", 40)

	assert.True(t, splits.RestoreCapActive(), "an installed flag cap is active")
	assert.True(t, rbs.RestoreCapActive(), "an installed rule-based segment cap is active")
	assert.True(t, segments.RestoreCapActive(), "installed regular segment caps are active")

	const iterations = 1000
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			splits.CapServedTill(int64(i))
			splits.LiftServedTillCap()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			segments.CapServedTill("changing", int64(i))
			segments.LiftServedTillCaps()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			rbs.CapServedTill(int64(i))
		}
	}()

	falseAllClear := make(chan string, 1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			_ = splits.RestoreCapActive()
			_ = segments.RestoreCapActive()
			if !rbs.RestoreCapActive() {
				select {
				case falseAllClear <- "rule-based segment cap was reported inactive while continuously installed":
				default:
				}
				return
			}
		}
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for concurrent restore cap transitions")
	}
	select {
	case message := <-falseAllClear:
		t.Error(message)
	default:
	}

	splits.CapServedTill(50)
	segments.CapServedTill("last", 60)
	assert.True(t, splits.RestoreCapActive(), "a flag cap installed after concurrent lifts is active")
	assert.True(t, rbs.RestoreCapActive(), "the continuously installed rule-based segment cap remains active")
	assert.True(t, segments.RestoreCapActive(), "a regular segment cap installed after concurrent lifts is active")

	splits.LiftServedTillCap()
	rbs.LiftServedTillCap()
	segments.LiftServedTillCaps()
	assert.False(t, splits.RestoreCapActive(), "lifting clears the flag restore cap")
	assert.False(t, rbs.RestoreCapActive(), "lifting clears the rule-based segment restore cap")
	assert.False(t, segments.RestoreCapActive(), "lifting clears every regular segment restore cap")
}
