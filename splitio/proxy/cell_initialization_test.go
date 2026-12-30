package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/splitio/split-synchronizer/v5/splitio/common"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"

	"github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-split-commons/v10/service/api"
	"github.com/splitio/go-toolkit/v5/logging"
	bolt "go.etcd.io/bbolt"
)

func advancedConfigByCell(cfg *pconf.Main) map[string]conf.AdvancedConfig {
	advancedByCell := make(map[string]conf.AdvancedConfig, len(cfg.MultiEnvironment.Cells))
	for i := range cfg.MultiEnvironment.Cells {
		cell := &cfg.MultiEnvironment.Cells[i]
		cellCfg := *cfg
		cellCfg.FlagSetsFilter = append([]string(nil), cell.FlagSetsFilter...)
		cellCfg.FlagSpecVersion = cell.FlagSpecVersion
		advanced := cellCfg.BuildAdvancedConfig()
		advanced.FlagSetsFilter = append([]string(nil), cell.FlagSetsFilter...)
		advanced.AuthSpecVersion = cell.FlagSpecVersion
		advanced.FlagsSpecVersion = cell.FlagSpecVersion
		advancedByCell[cell.Reference] = *advanced
	}
	return advancedByCell
}

func TestCellDependencyWiringMasksCredentialsAndPreventsFallback(t *testing.T) {
	cfg, cellsDir := startMultiEnvironmentRejectionConfig(t, "t58-secret")
	cfg.MultiEnvironment.Cells[0].SnapshotPath = filepath.Join(cellsDir, "cell-a.snapshot")
	cfg.MultiEnvironment.Cells[1].SnapshotPath = filepath.Join(cellsDir, "cell-b.snapshot")
	cfg.MultiEnvironment.Cells[0].FlagSetsFilter = []string{"cli_set_a"}
	cfg.MultiEnvironment.Cells[1].FlagSetsFilter = []string{"cli_set_b"}
	if err := pconf.ValidateMultiEnvironment(cfg); err != nil {
		t.Fatalf("fixture must satisfy existing validation: %v", err)
	}
	const sdkURLA = "https://sdk-user:sdk-password-a@example.test/a"
	const sdkURLB = "https://sdk-user:sdk-password-b@example.test/b"
	t.Setenv("SPLIT_PROXY_SDK_URL", sdkURLA)
	advancedByCell := advancedConfigByCell(cfg)
	cellB := advancedByCell["cell-a"]
	cellB.FlagSetsFilter = []string{"cli_set_b"}
	cellB.SdkURL = sdkURLB
	advancedByCell["cell-b"] = cellB

	previousSplitAPI := newSplitAPI
	var upstreamKeys []string
	var upstreamURLs []string
	newSplitAPI = func(apikey string, advanced conf.AdvancedConfig, logger logging.LoggerInterface, metadata dtos.Metadata) *api.SplitAPI {
		upstreamKeys = append(upstreamKeys, apikey)
		upstreamURLs = append(upstreamURLs, advanced.SdkURL)
		return previousSplitAPI(apikey, advanced, logger, metadata)
	}
	t.Cleanup(func() { newSplitAPI = previousSplitAPI })
	previousBoltWrapper := newBoltWrapper
	var boltPaths []string
	var failurePath string
	var failureErr error
	newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
		boltPaths = append(boltPaths, path)
		if path == failurePath && failureErr != nil {
			return nil, failureErr
		}
		return previousBoltWrapper(path, options)
	}
	t.Cleanup(func() { newBoltWrapper = previousBoltWrapper })

	runtimes, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, nil)
	if runtimes == nil {
		t.Fatalf("real constructor returned nil runtime: %+v", statuses)
	}
	t.Cleanup(func() {
		if err := runtimes.Close(); err != nil {
			t.Errorf("close cell runtimes: %v", err)
		}
	})
	if len(statuses) != 2 {
		t.Fatalf("initial statuses = %+v, want one per cell", statuses)
	}
	for _, status := range statuses {
		if status.Error != "" || status.Ready || status.Serving || status.Initialized {
			t.Fatalf("construction published unexpected serving state: %+v", status)
		}
	}
	if runtimes.registry == nil || runtimes.credentials == nil || runtimes.fetchAdmission == nil {
		t.Fatal("real registry, credentials and process fetch admission must be assembled")
	}
	if !reflect.DeepEqual(upstreamKeys, []string{"t58-secret-upstream-a", "t58-secret-upstream-b"}) {
		t.Fatalf("upstream keys were not consumed exactly per cell: %v", upstreamKeys)
	}
	if !reflect.DeepEqual(upstreamURLs, []string{sdkURLA, sdkURLB}) {
		t.Fatalf("SdkURL origins = %q, want exact per-cell values", upstreamURLs)
	}
	if !reflect.DeepEqual(boltPaths, []string{cfg.MultiEnvironment.Cells[0].BoltPath, cfg.MultiEnvironment.Cells[1].BoltPath}) {
		t.Fatalf("Bolt paths were not consumed exactly per cell: %v", boltPaths)
	}

	for i, reference := range []string{"cell-a", "cell-b"} {
		runtime, err := runtimes.resolve(reference)
		if err != nil {
			t.Fatalf("resolve %q: %v", reference, err)
		}
		entry, err := runtimes.registry.Resolve(reference)
		if err != nil {
			t.Fatalf("registry resolve %q: %v", reference, err)
		}
		cellConfig := cfg.MultiEnvironment.Cells[i]
		if runtime.entry != entry || entry.BoltPath() != cellConfig.BoltPath || entry.SnapshotPath() != cellConfig.SnapshotPath {
			t.Fatalf("%s did not retain exact registry and persistence identity", reference)
		}
		if runtime.advanced.SdkURL != advancedByCell[reference].SdkURL || runtime.upstream == nil {
			t.Fatalf("%s has incomplete or substituted upstream dependencies", reference)
		}
		if runtime.specVersion != cellConfig.FlagSpecVersion || !reflect.DeepEqual(runtime.flagSets, cellConfig.FlagSetsFilter) {
			t.Fatalf("%s spec/flag sets = %q/%v, want %q/%v", reference, runtime.specVersion, runtime.flagSets, cellConfig.FlagSpecVersion, cellConfig.FlagSetsFilter)
		}
		if _, err := runtime.generations.Pin(); !errors.Is(err, ErrGenerationUnavailable) {
			t.Fatalf("%s serves before any complete generation is published: %v", reference, err)
		}
		if runtime.generations == nil || runtime.source == nil || runtime.source.generations != runtime.generations {
			t.Fatalf("%s has no real generation adapter", reference)
		}
		if runtime.source.fetcher != runtime.upstream.SplitFetcher {
			t.Fatalf("%s generation adapter uses another upstream fetcher", reference)
		}
		if runtime.credentials != runtimes.credentials || runtime.fetchAdmission != runtimes.fetchAdmission {
			t.Fatalf("%s does not reference the assembled process dependencies", reference)
		}
	}

	a := runtimes.cells["cell-a"]
	b := runtimes.cells["cell-b"]
	if a == b || a.upstream == b.upstream || a.generations == b.generations || a.source == b.source {
		t.Fatal("cells share upstream, persistence or generation dependency identity")
	}
	for _, credential := range []struct {
		value string
		cell  string
		scope string
	}{
		{value: "t58-secret-sdk-credential", cell: "cell-a", scope: pconf.ScopeSDK},
		{value: "t58-secret-events-credential", cell: "cell-b", scope: pconf.ScopeEvents},
	} {
		resolution, err := runtimes.credentials.Authorize(credential.value, credential.scope)
		if err != nil || resolution.CellReference != credential.cell || resolution.Legacy {
			t.Fatalf("credential resolved to %+v, %v; want exact non-legacy cell %q", resolution, err, credential.cell)
		}
	}
	for _, credential := range []string{cfg.Apikey, cfg.Server.ClientApikeys[0], "t58-secret-upstream-a", "t58-secret-upstream-b", ""} {
		if _, err := runtimes.credentials.Authorize(credential, pconf.ScopeSDK); !errors.Is(err, middleware.ErrUnknownCredential) {
			t.Fatalf("legacy, upstream or empty credential fallback error = %v, want ErrUnknownCredential", err)
		}
	}
	for _, reference := range []string{"", "environment-a", "cell", "unknown", "t58-secret-upstream-a", middleware.LegacyCellReference} {
		if runtime, err := runtimes.resolve(reference); runtime != nil || !errors.Is(err, ErrUnknownCellReference) {
			t.Fatalf("alias or fallback reference resolved to %#v, %v", runtime, err)
		}
	}

	missingAdvanced := make(map[string]conf.AdvancedConfig, len(advancedByCell))
	for reference, advanced := range advancedByCell {
		missingAdvanced[reference] = advanced
	}
	delete(missingAdvanced, "cell-b")
	boltCountBeforeMissing := len(boltPaths)
	if failed, failureStatuses := NewMultiEnvironmentRuntime(context.Background(), cfg, missingAdvanced, nil); failed != nil || len(failureStatuses) == 0 {
		t.Fatalf("missing exact cell dependencies = %#v, %+v; want atomic rejection", failed, failureStatuses)
	}
	if len(boltPaths) != boltCountBeforeMissing {
		t.Fatal("missing advanced configuration opened a cell before static rejection")
	}

	errorCfg, errorCellsDir := startMultiEnvironmentRejectionConfig(t, "t58-error-secret")
	rawPayload := "raw-payload-t58-error-secret"
	secretPath := filepath.Join(errorCellsDir, rawPayload)
	errorCfg.MultiEnvironment.Cells[1].BoltPath = secretPath
	t.Setenv("SPLIT_PROXY_SDK_URL", sdkURLA)
	errorAdvanced := advancedConfigByCell(errorCfg)
	failurePath = secretPath
	failureErr = fmt.Errorf("path=%s upstream=%s credential=%s url=%s raw=%s", secretPath, "t58-error-secret-upstream-b", "t58-error-secret-sdk-credential", sdkURLA, rawPayload)
	failed, failureStatuses := NewMultiEnvironmentRuntime(context.Background(), errorCfg, errorAdvanced, nil)
	if failed != nil || len(failureStatuses) == 0 {
		t.Fatalf("second-cell construction failure = %#v, %+v; want nil runtime and masked statuses", failed, failureStatuses)
	}
	diagnostic := ""
	for _, status := range failureStatuses {
		diagnostic += status.Error
	}
	for _, secret := range []string{sdkURLA, rawPayload, secretPath, "t58-error-secret-upstream-a", "t58-error-secret-upstream-b", "t58-error-secret-sdk-credential", "t58-error-secret-events-credential"} {
		if strings.Contains(diagnostic, secret) {
			t.Fatalf("constructor diagnostic exposed sensitive configuration %q: %q", secret, diagnostic)
		}
	}
	if !strings.Contains(diagnostic, "cell-b") {
		t.Fatalf("constructor diagnostic lacks safe cell identity: %q", diagnostic)
	}
	reopened, err := previousBoltWrapper(errorCfg.MultiEnvironment.Cells[0].BoltPath, nil)
	if err != nil {
		t.Fatalf("first cell Bolt DB remained open after construction failure: %v", err)
	}
	if err := reopened.Discard(); err != nil {
		t.Fatalf("close reopened Bolt DB: %v", err)
	}
	testCellUpstreamRequestLogMasking(t)
}

