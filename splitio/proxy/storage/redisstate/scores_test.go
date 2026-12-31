package redisstate

// noScores answers every score read with no member, for test clients that never hold a mismatched index
type noScores struct{}

func (noScores) ZScores(string, []string) (map[string]float64, error) { return nil, nil }

// withScores returns client as NewWriter requires it, keeping its optional ConfigReader
func withScores(client Client) Client {
	if client == nil {
		return client
	}
	if _, ok := client.(ScoreReader); ok {
		return client
	}
	if config, ok := client.(ConfigReader); ok {
		return struct {
			Client
			ConfigReader
			noScores
		}{Client: client, ConfigReader: config}
	}
	return struct {
		Client
		noScores
	}{Client: client}
}
