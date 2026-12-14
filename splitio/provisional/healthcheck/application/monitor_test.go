package application

import (
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application/counter"

	"github.com/splitio/go-split-commons/v10/healthcheck/application"
	"github.com/splitio/go-toolkit/v5/logging"
)

func assertItemsHealthy(t *testing.T, items []ItemDto, splitsExpected bool, segmentsExpected bool, errorsExpected bool) {
	for _, item := range items {
		if item.Name == "Splits" && item.Healthy != splitsExpected {
			t.Errorf("SplitsCounter.Healthy should be %v", splitsExpected)
		}
		if item.Name == "Segments" && item.Healthy != segmentsExpected {
			t.Errorf("SegmentsCounter.Healthy should be %v", segmentsExpected)
		}
		if item.Name == "Sync-Errors" && item.Healthy != errorsExpected {
			t.Errorf("ErrorsCounter.Healthy should be %v", errorsExpected)
		}
	}
}

func TestMonitor(t *testing.T) {
	splitsCfg := counter.ThresholdConfig{
		Name:     "Splits",
		Period:   10,
		Severity: counter.Critical,
	}

	segmentsCfg := counter.ThresholdConfig{
		Name:     "Segments",
		Period:   10,
		Severity: counter.Critical,
	}

	lsCfg := counter.ThresholdConfig{
		Name:     "LargeSegments",
		Period:   10,
		Severity: counter.Critical,
	}

	storageCfg := counter.PeriodicConfig{
		Name:                     "Storage",
		Period:                   10,
		MaxErrorsAllowedInPeriod: 1,
		Severity:                 counter.Low,
		ValidationFunc: func(c counter.PeriodicCounterInterface) {
			c.NotifyError()
		},
	}

	monitor := NewMonitorImp(splitsCfg, segmentsCfg, &lsCfg, &storageCfg, logging.NewLogger(nil))

	monitor.Start()

	time.Sleep(time.Duration(1) * time.Second)

	res := monitor.GetHealthStatus()
	if !res.Healthy {
		t.Errorf("Healthy should be true")
	}

	assertItemsHealthy(t, res.Items, true, true, false)

	monitor.NotifyEvent(application.Splits)
	monitor.NotifyEvent(application.Segments)

	res = monitor.GetHealthStatus()
	if !res.Healthy {
		t.Errorf("Healthy should be true")
	}

	assertItemsHealthy(t, res.Items, true, true, false)

	monitor.Reset(application.Splits, 1)

	time.Sleep(time.Duration(2) * time.Second)
	res = monitor.GetHealthStatus()
	if res.Healthy {
		t.Errorf("Healthy should be false")
	}

	assertItemsHealthy(t, res.Items, false, true, false)
	monitor.Stop()
}

func monitorItemByName(items []ItemDto, name string) (ItemDto, bool) {
	for _, item := range items {
		if item.Name == name {
			return item, true
		}
	}
	return ItemDto{}, false
}

func waitForMonitorItemHealth(monitor *MonitorImp, name string, healthy bool) bool {
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		item, ok := monitorItemByName(monitor.GetHealthStatus().Items, name)
		if ok && item.Healthy == healthy {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	item, ok := monitorItemByName(monitor.GetHealthStatus().Items, name)
	return ok && item.Healthy == healthy
}

func TestTC05TypedEventsRecoverOnlyTheirTarget(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		eventType  int
		targetName string
	}{
		{name: "splits", eventType: application.Splits, targetName: "Splits"},
		{name: "segments", eventType: application.Segments, targetName: "Segments"},
		{name: "large-segments", eventType: application.LargeSegments, targetName: "LargeSegments"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			splitsConfig := counter.ThresholdConfig{Name: "Splits", Period: 3600, Severity: counter.Critical}
			segmentsConfig := counter.ThresholdConfig{Name: "Segments", Period: 3600, Severity: counter.Critical}
			largeSegmentsConfig := counter.ThresholdConfig{Name: "LargeSegments", Period: 3600, Severity: counter.Critical}
			switch testCase.eventType {
			case application.Splits:
				splitsConfig.Period = 1
			case application.Segments:
				segmentsConfig.Period = 1
			case application.LargeSegments:
				largeSegmentsConfig.Period = 1
			}
			monitor := NewMonitorImp(splitsConfig, segmentsConfig, &largeSegmentsConfig, nil, logging.NewLogger(nil))
			monitor.Start()
			defer monitor.Stop()

			if !waitForMonitorItemHealth(monitor, testCase.targetName, false) {
				t.Fatalf("%s did not expire", testCase.targetName)
			}
			monitor.NotifyEvent(testCase.eventType)
			if !waitForMonitorItemHealth(monitor, testCase.targetName, true) {
				t.Errorf("TC-05: %s should recover on its typed event", testCase.targetName)
			}
			status := monitor.GetHealthStatus()
			for _, peer := range []struct {
				eventType int
				name      string
			}{
				{eventType: application.Splits, name: "Splits"},
				{eventType: application.Segments, name: "Segments"},
				{eventType: application.LargeSegments, name: "LargeSegments"},
			} {
				if peer.eventType == testCase.eventType {
					continue
				}
				item, ok := monitorItemByName(status.Items, peer.name)
				if !ok || !item.Healthy {
					t.Errorf("typed event should leave peer %s healthy and unchanged", peer.name)
				}
			}
			if !status.Healthy {
				t.Error("overall health should recover when every critical item is healthy")
			}
		})
	}
}

func TestTC06LargeSegmentsAbsent(t *testing.T) {
	splitsConfig := counter.ThresholdConfig{Name: "Splits", Period: 1, Severity: counter.Critical}
	segmentsConfig := counter.ThresholdConfig{Name: "Segments", Period: 3600, Severity: counter.Critical}
	monitor := NewMonitorImp(splitsConfig, segmentsConfig, nil, nil, logging.NewLogger(nil))
	monitor.Start()
	defer monitor.Stop()

	if _, ok := monitorItemByName(monitor.GetHealthStatus().Items, "LargeSegments"); ok {
		t.Error("LargeSegments should be omitted when its config is nil")
	}
	monitor.NotifyEvent(application.LargeSegments)
	if !waitForMonitorItemHealth(monitor, "Splits", false) {
		t.Fatal("Splits did not expire")
	}
	monitor.NotifyEvent(application.Splits)
	if !waitForMonitorItemHealth(monitor, "Splits", true) {
		t.Error("TC-06: Splits should recover when LargeSegments is absent")
	}
	status := monitor.GetHealthStatus()
	segments, ok := monitorItemByName(status.Items, "Segments")
	if !ok || !segments.Healthy {
		t.Error("Segments should remain healthy")
	}
	if !status.Healthy {
		t.Error("overall health should recover with Splits and Segments healthy")
	}
}
