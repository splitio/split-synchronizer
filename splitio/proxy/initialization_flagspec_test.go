package proxy

import (
	"errors"
	"fmt"
	"testing"

	commonconf "github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/go-toolkit/v5/redis"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

func TestStartRejectsUnsupportedFlagSpec(t *testing.T) {
	for _, version := range []string{"1.4", "2.0", "abc"} {
		t.Run(version, func(t *testing.T) {
			for _, forceFresh := range []bool{false, true} {
				t.Run(fmt.Sprintf("forceFresh=%t", forceFresh), func(t *testing.T) {
					logger := &startTestLogger{}
					cfg := startTestConfig(t, closedCloudURL(t), "flagspec")
					cfg.FlagSpecVersion = version
					cfg.Initialization.ForceFreshStartup = forceFresh

					bootReads := 0
					originalBootOpener := newBootReadClient
					newBootReadClient = func(*pconf.Main) (bootReadClient, error) {
						bootReads++
						return nil, errors.New("unexpected Redis boot read")
					}
					t.Cleanup(func() { newBootReadClient = originalBootOpener })

					writerClients := 0
					replaceRedisStateClient(t, func(*commonconf.RedisConfig, logging.LoggerInterface) (*redis.PrefixedRedisClient, error) {
						writerClients++
						return nil, errors.New("unexpected Redis writer client")
					})

					err := start(logger, cfg)
					assertStartExit(t, err, common.ExitInvalidConfiguration, logger)
					if bootReads != 0 {
						t.Errorf("Redis boot reads = %d, want 0", bootReads)
					}
					if writerClients != 0 {
						t.Errorf("Redis writer clients = %d, want 0", writerClients)
					}
				})
			}
		})
	}
}

func TestStartAcceptsSupportedFlagSpecs(t *testing.T) {
	for _, version := range []string{"", "1.0", "1.1", "1.2", "1.3"} {
		t.Run(fmt.Sprintf("spec=%q", version), func(t *testing.T) {
			if !flagSpecSupported(version) {
				t.Fatalf("flagSpecSupported(%q) = false, want true", version)
			}
		})
	}
}
