package storage

import "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"

// noScoresClient adds the score reads NewWriter requires to a test client that never holds a mismatched index
type noScoresClient struct{ redisstate.Client }

func (noScoresClient) ZScores(string, []string) (map[string]float64, error) { return nil, nil }