func TestNewMultiEnvironmentRuntimeGlobalFailureDoesNotBlameCell(t *testing.T) {
	cfg, _ := startMultiEnvironmentRejectionConfig(t, "t140-secret")
	advancedByCell := advancedConfigByCell(cfg)
	var nilContext context.Context

	runtime, statuses := NewMultiEnvironmentRuntime(nilContext, cfg, advancedByCell, nil)
	if runtime != nil {
		t.Fatal("global construction failure returned a runtime")
	}
	if len(statuses) < len(cfg.MultiEnvironment.Cells) {
		t.Fatalf("configured-cell statuses were not retained: %+v", statuses)
	}
	for i, cell := range cfg.MultiEnvironment.Cells {
		want := CellInitializationStatus{CellReference: cell.Reference}
		if statuses[i] != want {
			t.Fatalf("configured-cell status %d = %+v, want unblamed %+v", i, statuses[i], want)
		}
	}
	if len(statuses) != len(cfg.MultiEnvironment.Cells)+1 {
		t.Fatalf("status count = %d, want two configured cells and one runtime diagnostic: %+v", len(statuses), statuses)
	}
	const message = "multi-environment runtime initialization failed"
	wantDiagnostic := CellInitializationStatus{Error: message}
	if statuses[len(cfg.MultiEnvironment.Cells)] != wantDiagnostic {
		t.Fatalf("runtime diagnostic = %+v, want empty-reference %+v", statuses[len(cfg.MultiEnvironment.Cells)], wantDiagnostic)
	}

	started, startupErr := startMultiEnvironmentRuntime(nilContext, cfg, advancedByCell, nil, nil)
	if started != nil {
		t.Fatal("startup returned a runtime after global construction failure")
	}
	var initializationErr *common.InitializationError
	if !errors.As(startupErr, &initializationErr) {
		t.Fatalf("startup error = %v, want InitializationError", startupErr)
	}
	if initializationErr.ExitCode() != common.ExitTaskInitialization {
		t.Fatalf("startup exit code = %d, want %d", initializationErr.ExitCode(), common.ExitTaskInitialization)
	}
	if startupErr.Error() != "initialization error: "+message {
		t.Fatalf("startup diagnostic = %q, want generic masked message", startupErr.Error())
	}

	t.Run("empty configured reference does not capture global failure", func(t *testing.T) {
		cfg, _ := startMultiEnvironmentRejectionConfig(t, "t140-empty-reference")
		advancedByCell := advancedConfigByCell(cfg)
		cfg.MultiEnvironment.Cells[0].Reference = ""

		runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, nil)
		if runtime != nil {
			t.Fatal("invalid configuration returned a runtime")
		}
		if len(statuses) != len(cfg.MultiEnvironment.Cells)+1 {
			t.Fatalf("status count = %d, want configured statuses plus one runtime diagnostic: %+v", len(statuses), statuses)
		}
		for i, reference := range []string{"", "cell-b"} {
			want := CellInitializationStatus{CellReference: reference}
			if statuses[i] != want {
				t.Fatalf("configured-cell status %d = %+v, want unblamed %+v", i, statuses[i], want)
			}
		}
		wantDiagnostic := CellInitializationStatus{Error: message}
		if statuses[len(cfg.MultiEnvironment.Cells)] != wantDiagnostic {
			t.Fatalf("runtime diagnostic = %+v, want empty-reference %+v", statuses[len(cfg.MultiEnvironment.Cells)], wantDiagnostic)
		}
	})
}

