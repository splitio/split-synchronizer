package optimized

import (
	"errors"
	"math/rand"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	bolt "go.etcd.io/bbolt"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
)

func TestHistoricSplitStorage(t *testing.T) {
	var historic HistoricChangesImpl
	historic.Update([]dtos.SplitDTO{
		{Name: "f1", Sets: []string{"s1", "s2"}, Status: "ACTIVE", ChangeNumber: 1, TrafficTypeName: "tt1"},
	}, []dtos.SplitDTO{}, 1)
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 1},
		},
		historic.GetUpdatedSince(-1, nil))

	// process an update with no change in flagsets / split status
	// - fetching from -1 && 1 should return the same paylaod as before with only `lastUpdated` bumped to 2
	// - fetching from 2 should return empty
	historic.Update([]dtos.SplitDTO{
		{Name: "f1", Sets: []string{"s1", "s2"}, Status: "ACTIVE", ChangeNumber: 2, TrafficTypeName: "tt1"},
	}, []dtos.SplitDTO{}, 1)

	// no filter
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
		},
		historic.GetUpdatedSince(-1, nil))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
		},
		historic.GetUpdatedSince(1, nil))
	assert.Equal(t, []FeatureView{}, historic.GetUpdatedSince(2, nil))

	// filter by s1
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
		},
		historic.GetUpdatedSince(-1, []string{"s1"}))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
		},
		historic.GetUpdatedSince(1, []string{"s1"}))
	assert.Equal(t, []FeatureView{}, historic.GetUpdatedSince(2, []string{"s1"}))

	// filter by s2
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
		},
		historic.GetUpdatedSince(-1, []string{"s2"}))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
		},
		historic.GetUpdatedSince(1, []string{"s2"}))
	assert.Equal(t, []FeatureView{}, historic.GetUpdatedSince(2, []string{"s2"}))

	// -------------------

	// process an update with one extra split
	// - fetching from -1, & 1 should return the same payload
	// - fetching from 2 shuold only return f2
	// - fetching from 3 should return empty
	historic.Update([]dtos.SplitDTO{
		{Name: "f2", Sets: []string{"s2", "s3"}, Status: "ACTIVE", ChangeNumber: 3, TrafficTypeName: "tt1"},
	}, []dtos.SplitDTO{}, 1)

	// assert correct behaviours for CN == 1..3 and no flag sets filter
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(-1, nil))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(1, nil))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(2, nil))
	assert.Equal(t, []FeatureView{}, historic.GetUpdatedSince(3, nil))

	// filtering by s1:
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
		},
		historic.GetUpdatedSince(-1, []string{"s1"}))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
		},
		historic.GetUpdatedSince(1, []string{"s1"}))
	assert.Equal(t, []FeatureView{}, historic.GetUpdatedSince(2, []string{"s1"}))
	assert.Equal(t, []FeatureView{}, historic.GetUpdatedSince(3, []string{"s1"}))

	// filtering by s2:
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(-1, []string{"s2"}))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", true, 1}, {"s2", true, 1}}, Active: true, LastUpdated: 2},
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(1, []string{"s2"}))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(2, []string{"s2"}))
	assert.Equal(t, []FeatureView{}, historic.GetUpdatedSince(3, []string{"s2"}))

	//filtering by s3
	assert.Equal(t,
		[]FeatureView{
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(-1, []string{"s3"}))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(1, []string{"s3"}))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(2, []string{"s3"}))
	assert.Equal(t, []FeatureView{}, historic.GetUpdatedSince(3, []string{"s3"}))

	// -------------------

	// process an update that removes f1 from flagset s1
	// - fetching without a filter should remain the same
	// - fetching with filter = s1 should not return f1 in CN=-1, should return it without the flagset in greater CNs
	historic.Update([]dtos.SplitDTO{
		{Name: "f1", Sets: []string{"s2"}, Status: "ACTIVE", ChangeNumber: 4, TrafficTypeName: "tt1"},
	}, []dtos.SplitDTO{}, 1)

	assert.Equal(t,
		[]FeatureView{
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: true, LastUpdated: 3},
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", false, 4}, {"s2", true, 1}}, Active: true, LastUpdated: 4},
		},
		historic.GetUpdatedSince(-1, nil))

	// with filter = s1 (f2 never was associated with s1, f1 is no longer associated)
	assert.Equal(t,
		[]FeatureView{},
		historic.GetUpdatedSince(-1, []string{"s1"}))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", false, 4}, {"s2", true, 1}}, Active: true, LastUpdated: 4},
		},
		historic.GetUpdatedSince(1, []string{"s1"}))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", false, 4}, {"s2", true, 1}}, Active: true, LastUpdated: 4},
		},
		historic.GetUpdatedSince(2, []string{"s1"}))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", false, 4}, {"s2", true, 1}}, Active: true, LastUpdated: 4},
		},
		historic.GetUpdatedSince(3, []string{"s1"}))
	assert.Equal(t, []FeatureView{}, historic.GetUpdatedSince(4, []string{"s1"}))

	// process an update that removes f2 (archives the feature)
	// fetching from -1 should not return f2
	// fetching from any intermediate CN should return f2 as archived
	// fetching from cn=5 should return empty
	historic.Update([]dtos.SplitDTO{
		{Name: "f2", Sets: []string{"s2", "s3"}, Status: "ARCHIVED", ChangeNumber: 5, TrafficTypeName: "tt1"},
	}, []dtos.SplitDTO{}, 1)

	// without filter
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", false, 4}, {"s2", true, 1}}, Active: true, LastUpdated: 4},
		},
		historic.GetUpdatedSince(-1, nil))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", false, 4}, {"s2", true, 1}}, Active: true, LastUpdated: 4},
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: false, LastUpdated: 5},
		},
		historic.GetUpdatedSince(1, nil))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", false, 4}, {"s2", true, 1}}, Active: true, LastUpdated: 4},
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: false, LastUpdated: 5},
		},
		historic.GetUpdatedSince(2, nil))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f1", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s1", false, 4}, {"s2", true, 1}}, Active: true, LastUpdated: 4},
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: false, LastUpdated: 5},
		},
		historic.GetUpdatedSince(3, nil))
	assert.Equal(t,
		[]FeatureView{
			{Name: "f2", TrafficTypeName: "tt1", FlagSets: []FlagSetView{{"s2", true, 3}, {"s3", true, 3}}, Active: false, LastUpdated: 5},
		},
		historic.GetUpdatedSince(4, nil))
	assert.Equal(t, []FeatureView{}, historic.GetUpdatedSince(5, nil))

}

