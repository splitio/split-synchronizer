package conf

import (
	"bytes"
	"flag"
	"os"
	"strings"
	"testing"

	commonconf "github.com/splitio/split-synchronizer/v5/splitio/common/conf"
)

func TestBuildAdvancedConfigQueueSizes(t *testing.T) {
	t.Run("FME23005-001 defaults", func(t *testing.T) {
		cfg := Main{}
		populateDefaults(t, &cfg)
		assertQueueSizes(t, &cfg, 500, 500)
	})

	t.Run("FME23005-002 custom below 1000", func(t *testing.T) {
		cfg := Main{}
		populateDefaults(t, &cfg)
		cfg.Sync.Advanced.ImpressionsBuffer = 750
		cfg.Sync.Advanced.EventsBuffer = 1250
		assertQueueSizes(t, &cfg, 750, 1250)
	})

	t.Run("FME23005-003 custom nondivisible", func(t *testing.T) {
		cfg := Main{}
		populateDefaults(t, &cfg)
		cfg.Sync.Advanced.ImpressionsBuffer = 1501
		assertQueueSizes(t, &cfg, 1501, 500)
	})

	t.Run("FME23005-004 boundaries", func(t *testing.T) {
		for _, tc := range []struct {
			name              string
			impressionsBuffer int64
		}{
			{name: "zero", impressionsBuffer: 0},
			{name: "exact 1000", impressionsBuffer: 1000},
			{name: "negative", impressionsBuffer: -750},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := Main{}
				cfg.Sync.Advanced.ImpressionsBuffer = tc.impressionsBuffer
				assertQueueSizes(t, &cfg, int(tc.impressionsBuffer), 0)
			})
		}
	})
}

func TestParseCliArgsHelp(t *testing.T) {
	previousCommandLine := flag.CommandLine
	previousArgs := os.Args
	t.Cleanup(func() {
		flag.CommandLine = previousCommandLine
		os.Args = previousArgs
	})

	var output bytes.Buffer
	flag.CommandLine = flag.NewFlagSet("split-proxy", flag.ContinueOnError)
	flag.CommandLine.SetOutput(&output)
	os.Args = []string{"split-proxy", "-h"}

	cfg := Main{}
	commonconf.ParseCliArgs(&cfg)

	usage := output.String()
	for _, name := range []string{"impressions-buffer-size", "events-buffer-size"} {
		start := strings.Index(usage, "-"+name)
		if start == -1 {
			t.Errorf("help output does not contain %s: %s", name, usage)
			continue
		}
		block := usage[start:]
		if end := strings.Index(block, "\n  -"); end != -1 {
			block = block[:end]
		}
		if !strings.Contains(block, "(default 500)") {
			t.Errorf("help output for %s does not contain default 500: %s", name, block)
		}
	}
}

func populateDefaults(t *testing.T, cfg *Main) {
	t.Helper()
	if err := commonconf.PopulateDefaults(cfg); err != nil {
		t.Fatalf("populate defaults: %v", err)
	}
}

func assertQueueSizes(t *testing.T, cfg *Main, expectedImpressions, expectedEvents int) {
	t.Helper()
	originalImpressionsBuffer := cfg.Sync.Advanced.ImpressionsBuffer
	originalEventsBuffer := cfg.Sync.Advanced.EventsBuffer

	advanced := cfg.BuildAdvancedConfig()
	if advanced.ImpressionsQueueSize != expectedImpressions {
		t.Errorf("ImpressionsQueueSize = %d, want %d", advanced.ImpressionsQueueSize, expectedImpressions)
	}
	if advanced.EventsQueueSize != expectedEvents {
		t.Errorf("EventsQueueSize = %d, want %d", advanced.EventsQueueSize, expectedEvents)
	}
	if cfg.Sync.Advanced.ImpressionsBuffer != originalImpressionsBuffer {
		t.Errorf("ImpressionsBuffer changed from %d to %d", originalImpressionsBuffer, cfg.Sync.Advanced.ImpressionsBuffer)
	}
	if cfg.Sync.Advanced.EventsBuffer != originalEventsBuffer {
		t.Errorf("EventsBuffer changed from %d to %d", originalEventsBuffer, cfg.Sync.Advanced.EventsBuffer)
	}
}
