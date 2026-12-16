package optimized

import (
	"testing"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
)

func TestReplaceSegmentMembershipPreservesOtherSegments(t *testing.T) {
	cache := NewMySegmentsCache()
	cache.Update("other", set.NewSet("old"), set.NewSet())
	cache.Update("replace", set.NewSet("old"), set.NewSet())

	if err := cache.Replace("replace", set.NewSet("new")); err != nil {
		t.Fatal("valid replacement must succeed: ", err)
	}
	segments := cache.SegmentsForUser("old")
	if len(segments) != 1 || segments[0] != "other" {
		t.Fatal("replacement must preserve other segments and remove only the replaced one: ", segments)
	}
	segments = cache.SegmentsForUser("new")
	if len(segments) != 1 || segments[0] != "replace" {
		t.Fatal("replacement must add the new membership: ", segments)
	}
	if err := cache.Replace("replace", set.NewSet(42)); err == nil {
		t.Fatal("a non-string active key must be rejected")
	}
}
