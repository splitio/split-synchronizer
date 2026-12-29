package conf

import (
	"fmt"
	"strings"
	"testing"
)

func TestMultiEnvironmentConfigurationCardinalityBounds(t *testing.T) {
	credentials := func(count int) []CredentialBinding {
		bindings := make([]CredentialBinding, count)
		for i := range bindings {
			bindings[i] = CredentialBinding{
				Credential:    fmt.Sprintf("downstream-%04d-secret", i),
				CellReference: "cell-a",
				Scopes:        []string{ScopeSDK},
			}
		}
		return bindings
	}
	flagSets := func(count int) []string {
		sets := make([]string, count)
		for i := range sets {
			sets[i] = fmt.Sprintf("set_%04d", i)
		}
		return sets
	}
	downloadHosts := func(count int) []string {
		hosts := make([]string, count)
		for i := range hosts {
			hosts[i] = fmt.Sprintf("download-%02d.example.test", i)
		}
		return hosts
	}

	tests := []struct {
		name    string
		mutate  func(*Main)
		wantErr string
		secret  string
	}{
		{
			name: "downstream bindings at cap",
			mutate: func(config *Main) {
				config.MultiEnvironment.Credentials = credentials(1023)
				config.Server.ClientApikeys = []string{"legacy-secret"}
			},
		},
		{
			name: "downstream bindings above cap",
			mutate: func(config *Main) {
				config.MultiEnvironment.Credentials = credentials(1024)
				config.Server.ClientApikeys = []string{"legacy-secret"}
			},
			wantErr: "at most 1024 downstream credential bindings per process",
			secret:  "downstream-1023-secret",
		},
		{
			name:   "flag sets at cap",
			mutate: func(config *Main) { config.MultiEnvironment.Cells[0].FlagSetsFilter = flagSets(1024) },
		},
		{
			name:    "flag sets above cap",
			mutate:  func(config *Main) { config.MultiEnvironment.Cells[0].FlagSetsFilter = flagSets(1025) },
			wantErr: "at most 1024 flag-set entries",
		},
		{
			name:   "download hosts at cap",
			mutate: func(config *Main) { config.MultiEnvironment.Cells[0].DownloadHosts = downloadHosts(16) },
		},
		{
			name:    "download hosts above cap",
			mutate:  func(config *Main) { config.MultiEnvironment.Cells[0].DownloadHosts = downloadHosts(17) },
			wantErr: "at most 16 download hosts",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config := validMultiEnvironmentMain()
			tc.mutate(&config)
			err := config.ValidateMultiEnvironment()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("exact-at-cap configuration was rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("cardinality error = %v, want substring %q", err, tc.wantErr)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("cardinality error exposed credential material: %v", err)
			}
		})
	}
}