func TestHistoricReplaceHistorySortsAndDetachesViews(t *testing.T) {
	views := []FeatureView{
		{Name: "new", Active: true, LastUpdated: 20, FlagSets: []FlagSetView{{Name: "new-set", Active: true, LastUpdated: 20}}},
		{Name: "old", Active: true, LastUpdated: 10, FlagSets: []FlagSetView{{Name: "old-set", Active: true, LastUpdated: 10}}},
	}
	var historic HistoricChangesImpl
	historic.ReplaceHistory(views)

	views[0].Name = "mutated"
	views[0].FlagSets[0].Name = "mutated-set"
	exported := historic.Export()
	assert.Equal(t, []string{"old", "new"}, []string{exported[0].Name, exported[1].Name})
	assert.Equal(t, "new-set", exported[1].FlagSets[0].Name)
	initialSize := historic.SizeBytes()
	assert.Positive(t, initialSize)

	exported[1].FlagSets[0].Name = "exported-mutation"
	assert.Equal(t, "new-set", historic.GetUpdatedSince(-1, nil)[1].FlagSets[0].Name)

	withLongerName := historic.Export()
	withLongerName[0].Name += "-with-additional-name-data"
	historic.ReplaceHistory(withLongerName)
	assert.Greater(t, historic.SizeBytes(), initialSize)
}

type historyReadCountingDB struct {
	persistent.DBWrapper
	views atomic.Int64
}

func (d *historyReadCountingDB) View(fn func(*bolt.Tx) error) error {
	d.views.Add(1)
	return d.DBWrapper.View(fn)
}

