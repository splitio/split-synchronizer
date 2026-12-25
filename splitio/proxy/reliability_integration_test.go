package proxy

import (
	"math"
	"testing"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestNextGenerationIsManifestPlusOneForBootRefreshImport(t *testing.T) {
	testCases := []struct {
		name      string
		seed      bool
		manifest  uint64
		want      int64
		wantError bool
	}{
		{name: "fresh durable state", want: 1},
		{name: "manifest one", seed: true, manifest: 1, want: 2},
		{name: "manifest N", seed: true, manifest: 41, want: 42},
		{name: "largest signed generation", seed: true, manifest: math.MaxInt64 - 1, want: math.MaxInt64},
		{name: "signed overflow", seed: true, manifest: math.MaxInt64, wantError: true},
		{name: "above signed range", seed: true, manifest: math.MaxInt64 + 1, wantError: true},
		{name: "unsigned overflow", seed: true, manifest: math.MaxUint64, wantError: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := newBoltWrapper(persistent.BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Discard()) })
			if tc.seed {
				require.NoError(t, db.Update(func(tx *bolt.Tx) error {
					return storage.WriteGenerationManifest(tx, storage.GenerationManifest{
						Schema: 1, CellID: "cell-a", EnvironmentID: "environment-a", SpecVersion: "1.3",
						Generation: tc.manifest, HistoryFloor: -1, Complete: true,
					})
				}))
			}
			got, err := nextCellGeneration(db)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
