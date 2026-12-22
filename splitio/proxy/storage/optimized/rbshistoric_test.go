package optimized

import (
	"fmt"
	"math"
	"sort"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHistoricRuleBasedSegmentStorage(t *testing.T) {
	var historic HistoricChangesRBImpl
	historic.Update([]dtos.RuleBasedSegmentDTO{
		{Name: "rbs1", Status: "ACTIVE", ChangeNumber: 1, TrafficTypeName: "tt1"},
	}, []dtos.RuleBasedSegmentDTO{}, 1)
	assert.Equal(t,
		[]RBView{
			{Name: "rbs1", Active: true, LastUpdated: 1},
		},
		historic.GetUpdatedSince(-1))

	// process an update with no change in rule-based segments status
	// - fetching from -1 && 1 should return the same paylaod as before with only `lastUpdated` bumped to 2
	// - fetching from 2 should return empty
	historic.Update([]dtos.RuleBasedSegmentDTO{
		{Name: "rbs1", Status: "ACTIVE", ChangeNumber: 2, TrafficTypeName: "tt1"},
	}, []dtos.RuleBasedSegmentDTO{}, 1)

	// no filter
	assert.Equal(t,
		[]RBView{
			{Name: "rbs1", Active: true, LastUpdated: 2},
		},
		historic.GetUpdatedSince(-1))
	assert.Equal(t,
		[]RBView{
			{Name: "rbs1", Active: true, LastUpdated: 2},
		},
		historic.GetUpdatedSince(1))
	assert.Equal(t, []RBView{}, historic.GetUpdatedSince(2))

	// -------------------

	// process an update with one extra rule-based
	// - fetching from -1, & 1 should return the same payload
	// - fetching from 2 shuold only return rbs2
	// - fetching from 3 should return empty
	historic.Update([]dtos.RuleBasedSegmentDTO{
		{Name: "rbs2", Status: "ACTIVE", ChangeNumber: 3, TrafficTypeName: "tt1"},
	}, []dtos.RuleBasedSegmentDTO{}, 1)

	// assert correct behaviours for CN == 1..3 and no flag sets filter
	assert.Equal(t,
		[]RBView{
			{Name: "rbs1", Active: true, LastUpdated: 2},
			{Name: "rbs2", Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(-1))
	assert.Equal(t,
		[]RBView{
			{Name: "rbs1", Active: true, LastUpdated: 2},
			{Name: "rbs2", Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(1))
	assert.Equal(t,
		[]RBView{
			{Name: "rbs2", Active: true, LastUpdated: 3},
		},
		historic.GetUpdatedSince(2))
	assert.Equal(t, []RBView{}, historic.GetUpdatedSince(3))

	// process an update that removes rbs2 (archives the rule-based)
	// fetching from -1 should not return rbs2
	// fetching from any intermediate CN should return rbs2 as archived
	// fetching from cn=5 should return empty
	historic.Update([]dtos.RuleBasedSegmentDTO{
		{Name: "rbs2", Status: "ARCHIVED", ChangeNumber: 5, TrafficTypeName: "tt1"},
	}, []dtos.RuleBasedSegmentDTO{}, 1)

	// without filter
	assert.Equal(t,
		[]RBView{
			{Name: "rbs1", Active: true, LastUpdated: 2},
		},
		historic.GetUpdatedSince(-1))
	assert.Equal(t,
		[]RBView{
			{Name: "rbs1", Active: true, LastUpdated: 2},
			{Name: "rbs2", Active: false, LastUpdated: 5},
		},
		historic.GetUpdatedSince(1))
	assert.Equal(t,
		[]RBView{
			{Name: "rbs2", Active: false, LastUpdated: 5},
		},
		historic.GetUpdatedSince(2))
	assert.Equal(t,
		[]RBView{
			{Name: "rbs2", Active: false, LastUpdated: 5},
		},
		historic.GetUpdatedSince(3))
	assert.Equal(t,
		[]RBView{
			{Name: "rbs2", Active: false, LastUpdated: 5},
		},
		historic.GetUpdatedSince(4))
	assert.Equal(t, []RBView{}, historic.GetUpdatedSince(5))

}

func TestHistoricRBBulkUpdateMatchesSequential(t *testing.T) {
	for _, size := range []int{1, 10, bulkIndexThreshold - 1, bulkIndexThreshold, 3 * bulkIndexThreshold} {
		t.Run(fmt.Sprintf("size %d", size), func(t *testing.T) {
			preload := make([]dtos.RuleBasedSegmentDTO, 0, size/4)
			for i := 0; i < size/4; i++ {
				preload = append(preload, dtos.RuleBasedSegmentDTO{Name: fmt.Sprintf("r%d", i), Status: "ACTIVE", ChangeNumber: int64(i + 1)})
			}
			// a quarter of the names already exist, the rest are new, and every name repeats inside a list and across both
			var toAdd, toRemove []dtos.RuleBasedSegmentDTO
			for i := 0; i < size; i++ {
				dto := dtos.RuleBasedSegmentDTO{Name: fmt.Sprintf("r%d", i%max(size/2, 1)), ChangeNumber: int64(1000 + i)}
				if i%2 == 0 {
					dto.Status = "ACTIVE"
					toAdd = append(toAdd, dto)
				} else {
					dto.Status = "ARCHIVED"
					toRemove = append(toRemove, dto)
				}
			}

			bulk := NewHistoricRBChanges(0)
			bulk.Update(preload, nil, 1)
			bulk.Update(toAdd, toRemove, 2)

			sequential := NewHistoricRBChanges(0)
			sequential.Update(preload, nil, 1)
			for i := range toAdd {
				sequential.Update(toAdd[i:i+1], nil, 2)
			}
			for i := range toRemove {
				sequential.Update(nil, toRemove[i:i+1], 2)
			}

			got, want := bulk.GetUpdatedSince(math.MinInt64), sequential.GetUpdatedSince(math.MinInt64)
			assert.Equal(t, rbViewsByName(want), rbViewsByName(got))
			assert.Len(t, got, len(want), "a duplicate name must not create a second view")
			assert.True(t, sort.SliceIsSorted(got, func(i, j int) bool { return got[i].LastUpdated < got[j].LastUpdated }), "views stay sorted by change number")
		})
	}
}

func TestHistoricRBBulkIndexThreshold(t *testing.T) {
	h := NewHistoricRBChanges(0)
	assert.Nil(t, h.bulkIndex(bulkIndexThreshold-1), "a streaming update allocates no index")
	assert.NotNil(t, h.bulkIndex(bulkIndexThreshold), "a restore-sized update builds the index")
}

func TestHistoricRBBulkUpdateCrossListDuplicates(t *testing.T) {
	var preload, toAdd, toRemove []dtos.RuleBasedSegmentDTO
	for i := 0; i < 16; i++ {
		preload = append(preload, dtos.RuleBasedSegmentDTO{Name: fmt.Sprintf("p%d", i), Status: "ACTIVE", ChangeNumber: int64(i + 1)})
	}
	for i := 0; i < 16; i++ {
		for _, prefix := range []string{"p", "n"} {
			name := fmt.Sprintf("%s%d", prefix, i)
			toAdd = append(toAdd, dtos.RuleBasedSegmentDTO{Name: name, Status: "ACTIVE", ChangeNumber: int64(100 + len(toAdd))})
			toRemove = append(toRemove, dtos.RuleBasedSegmentDTO{Name: name, Status: "ARCHIVED", ChangeNumber: int64(500 + len(toRemove))})
		}
		toAdd = append(toAdd, dtos.RuleBasedSegmentDTO{Name: fmt.Sprintf("a%d", i), Status: "ACTIVE", ChangeNumber: int64(100 + len(toAdd))})
		toRemove = append(toRemove, dtos.RuleBasedSegmentDTO{Name: fmt.Sprintf("r%d", i), Status: "ARCHIVED", ChangeNumber: int64(500 + len(toRemove))})
	}
	require.GreaterOrEqual(t, len(toAdd)+len(toRemove), bulkIndexThreshold, "the batch takes the indexed path")

	bulk := NewHistoricRBChanges(0)
	bulk.Update(preload, nil, 1)
	bulk.Update(toAdd, toRemove, 2)
	sequential := NewHistoricRBChanges(0)
	sequential.Update(preload, nil, 1)
	for i := range toAdd {
		sequential.Update(toAdd[i:i+1], nil, 2)
	}
	for i := range toRemove {
		sequential.Update(nil, toRemove[i:i+1], 2)
	}

	got, want := bulk.GetUpdatedSince(math.MinInt64), sequential.GetUpdatedSince(math.MinInt64)
	assert.Equal(t, rbViewsByName(want), rbViewsByName(got))
	assert.Len(t, got, 64, "preloaded, new, add-only and remove-only names appear once each")
	byName := rbViewsByName(got)
	for i := 0; i < 16; i++ {
		assert.False(t, byName[fmt.Sprintf("p%d", i)].Active, "toRemove is applied after toAdd: preloaded name ends archived")
		assert.False(t, byName[fmt.Sprintf("n%d", i)].Active, "new name in both lists ends archived")
		assert.True(t, byName[fmt.Sprintf("a%d", i)].Active)
		assert.False(t, byName[fmt.Sprintf("r%d", i)].Active)
	}
}

func rbViewsByName(views []RBView) map[string]RBView {
	out := make(map[string]RBView, len(views))
	for _, v := range views {
		out[v.Name] = v
	}
	return out
}
