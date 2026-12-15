package mocks

import (
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/optimized"
	"github.com/stretchr/testify/assert"
)

func TestHistoricStorageMockReplacementMethods(t *testing.T) {
	views := []optimized.FeatureView{{Name: "flag", LastUpdated: 7}}
	historic := &HistoricStorageMock{}
	historic.On("Export").Return(views).Once()
	historic.On("ReplaceHistory", views).Once()
	historic.On("SizeBytes").Return(int64(128)).Once()

	assert.Equal(t, views, historic.Export())
	historic.ReplaceHistory(views)
	assert.Equal(t, int64(128), historic.SizeBytes())
	historic.AssertExpectations(t)

	historic.On("Update", []dtos.SplitDTO{}, []dtos.SplitDTO{}, int64(7)).Once()
	historic.Update([]dtos.SplitDTO{}, []dtos.SplitDTO{}, 7)
	historic.AssertExpectations(t)
}