func TestImmutableHistoryReadAndNoChangeShortCircuit(t *testing.T) {
	views := []FeatureView{
		{Name: "flag", Active: true, LastUpdated: 20, TrafficTypeName: "user", FlagSets: []FlagSetView{{Name: "set-z", Active: true, LastUpdated: 20}, {Name: "set-a", Active: true, LastUpdated: 20}}},
		{Name: "older", Active: true, LastUpdated: 12, TrafficTypeName: "user", FlagSets: []FlagSetView{{Name: "set-b", Active: true, LastUpdated: 12}}},
	}
	history := NewImmutableHistory(views, HistoryCursor{Cursor: 20, HistoryFloor: 10, ServedTillCap: 15, HasServedTillCap: true})
	legacy := NewHistoricSplitChanges(2)
	legacy.ReplaceHistory(history.views)
	views[0].FlagSets[0].Name = "mutated-source"

	sets := []string{"set-b", "set-a"}
	unchanged, err := history.Read(20, sets)
	if err != nil {
		t.Fatalf("reading unchanged history: %v", err)
	}
	if !unchanged.NoChange || unchanged.Till != 20 || unchanged.Cursor != 20 || len(unchanged.Views) != 0 {
		t.Fatalf("unexpected unchanged result: %+v", unchanged)
	}
	if sets[0] != "set-b" || sets[1] != "set-a" {
		t.Fatalf("read mutated caller flag sets: %v", sets)
	}
	if _, err := history.Read(9, nil); !errors.Is(err, ErrHistoryTooOld) {
		t.Fatalf("old history error = %v, want ErrHistoryTooOld", err)
	}
	parity, err := history.Read(12, nil)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, legacy.GetUpdatedSince(12, nil), parity.Views, "immutable history must exclude entries at the requested cursor")
	capped, err := history.Read(15, []string{"set-a", "set-z"})
	if err != nil {
		t.Fatal(err)
	}
	if capped.NoChange || capped.Till != 15 || len(capped.Views) != 1 || capped.Views[0].Name != "flag" {
		t.Fatalf("capped read skipped required changes: %+v", capped)
	}
	capped.Views[0].FlagSets[0].Name = "escaped"
	again, err := history.Read(15, []string{"set-a", "set-z"})
	if err != nil || again.Views[0].FlagSets[0].Name != "set-a" {
		t.Fatalf("history returned mutable views: %+v, %v", again, err)
	}

	base, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "history.db"), &bolt.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = base.Discard() }()
	counting := &historyReadCountingDB{DBWrapper: base}
	segments := persistent.NewSegmentChangesCollection(counting, logging.NewLogger(nil))
	if err := segments.Restore(persistent.SegmentChangesItem{
		Name: "segment", ChangeNumber: 20,
		Keys: map[string]persistent.SegmentKey{"key-newer": {Name: "key-newer", ChangeNumber: 20}},
	}); err != nil {
		t.Fatal(err)
	}
	servedTillCap := int64(15)
	if err := segments.Restore(persistent.SegmentChangesItem{
		Name: "capped", ChangeNumber: 15, ServedTillCap: &servedTillCap, HasServedTillCap: true,
		Keys: map[string]persistent.SegmentKey{"key-newer": {Name: "key-newer", ChangeNumber: 20}},
	}); err != nil {
		t.Fatal(err)
	}
	counting.views.Store(0)
	if _, ok := segments.NoChange("capped", 15, 10); ok {
		t.Fatal("cursor-equals-cap restore suppressed a newer key that requires legacy delivery")
	}
	if _, ok := segments.NoChange("segment", 9, 10); ok {
		t.Fatal("cursor below history floor was accepted")
	}
	if _, ok := segments.NoChange("segment", -1, 10); ok {
		t.Fatal("initial fetch was treated as no-change")
	}
	segments.SetChangeNumber("segment", 15)
	if _, ok := segments.NoChange("segment", 15, 10); ok {
		t.Fatal("cursor-only restore suppressed a newer key that requires legacy delivery")
	}
	if err := segments.Update("segment", set.NewSet(), set.NewSet(), 20); err != nil {
		t.Fatalf("applying successful segment sync: %v", err)
	}
	if err := segments.ClearServedTillCaps(); err != nil {
		t.Fatalf("clearing restore caps after successful sync: %v", err)
	}
	counting.views.Store(0)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 50 {
				got, readErr := history.Read(20, []string{"set-a"})
				if readErr != nil || !got.NoChange || got.Till != 20 {
					t.Errorf("concurrent history read = %+v, %v", got, readErr)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range 50 {
				got, ok := segments.NoChange("segment", 20, 10)
				if !ok || got.Till != 20 || got.Since != 20 || got.Name != "segment" || len(got.Added) != 0 || len(got.Removed) != 0 {
					t.Errorf("concurrent segment no-change = %+v, %v", got, ok)
					return
				}
				got.Added = append(got.Added, "local-mutation")
			}
		}()
	}
	wg.Wait()
	if got := counting.views.Load(); got != 0 {
		t.Fatalf("eligible no-change polls performed %d Bolt reads", got)
	}
	item, err := segments.Fetch("segment")
	if err != nil || len(item.Keys) != 1 {
		t.Fatalf("no-change polls changed durable keys: %+v, %v", item, err)
	}
}

