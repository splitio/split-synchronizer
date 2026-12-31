package optimized

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
)

func TestMySegmentsV2(t *testing.T) {
	storage := NewMySegmentsCache()

	storage.Update("one", set.NewSet("test"), set.NewSet())
	storage.Update("two", set.NewSet("test"), set.NewSet())
	storage.Update("three", set.NewSet("test"), set.NewSet())
	storage.Update("three", set.NewSet("test"), set.NewSet())

	segments := storage.SegmentsForUser("test")
	if len(segments) != 3 {
		t.Error("It should have 3 segments")
	}

	if len(storage.SegmentsForUser("nonexistent")) != 0 {
		t.Error("It should be empty")
	}

	storage.Update("two", set.NewSet(), set.NewSet("test"))
	segments = storage.SegmentsForUser("test")
	if len(segments) != 2 {
		t.Error("It should have 2 segments")
	}

	storage.Update("three", set.NewSet(), set.NewSet("test"))
	segments = storage.SegmentsForUser("test")
	if len(segments) != 1 {
		t.Error("It should have 1 segments")
	}

	storage.Update("nonexistent", set.NewSet(), set.NewSet("test"))
	segments = storage.SegmentsForUser("test")
	if len(segments) != 1 {
		t.Error("It should have 1 segments")
	}

	storage.Update("one", set.NewSet(), set.NewSet("test"))
	segments = storage.SegmentsForUser("test")
	if len(segments) != 0 {
		t.Error("It should be empty")
	}

	storage.Update("one", set.NewSet(), set.NewSet("nonexistent"))
}

func TestMySegmentsAddWinsWhenInBothLists(t *testing.T) {
	storage := NewMySegmentsCache()
	storage.Update("one", set.NewSet("test"), set.NewSet())

	storage.Update("one", set.NewSet("test"), set.NewSet("test"))
	segments := storage.SegmentsForUser("test")
	if len(segments) != 1 || segments[0] != "one" {
		t.Error("key in both lists should keep the segment (add wins)")
	}
}

func TestMySegmentsAddOnly(t *testing.T) {
	storage := NewMySegmentsCache()
	storage.Update("one", set.NewSet("test"), set.NewSet())

	segments := storage.SegmentsForUser("test")
	if len(segments) != 1 || segments[0] != "one" {
		t.Error("key should have the segment after add")
	}
}

func TestMySegmentsRemoveOnly(t *testing.T) {
	storage := NewMySegmentsCache()
	storage.Update("one", set.NewSet("test"), set.NewSet())
	storage.Update("one", set.NewSet(), set.NewSet("test"))

	if len(storage.SegmentsForUser("test")) != 0 {
		t.Error("key should not have the segment after remove")
	}
}

func TestMySegmentsReplaceIsAtomicAndScoped(t *testing.T) {
	storage := NewMySegmentsCache()
	if err := storage.Update("one", set.NewSet("u1", "u2"), set.NewSet()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := storage.Update("two", set.NewSet("u1"), set.NewSet()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := storage.Replace("one", set.NewSet("u2", "u3")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if segments := storage.SegmentsForUser("u1"); len(segments) != 1 || segments[0] != "two" {
		t.Errorf("u1 must keep only the other segment, got %v", segments)
	}
	if segments := storage.SegmentsForUser("u2"); len(segments) != 1 || segments[0] != "one" {
		t.Errorf("u2 must keep the replaced segment, got %v", segments)
	}
	if segments := storage.SegmentsForUser("u3"); len(segments) != 1 || segments[0] != "one" {
		t.Errorf("u3 must be added to the replaced segment, got %v", segments)
	}
	if count := storage.KeyCount(); count != 3 {
		t.Errorf("expected 3 keys with memberships, got %d", count)
	}

	if err := storage.Replace("one", set.NewSet()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if segments := storage.SegmentsForUser("u2"); len(segments) != 0 {
		t.Errorf("empty replacement must remove the segment, got %v", segments)
	}
	if segments := storage.SegmentsForUser("u1"); len(segments) != 1 || segments[0] != "two" {
		t.Errorf("empty replacement must keep other segments, got %v", segments)
	}
}

func TestMySegmentsReplaceConcurrentReadersSeeWholeGeneration(t *testing.T) {
	storage := NewMySegmentsCache()
	if err := storage.Update("two", set.NewSet("c1"), set.NewSet()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	generationA := set.NewSet("c1", "c2", "a1", "a2")
	generationB := set.NewSet("c1", "c2", "b1", "b2")
	if err := storage.Replace("one", generationA); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	done := make(chan struct{})
	var readers sync.WaitGroup
	for r := 0; r < 4; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				for _, key := range []string{"c1", "c2"} {
					segments := storage.SegmentsForUser(key)
					if !slices.Contains(segments, "one") {
						t.Errorf("key %s lost segment one during replace, got %v", key, segments)
					}
				}
				if segments := storage.SegmentsForUser("c1"); !slices.Contains(segments, "two") {
					t.Errorf("replace of one must not drop segment two, got %v", segments)
				}
				for _, key := range []string{"a1", "b1"} {
					if segments := storage.SegmentsForUser(key); len(segments) > 1 || (len(segments) == 1 && segments[0] != "one") {
						t.Errorf("key %s must only ever belong to one, got %v", key, segments)
					}
				}
			}
		}()
	}

	for i := 0; i < 500; i++ {
		generation := generationB
		if i%2 == 0 {
			generation = generationA
		}
		if err := storage.Replace("one", generation); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}
	close(done)
	readers.Wait()
}

func TestMySegmentsReplaceReportsInvalidKeysAndAppliesValidMembership(t *testing.T) {
	storage := NewMySegmentsCache()
	if err := storage.Update("one", set.NewSet("old"), set.NewSet()); err != nil {
		t.Fatalf("seed segment one: %v", err)
	}
	if err := storage.Update("two", set.NewSet("old"), set.NewSet()); err != nil {
		t.Fatalf("seed segment two: %v", err)
	}

	err := storage.Replace("one", set.NewSet("new", 42))
	if err == nil || !strings.Contains(err.Error(), "int::42") {
		t.Fatalf("Replace error = %v, want the invalid key type and value", err)
	}
	if segments := storage.SegmentsForUser("new"); len(segments) != 1 || segments[0] != "one" {
		t.Errorf("valid keys in the replacement must be applied, got %v", segments)
	}
	if segments := storage.SegmentsForUser("old"); len(segments) != 1 || segments[0] != "two" {
		t.Errorf("replacement must remove only segment one from old keys, got %v", segments)
	}
	if count := storage.KeyCount(); count != 2 {
		t.Errorf("invalid input must not create a membership, key count = %d, want 2", count)
	}
}