func TestNewMultiEnvironmentRuntimeRejectsBeforeCellConstruction(t *testing.T) {
	previousBoltWrapper := newBoltWrapper
	boltCalls := 0
	newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
		boltCalls++
		return previousBoltWrapper(path, options)
	}
	t.Cleanup(func() { newBoltWrapper = previousBoltWrapper })

	t.Run("nil configuration", func(t *testing.T) {
		boltCalls = 0
		runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), nil, nil, nil)
		if runtime != nil {
			t.Fatal("nil configuration returned a runtime")
		}
		want := []CellInitializationStatus{{Error: "multi-environment runtime initialization failed"}}
		if !reflect.DeepEqual(statuses, want) {
			t.Fatalf("nil configuration statuses = %+v, want %+v", statuses, want)
		}
		if boltCalls != 0 {
			t.Fatal("nil configuration opened durable state")
		}
	})

	t.Run("pre-canceled context", func(t *testing.T) {
		boltCalls = 0
		cfg, _ := startMultiEnvironmentRejectionConfig(t, "constructor-canceled")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		runtime, reference, err := newMultiEnvironmentRuntime(ctx, cfg, advancedConfigByCell(cfg), nil)
		if runtime != nil || reference != "" || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled construction = runtime %v reference %q error %v", runtime != nil, reference, err)
		}
		if boltCalls != 0 {
			t.Fatal("canceled construction opened durable state")
		}
	})

	t.Run("disabled runtime", func(t *testing.T) {
		boltCalls = 0
		cfg, _ := startMultiEnvironmentRejectionConfig(t, "constructor-disabled")
		advancedByCell := advancedConfigByCell(cfg)
		cfg.MultiEnvironment.Enabled = false
		runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, nil)
		if runtime != nil || len(statuses) != len(cfg.MultiEnvironment.Cells)+1 {
			t.Fatalf("disabled construction = runtime %v statuses %+v", runtime != nil, statuses)
		}
		if statuses[len(statuses)-1].CellReference != "" {
			t.Fatalf("disabled construction blamed a cell: %+v", statuses)
		}
		if boltCalls != 0 {
			t.Fatal("disabled construction opened durable state")
		}
	})

	t.Run("advanced configuration mismatch", func(t *testing.T) {
		boltCalls = 0
		cfg, _ := startMultiEnvironmentRejectionConfig(t, "constructor-mismatch")
		advancedByCell := advancedConfigByCell(cfg)
		mismatched := advancedByCell["cell-b"]
		mismatched.FlagSetsFilter = []string{"not-the-configured-set"}
		advancedByCell["cell-b"] = mismatched
		runtime, reference, err := newMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, nil)
		if runtime != nil || reference != "cell-b" || err == nil || err.Error() != "cell advanced configuration does not match the registry entry" {
			t.Fatalf("mismatched construction = runtime %v reference %q error %v", runtime != nil, reference, err)
		}
		if boltCalls != 0 {
			t.Fatal("mismatched dependencies opened durable state")
		}
	})

	t.Run("admission construction failure", func(t *testing.T) {
		boltCalls = 0
		cfg, _ := startMultiEnvironmentRejectionConfig(t, "constructor-admission-error")
		admissionErr := errors.New("injected admission construction failure")
		previousAdmission := newFetchAdmission
		newFetchAdmission = func(pconf.ResourceConfig) (fetchAdmissionStarter, error) { return nil, admissionErr }
		t.Cleanup(func() { newFetchAdmission = previousAdmission })
		runtime, reference, err := newMultiEnvironmentRuntime(context.Background(), cfg, advancedConfigByCell(cfg), nil)
		if runtime != nil || reference != "" || !errors.Is(err, admissionErr) {
			t.Fatalf("admission failure = runtime %v reference %q error %v", runtime != nil, reference, err)
		}
		if boltCalls != 0 {
			t.Fatal("admission failure opened durable state")
		}
	})

	t.Run("admission lacks serial flights", func(t *testing.T) {
		boltCalls = 0
		cfg, _ := startMultiEnvironmentRejectionConfig(t, "constructor-admission-type")
		previousAdmission := newFetchAdmission
		newFetchAdmission = func(pconf.ResourceConfig) (fetchAdmissionStarter, error) {
			return &observedRealStartupAdmission{}, nil
		}
		t.Cleanup(func() { newFetchAdmission = previousAdmission })
		runtime, reference, err := newMultiEnvironmentRuntime(context.Background(), cfg, advancedConfigByCell(cfg), nil)
		if runtime != nil || reference != "" || err == nil || err.Error() != "multi-environment runtime requires fetch admission with serial flights" {
			t.Fatalf("admission type failure = runtime %v reference %q error %v", runtime != nil, reference, err)
		}
		if boltCalls != 0 {
			t.Fatal("admission type failure opened durable state")
		}
	})
}

