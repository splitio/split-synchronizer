package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/util"

	"github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-split-commons/v10/service/api"
	"github.com/splitio/go-toolkit/v5/logging"
)

const (
	cellFlagsStore         = "flags"
	cellRuleBasedStore     = "ruleBasedSegments"
	cellSegmentsStore      = "segments"
	cellLargeSegmentsStore = "largeSegments"
	cellDatabaseStore      = "database"
)

// CellInitializationStatus is the detached, credential-free construction and
// serving state of one exact registry cell. An empty CellReference instead marks
// a runtime-level initialization diagnostic, possible only with a nil runtime.
type CellInitializationStatus struct {
	CellReference string
	Ready         bool
	Serving       bool
	Initialized   bool
	Error         string
}

type cellGenerationSource struct {
	fenced      *atomic.Bool // the owning runtime's shutdown fence; nil for a source without a runtime
	generations *GenerationSet
	fetcher     service.SplitFetcher
	strict      bool
}

type cellRuntime struct {
	coordinator       cellRefreshCoordinator
	owner             *MultiEnvironmentRuntime
	restoreSlot       chan struct{} // holds one token while a restore runs, so a queued one can still be cancelled
	beforeRestoreWait func()        // test hook, nil outside tests: runs just before a restore asks for the slot
	entry             *CellEntry
	advanced          conf.AdvancedConfig
	upstream          *api.SplitAPI
	generations       *GenerationSet
	source            *cellGenerationSource
	credentials       *middleware.CredentialRegistry
	fetchAdmission    *FetchAdmission
	logger            logging.LoggerInterface
	flagSets          []string
	specVersion       string
	now               func() time.Time
	health            cellHealthState
	flight            SerialFetchFlight
	maxFlight         time.Duration
	commit            cellCommitFunc
	pending           *cellPendingCommit

	status CellInitializationStatus
}

// MultiEnvironmentRuntime owns the exact dependencies of all configured cells.
// Construction starts no fetch, generation or cell worker goroutines.
type MultiEnvironmentRuntime struct {
	registry       *CellRegistry
	credentials    *middleware.CredentialRegistry
	fetchAdmission *FetchAdmission
	metrics        *CellMetrics
	cells          map[string]*cellRuntime
	order          []string
	ctx            context.Context

	lifecycleMu  sync.Mutex
	closed       bool
	started      bool
	cancel       context.CancelFunc
	workerCancel context.CancelFunc
	workers      sync.WaitGroup
	workerCount  int
	shutdownDone chan struct{}
	shutdownErr  error
	abandoned    bool        // a caller stopped waiting before the cell cleanup finished
	fenced       atomic.Bool // set once at shutdown; refuses new pins before any store is closed
	logger       logging.LoggerInterface
}

// NewMultiEnvironmentRuntime constructs all cell dependencies atomically. Any
// returned diagnostic contains at most a safe cell reference, never the
// underlying configuration error or its credentials, URLs, paths or payloads.
func NewMultiEnvironmentRuntime(
	ctx context.Context,
	cfg *pconf.Main,
	advancedByCell map[string]conf.AdvancedConfig,
	loggerOptions *logging.LoggerOptions,
) (*MultiEnvironmentRuntime, []CellInitializationStatus) {
	statuses := initialCellStatuses(cfg)
	runtime, reference, err := newMultiEnvironmentRuntime(ctx, cfg, advancedByCell, loggerOptions)
	if err == nil {
		return runtime, statuses
	}

	message := "multi-environment runtime initialization failed"
	if reference != "" {
		message = fmt.Sprintf("cell %q initialization failed", reference)
		for i := range statuses {
			if statuses[i].CellReference == reference {
				statuses[i].Error = message
				return nil, statuses
			}
		}
	}
	statuses = append(statuses, CellInitializationStatus{CellReference: reference, Error: message})
	return nil, statuses
}

func initialCellStatuses(cfg *pconf.Main) []CellInitializationStatus {
	if cfg == nil {
		return nil
	}
	statuses := make([]CellInitializationStatus, len(cfg.MultiEnvironment.Cells))
	for i := range cfg.MultiEnvironment.Cells {
		statuses[i].CellReference = cfg.MultiEnvironment.Cells[i].Reference
	}
	return statuses
}