// -- code below is for benchmarking random access using hashsets (map[string]struct{}) vs sorted slices + binary search

func setupRandomData(flagsetLength int, flagsetCount int, splits int, flagSetsPerSplitMax int, userSets int) benchmarkDataSlices {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	rand.Seed(time.Now().UnixNano())
	makeStr := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = letters[rand.Intn(len(letters))]
		}
		return string(b)
	}

	flagSets := make([]string, 0, flagsetCount)
	for flagsetCount > 0 {
		flagSets = append(flagSets, makeStr(flagsetLength))
		flagsetCount--
	}

	views := make([]FeatureView, 0, splits)
	for len(views) < cap(views) {
		fscount := rand.Intn(flagSetsPerSplitMax)
		setsForSplit := make([]FlagSetView, 0, fscount)
		for fscount > 0 {
			setsForSplit = append(setsForSplit, FlagSetView{
				Name:        flagSets[rand.Intn(len(flagSets))],
				Active:      rand.Intn(2) > 0,
				LastUpdated: rand.Int63n(2),
			})
			fscount--
		}
		sort.Slice(setsForSplit, func(i, j int) bool { return setsForSplit[i].Name < setsForSplit[j].Name })
		views = append(views, FeatureView{
			Name:            makeStr(20),
			Active:          rand.Intn(2) > 0, // rand bool
			LastUpdated:     rand.Int63n(2),   // 1 or 2 (still an int but behaving like a bool if we filter by since=1)
			TrafficTypeName: makeStr(10),
			FlagSets:        setsForSplit,
		})

	}
	sort.Slice(views, func(i, j int) bool { return views[i].LastUpdated < views[j].LastUpdated })
	return benchmarkDataSlices{views, flagSets}
}

type benchmarkDataSlices struct {
	views []FeatureView
	sets  []string
}

func (b *benchmarkDataSlices) toBenchmarkDataForMaps() benchmarkDataMaps {
	setMap := make(map[string]struct{}, len(b.sets))
	for _, s := range b.sets {
		setMap[s] = struct{}{}
	}

	return benchmarkDataMaps{
		views: b.views,
		sets:  setMap,
	}

}

type benchmarkDataMaps struct {
	views []FeatureView
	sets  map[string]struct{}
}

// reference implementation for benchmarking purposes only
func copyAndFilterUsingMaps(views []FeatureView, sets map[string]struct{}, since int64) []FeatureView {
	toRet := make([]FeatureView, 0, len(views))
	for idx := range views {
		for fsidx := range views[idx].FlagSets {
			if _, ok := sets[views[idx].FlagSets[fsidx].Name]; ok {
				fsinfo := views[idx].FlagSets[fsidx]
				if fsinfo.Active || fsinfo.LastUpdated > since {
					toRet = append(toRet, views[idx].clone())
				}
			}
		}

	}
	return toRet
}

func BenchmarkFlagSetProcessing(b *testing.B) {

	b.Run("sorted-slice", func(b *testing.B) {
		data := make([]benchmarkDataSlices, 0, b.N)
		for i := 0; i < b.N; i++ {
			data = append(data, setupRandomData(20, 50, 500, 20, 10))
		}

		b.ResetTimer() // to ignore setup time & allocs

		for i := 0; i < b.N; i++ {
			copyAndFilter(data[i].views, data[i].sets, 1)
		}
	})

	b.Run("maps", func(b *testing.B) {
		data := make([]benchmarkDataMaps, 0, b.N)
		for i := 0; i < b.N; i++ {
			d := setupRandomData(20, 50, 500, 20, 10)
			data = append(data, d.toBenchmarkDataForMaps())
		}

		b.ResetTimer() // to ignore setup time & allocs

		for i := 0; i < b.N; i++ {
			copyAndFilterUsingMaps(data[i].views, data[i].sets, 1)
		}
	})
}