func TestNewMultiEnvironmentRuntimeCancellationClosesConstructedCells(t *testing.T) {
	cfg, _ := startMultiEnvironmentRejectionConfig(t, "constructor-cancel-between-cells")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	previousBoltWrapper := newBoltWrapper
	newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
		if path == cfg.MultiEnvironment.Cells[0].BoltPath {
			cancel()
		}
		return previousBoltWrapper(path, options)
	}
	t.Cleanup(func() { newBoltWrapper = previousBoltWrapper })

	runtime, reference, err := newMultiEnvironmentRuntime(ctx, cfg, advancedConfigByCell(cfg), nil)
	if runtime != nil || reference != "cell-b" || !errors.Is(err, context.Canceled) {
		t.Fatalf("between-cell cancellation = runtime %v reference %q error %v", runtime != nil, reference, err)
	}
	reopened, err := previousBoltWrapper(cfg.MultiEnvironment.Cells[0].BoltPath, nil)
	if err != nil {
		t.Fatalf("first cell Bolt DB remained open after canceled construction: %v", err)
	}
	if err := reopened.Discard(); err != nil {
		t.Fatalf("close reopened first cell Bolt DB: %v", err)
	}
}

func testCellUpstreamRequestLogMasking(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "injected upstream outage", http.StatusInternalServerError)
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	const sdkURLUserinfo = "sdk-user:sdk-password"
	sdkURL := "http://" + sdkURLUserinfo + "@" + host

	cfg, _ := startMultiEnvironmentRejectionConfig(t, "t58-real-log")
	advancedByCell := advancedConfigByCell(cfg)
	cellA := advancedByCell["cell-a"]
	cellA.SdkURL = sdkURL
	advancedByCell["cell-a"] = cellA

	logPath := filepath.Join(t.TempDir(), "upstream.log")
	logOutput, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create upstream log capture: %v", err)
	}
	originalStdout := os.Stdout
	os.Stdout = logOutput
	t.Cleanup(func() {
		os.Stdout = originalStdout
		if err := logOutput.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Errorf("close upstream log capture: %v", err)
		}
	})
	runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, nil)
	os.Stdout = originalStdout
	if runtime == nil {
		t.Fatalf("construct real upstream logging runtime: %+v", statuses)
	}
	t.Cleanup(func() {
		if err := runtime.Close(); err != nil {
			t.Errorf("close upstream logging runtime: %v", err)
		}
	})

	if _, err := runtime.cells["cell-a"].upstream.SplitFetcher.Fetch(service.MakeFlagRequestParams()); err == nil {
		t.Fatal("injected upstream response unexpectedly succeeded")
	}
	if err := logOutput.Close(); err != nil {
		t.Fatalf("close upstream log capture: %v", err)
	}
	content, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read upstream log capture: %v", err)
	}
	logs := string(content)
	for _, secret := range []string{"sdk-user", "sdk-password", sdkURLUserinfo, sdkURL} {
		if strings.Contains(logs, secret) {
			t.Fatalf("upstream log exposed %q: %s", secret, logs)
		}
	}
	for _, safe := range []string{host, "500", "GET method"} {
		if !strings.Contains(logs, safe) {
			t.Fatalf("upstream log lost safe diagnostic %q: %s", safe, logs)
		}
	}
}