func newMultiEnvironmentRuntime(
	ctx context.Context,
	cfg *pconf.Main,
	advancedByCell map[string]conf.AdvancedConfig,
	loggerOptions *logging.LoggerOptions,
) (*MultiEnvironmentRuntime, string, error) {
	if ctx == nil {
		return nil, "", errors.New("multi-environment runtime requires a context")
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if cfg == nil || !cfg.MultiEnvironment.Enabled {
		return nil, "", errors.New("multi-environment runtime requires enabled configuration")
	}
	if err := pconf.ValidateMultiEnvironment(cfg); err != nil {
		return nil, "", err
	}
	cells := cfg.MultiEnvironment.Cells
	if len(cells) == 0 || len(advancedByCell) != len(cells) {
		return nil, "", errors.New("multi-environment runtime requires exact cell dependencies")
	}
	for i := range cells {
		cell := &cells[i]
		advanced, ok := advancedByCell[cell.Reference]
		if !ok || !exactCellAdvanced(cell, advanced) {
			return nil, cell.Reference, errors.New("cell advanced configuration does not match the registry entry")
		}
	}

	registry, err := NewCellRegistry(cells)
	if err != nil {
		return nil, "", err
	}
	credentials, err := middleware.NewCredentialRegistry(cfg.MultiEnvironment.Credentials, nil)
	if err != nil {
		return nil, "", err
	}
	admissionStarter, err := newFetchAdmission(cfg.MultiEnvironment.Resources)
	if err != nil {
		return nil, "", err
	}
	fetchAdmission, ok := admissionStarter.(*FetchAdmission)
	if !ok {
		return nil, "", errors.New("multi-environment runtime requires fetch admission with serial flights")
	}
	metrics, err := NewCellMetrics(storage.NewProxyTelemetryFacade(), CellMetricsConfig{MaxCells: len(cells), MaxStatusCodes: 4})
	if err != nil {
		return nil, "", err
	}
	runtimeCtx, cancel := context.WithCancel(ctx)
	runtime := &MultiEnvironmentRuntime{
		registry:       registry,
		credentials:    credentials,
		fetchAdmission: fetchAdmission,
		metrics:        metrics,
		cells:          make(map[string]*cellRuntime, len(cells)),
		order:          make([]string, 0, len(cells)),
		ctx:            runtimeCtx,
		cancel:         cancel,
	}
	fail := func(reference string, err error) (*MultiEnvironmentRuntime, string, error) {
		if closeErr := runtime.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, reference, err
	}

	logger := newCellLogger(loggerOptions)
	runtime.logger = logger
	metadata := util.GetMetadata(cfg.IPAddressEnabled, true)
	for i := range cells {
		cellConfig := &cells[i]
		if err := ctx.Err(); err != nil {
			return fail(cellConfig.Reference, err)
		}
		entry, err := registry.Resolve(cellConfig.Reference)
		if err != nil {
			return fail(cellConfig.Reference, err)
		}
		durable, err := newBoltWrapper(entry.BoltPath(), nil)
		if err != nil {
			return fail(cellConfig.Reference, err)
		}
		// The durable path is only probed here. It stays closed while serving because CandidatePersistence opens it
		// exclusively for every commit; each generation serves from its own private in-memory database.
		if err := durable.Discard(); err != nil {
			return fail(cellConfig.Reference, err)
		}
		advanced := advancedByCell[cellConfig.Reference]
		advanced.FlagSetsFilter = append([]string(nil), advanced.FlagSetsFilter...)
		cell := &cellRuntime{
			entry:          entry,
			owner:          runtime,
			advanced:       advanced,
			generations:    NewGenerationSet(),
			credentials:    credentials,
			fetchAdmission: fetchAdmission,
			logger:         logger,
			flagSets:       append([]string(nil), cellConfig.FlagSetsFilter...),
			specVersion:    cellConfig.FlagSpecVersion,
			now:            time.Now,
			maxFlight:      defaultCellFlightDeadline,
			commit:         commitCellCandidate,
			status:         CellInitializationStatus{CellReference: cellConfig.Reference},
			restoreSlot:    make(chan struct{}, 1),
		}
		runtime.cells[cellConfig.Reference] = cell
		runtime.order = append(runtime.order, cellConfig.Reference)
		cell.upstream = newSplitAPI(cellConfig.UpstreamAPIKey, advanced, logger, metadata)
		cell.source = &cellGenerationSource{generations: cell.generations, fenced: &runtime.fenced, fetcher: cell.upstream.SplitFetcher, strict: cfg.FlagSetStrictMatching}
	}
	return runtime, "", nil
}

var urlUserinfoPattern = regexp.MustCompile(`(?i)(https?://)[^/@\s]+@`)

func newCellLogger(options *logging.LoggerOptions) logging.LoggerInterface {
	configured := &logging.LoggerOptions{}
	if options != nil {
		*configured = *options
	}
	configured.ErrorWriter = maskedCellLogWriter(configured.ErrorWriter)
	configured.WarningWriter = maskedCellLogWriter(configured.WarningWriter)
	configured.InfoWriter = maskedCellLogWriter(configured.InfoWriter)
	configured.DebugWriter = maskedCellLogWriter(configured.DebugWriter)
	configured.VerboseWriter = maskedCellLogWriter(configured.VerboseWriter)
	return logging.NewLogger(configured)
}

func maskedCellLogWriter(delegate io.Writer) io.Writer {
	if delegate == nil {
		delegate = os.Stdout
	}
	return &urlUserinfoMaskingWriter{delegate: delegate}
}

type urlUserinfoMaskingWriter struct {
	delegate io.Writer
}

func (w *urlUserinfoMaskingWriter) Write(p []byte) (int, error) {
	masked := urlUserinfoPattern.ReplaceAll(p, []byte(`${1}[redacted]@`))
	if _, err := w.delegate.Write(masked); err != nil {
		return 0, err
	}
	return len(p), nil
}

func exactCellAdvanced(cell *pconf.CellConfig, advanced conf.AdvancedConfig) bool {
	return advanced.SdkURL != "" &&
		advanced.AuthSpecVersion == cell.FlagSpecVersion &&
		advanced.FlagsSpecVersion == cell.FlagSpecVersion &&
		slices.Equal(advanced.FlagSetsFilter, cell.FlagSetsFilter)
}

func (r *MultiEnvironmentRuntime) resolve(reference string) (*cellRuntime, error) {
	if r == nil || r.registry == nil {
		return nil, ErrUnknownCellReference
	}
	if _, err := r.registry.Resolve(reference); err != nil {
		return nil, err
	}
	cell, ok := r.cells[reference]
	if !ok {
		return nil, ErrUnknownCellReference
	}
	return cell, nil
}

// Close releases every constructed cell and preserves the legacy unbounded cleanup path.
// Real Bolt paths are closed, never deleted, and diagnostics retain only cell names.
func (r *MultiEnvironmentRuntime) Close() error {
	return r.Shutdown(context.Background())
}
