package proxy

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/admin"
	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	ssync "github.com/splitio/split-synchronizer/v5/splitio/common/sync"
	hcApplication "github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	hcAppCounter "github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application/counter"
	hcServices "github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"
	hcServicesCounter "github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services/counter"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	pTasks "github.com/splitio/split-synchronizer/v5/splitio/proxy/tasks"
	"github.com/splitio/split-synchronizer/v5/splitio/util"

	"github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/engine/grammar"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-split-commons/v10/service/api"
	"github.com/splitio/go-split-commons/v10/service/api/specs"
	inmemory "github.com/splitio/go-split-commons/v10/storage/inmemory/mutexmap"
	"github.com/splitio/go-split-commons/v10/synchronizer"
	"github.com/splitio/go-split-commons/v10/tasks"
	"github.com/splitio/go-split-commons/v10/telemetry"
	"github.com/splitio/go-toolkit/v5/backoff"
	"github.com/splitio/go-toolkit/v5/logging"
	bolt "go.etcd.io/bbolt"
)

// Start initialize in proxy mode
func Start(logger logging.LoggerInterface, cfg *pconf.Main) error {
	return start(logger, cfg)
}

// afterRestoreHook is a test seam, nil in production. It is called after the Redis cursors are applied and before
// the Redis state writer is set up.
var afterRestoreHook func(*storage.ProxySplitStorageImpl)

// newImpressionListener builds the impression listener. Tests replace it to observe the listener lifecycle.
var newImpressionListener = func(endpoint string, queueSize int) (impressionlistener.ImpressionBulkListener, error) {
	return impressionlistener.NewImpressionBulkListener(endpoint, queueSize, nil)
}

// redisClusterRequested mirrors the choice made by common.ParseRedisOptions: Sentinel wins over cluster mode, and the
// cluster nodes setting is ignored unless cluster mode is on.
func redisClusterRequested(cfg *pconf.Main) bool {
	conn := cfg.Storage.Redis.Connection
	return conn.ClusterMode && !conn.SentinelReplication
}

func flagSpecSupported(version string) bool {
	return version == "" || specs.Match(version) != nil
}

func start(logger logging.LoggerInterface, cfg *pconf.Main) error {
	if cfg.Storage.Redis.Enabled && redisClusterRequested(cfg) {
		return common.NewInitError(errors.New("redis state does not support Redis Cluster in this version; use a standalone or Sentinel Redis (clear the redis cluster nodes setting)"), common.ExitInvalidConfiguration)
	}

	if cfg.Initialization.OverridesFile != "" && !cfg.Offline {
		return common.NewInitError(errors.New("treatment overrides require offline mode in this version"), common.ExitInvalidConfiguration)
	}

	if err := cfg.Storage.Redis.Validate(); err != nil {
		return common.NewInitError(err, common.ExitInvalidConfiguration)
	}

	if cfg.Offline {
		return startOffline(logger, cfg)
	}

	if !flagSpecSupported(cfg.FlagSpecVersion) {
		return common.NewInitError(fmt.Errorf("unsupported flagSpecVersion %q", cfg.FlagSpecVersion), common.ExitInvalidConfiguration)
	}

	clientKey, err := util.GetClientKey(cfg.Apikey)
	if err != nil {
		return common.NewInitError(fmt.Errorf("error parsing client key from provided apikey: %w", err), common.ExitInvalidApikey)
	}

	bootStart := time.Now()

	// Initialization of DB
	var dbpath = persistent.BoltInMemoryMode
	// haveLocalState is true when the storages start with a complete snapshot (a Bolt snapshot file, or a Redis restore
	// with no skipped segment). The preload depends on it. The retry of a
	// failed first cloud sync uses firstSyncMayRetry, which also accepts a Redis restore with skipped segments.
	var haveLocalState = false
	// exportDebt is owed while a skipped segment is not yet recovered. Only a successful first sync, or a later export
	// request, that finds no undecodable segment record clears it.
	exportDebt := &exportDebtState{}
	if cfg.Storage.Redis.Enabled {
		// Validate before binding so a bad setting is reported without a port conflict masking it.
		if err = validateRedisStateSettings(&cfg.Storage.Redis); err != nil {
			return err
		}
	}
	bootAdminServer, err := startBootAdmin(cfg, logger)
	if err != nil {
		return err
	}
	defer bootAdminServer.stop()
	redisRead := cfg.Storage.Redis.Enabled && !cfg.Initialization.ForceFreshStartup
	// With redis enabled the in-memory db and the storages exist before the read, so the reader restores each segment
	// into them as it goes instead of holding every segment in memory. They are thrown away unless redis wins.
	var dbInstance *persistent.BoltDBWrapper
	var splitStorage *storage.ProxySplitStorageImpl
	var ruleBasedStorage *storage.ProxyRuleBasedSegmentsStorageImpl
	var segmentStorage *storage.ProxySegmentStorageImpl
	var sink redisstate.RestoreSink
	if redisRead {
		dbInstance, err = persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		if err != nil {
			return common.NewInitError(fmt.Errorf("error instantiating boltdb: %w", err), common.ExitErrorDB)
		}
		splitStorage, ruleBasedStorage, segmentStorage = newProxyStorages(dbInstance, logger, cfg, false)
		sink = storage.NewRedisRestoreSink(splitStorage, ruleBasedStorage, segmentStorage)
	}
	discardBootDB := func() {
		if dbInstance == nil {
			return
		}
		if derr := dbInstance.Discard(); derr != nil {
			logger.Warning(fmt.Sprintf("error discarding the temporary boot database: %v", derr))
		}
		dbInstance, splitStorage, ruleBasedStorage, segmentStorage = nil, nil, nil, nil
	}
	keepBootDB := false
	defer func() {
		if !keepBootDB {
			discardBootDB()
		}
	}()

	// Boot order: a usable snapshot file is compared with redis by change number (only the redis meta is read first)
	// and the newer source wins; equal keeps the snapshot. With redis enabled an unusable snapshot file is logged and
	// falls through to the redis read, and is fatal only when redis has no usable state either. An absent file is no
	// snapshot when redis is enabled.
	snapFile := cfg.Initialization.Snapshot
	var snapPayload []byte
	var snapErr error
	var snapSegSkipped int
	snapUsable := false
	if snapFile != "" {
		snapPayload, snapErr = loadBootSnapshot(cfg)
		snapUsable = snapErr == nil
		if redisRead && errors.Is(snapErr, snapshot.ErrNonexistantFile) {
			snapErr = nil
		}
	}
	if redisRead && snapErr != nil {
		logger.Warning(fmt.Sprintf("snapshot file is not usable, trying the redis state: %v", snapErr))
	}

	// Redis is compared with the snapshot file by change number, lazily: the snapshot file is written to a temporary
	// file and read only after redis returned a valid meta. The temporary file is removed unless the snapshot wins.
	peek := &snapshotPeek{payload: snapPayload, logger: logger}
	defer peek.remove()

	var bootOpts []bootOption
	if snapUsable && redisRead {
		bootOpts = append(bootOpts, withSnapshotCN(peek.changeNumber))
	}
	boot, err := resolveRedisBootInto(cfg, logger, newBootReadClient, sink, bootOpts...)
	if err != nil {
		return err
	}
	if peek.err != nil {
		// The snapshot file could not be opened: it is not usable, the redis decision above stands.
		snapUsable = false
		snapErr = peek.err
	}
	if boot.Source == BootSourceSnapshotFile && snapUsable {
		// Checked only once the snapshot is the chosen source, so a redis decision never reads the file.
		snapSegSkipped, snapErr = checkSnapshotEligibility(snapPayload, logger)
		snapUsable = snapErr == nil
		if snapErr != nil && redisRead {
			// Only this reason has a usable Redis state to retry. Other reasons already proved Redis unusable.
			if boot.Reason == reasonRedisNotNewer {
				logger.Warning(fmt.Sprintf("snapshot file is not usable, trying the redis state: %v", snapErr))
				// A full read that regressed to the snapshot cursor already filled the first sink. Start the rerun empty.
				discardBootDB()
				dbInstance, err = persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
				if err != nil {
					return common.NewInitError(fmt.Errorf("error instantiating boltdb: %w", err), common.ExitErrorDB)
				}
				splitStorage, ruleBasedStorage, segmentStorage = newProxyStorages(dbInstance, logger, cfg, false)
				sink = storage.NewRedisRestoreSink(splitStorage, ruleBasedStorage, segmentStorage)
				if boot, err = resolveRedisBootInto(cfg, logger, newBootReadClient, sink); err != nil {
					return err
				}
			}
		}
	}
	if boot.Source == BootSourceSnapshotFile && !snapUsable {
		// A configured but missing, ignored or unopenable snapshot file restores nothing: the effective source is cold, for
		// the boot log, the boot admin and the report alike.
		boot.Source = BootSourceCold
	}
	if boot.Source == BootSourceRedis || snapErr != nil {
		// The snapshot copy is not opened by this boot: remove it now, not at shutdown.
		peek.remove()
	}
	summary := boot.Summary()
	bootAdminServer.setSummary(summary)
	logBootSummary(logger, cfg, summary)
	if boot.Source != BootSourceRedis {
		discardBootDB()
	}
	bootAdminServer.setPhase(bootPhaseInitialSync)
	if boot.Source == BootSourceRedis {
		// Redis wins over an unusable snapshot file, or over a usable one when its flags.till is newer.
		haveLocalState = redisBootIsLocalState(boot)
		exportDebt.owed.Store(boot.State != nil && len(boot.State.SkippedSegments) > 0)
	} else if snapFile != "" {
		if snapErr != nil {
			if !errors.Is(snapErr, errSnapshotConfigMismatch) || redisRead {
				exitCode := common.ExitInvalidConfiguration
				var snapshotInitErr *common.InitializationError
				if errors.As(snapErr, &snapshotInitErr) {
					exitCode = snapshotInitErr.ExitCode()
				}
				if redisRead {
					snapErr = fmt.Errorf("%w; redis state not usable: %s", snapErr, boot.Reason)
				}
				return common.NewInitError(snapErr, exitCode)
			}
			logger.Warning("snapshot cfg (apikey, version, flagsets) does not match the provided one. Ignoring snapshot and starting with empty storage.")
		}
		if snapUsable {
			if peek.path != "" {
				dbpath = peek.path
			} else {
				dbpath, err = snapshot.WritePayloadToTmpFile(snapPayload)
				if err != nil {
					return common.NewInitError(fmt.Errorf("error writing temporary snapshot file: %w", err), common.ExitErrorDB)
				}
				peek.path = dbpath
			}
			haveLocalState = true
			exportDebt.owed.Store(snapSegSkipped > 0)
			logger.Debug("Database created from snapshot at", dbpath)
		}
	}

	if dbInstance == nil {
		dbInstance, err = persistent.NewBoltWrapper(dbpath, nil)
		if err != nil {
			return common.NewInitError(fmt.Errorf("error instantiating boltdb: %w", err), common.ExitErrorDB)
		}
		// The temporary snapshot copy is now the live database; from here it is kept. A failed open above leaves it to
		// the deferred removal.
		peek.keep = peek.path != "" && peek.path == dbpath
	}

	// Set up the http proxy caching.
	// We need it fairly early since it's passed to the synchronizers, so that they can evict entries when a change is processed
	httpCache := caching.MakeProxyCache()

	// Getting initial config data
	advanced := cfg.BuildAdvancedConfig()
	advanced.FlagSetsFilter = cfg.FlagSetsFilter
	advanced.AuthSpecVersion = cfg.FlagSpecVersion
	advanced.FlagsSpecVersion = cfg.FlagSpecVersion
	common.LogStreamingForceHTTP1(logger, advanced.StreamingEnabled, advanced.StreamingForceHTTP1)
	metadata := util.GetMetadata(cfg.IPAddressEnabled, true)

	// FlagSetsFilter
	flagSetsFilter := flagsets.NewFlagSetFilter(cfg.FlagSetsFilter)

	// Setup fetchers & recorders
	splitAPI := api.NewSplitAPI(cfg.Apikey, *advanced, logger, metadata)

	// Proxy storages already implement the observable interface, so no need to wrap them
	// Redis boots set splitStorage earlier (sink setup) and restore into it, so this branch runs only for non-Redis boots.
	if splitStorage == nil {
		preloadFromDisk := haveLocalState
		splitStorage, ruleBasedStorage, segmentStorage = newProxyStorages(dbInstance, logger, cfg, preloadFromDisk)
	}
	if err := applyRedisCursors(boot, splitStorage, ruleBasedStorage, segmentStorage); err != nil {
		return err
	}
	warnWarmRestoreLargeSegments(logger, boot, splitStorage, ruleBasedStorage)
	if cfg.Storage.Persistent.Filename != "" {
		dbInstance.SetLogger(logger)
		if err := dbInstance.MoveTo(cfg.Storage.Persistent.Filename); err != nil {
			peek.keep = false
			discardBootDB()
			return common.NewInitError(fmt.Errorf("moving boot database to configured persistent file %q: %w", cfg.Storage.Persistent.Filename, err), common.ExitErrorDB)
		}
	}
	if afterRestoreHook != nil {
		afterRestoreHook(splitStorage)
	}
	// The boot report is shown after boot by the admin observability and health routes. It is always set on this
	// path, whatever the boot source.
	bootReport := &redisstate.BootReportHolder{}
	bootReport.Set(newBootReport(boot, haveLocalState, bootStart, splitStorage, ruleBasedStorage, segmentStorage))
	// In lease mode the writer source stays closed until this process completes its first cloud sync, whatever the
	// boot source (D11). The writer acquires the lease only after the gate opens, so a stale snapshot or Bolt boot never
	// writes to Redis and never blocks a fresher proxy. With Redis disabled the gate is unused.
	redisGate := newSourceGate(false)
	redisWriter, err := setupRedisState(cfg, logger, splitStorage, ruleBasedStorage, segmentStorage, redisGate)
	if err != nil {
		return err
	}
	if redisWriter != nil {
		defer stopRedisState(redisWriter, logger, stopWaitBound(cfg.Storage.Redis, cfg.Storage.Redis.Connection))
	}
	largeSegmentStorage := inmemory.NewLargeSegmentsStorage()

	// Local telemetry
	tbufferSize := int(cfg.Sync.Advanced.TelemetryBuffer)
	tworkers := int(cfg.Sync.Advanced.TelemetryWorkers)

	localTelemetryStorage := storage.NewTimeslicedProxyEndpointTelemetry(
		storage.NewProxyTelemetryFacade(),
		cfg.Observability.TimeSliceWidthSecs,
		int(cfg.Observability.MaxTimeSliceCount),
	)

	// Healcheck Monitor
	splitsConfig, segmentsConfig, lsConfig := getAppCounterConfigs()
	appMonitor := hcApplication.NewMonitorImp(splitsConfig, segmentsConfig, &lsConfig, nil, logger)
	servicesMonitor := hcServices.NewMonitorImp(getServicesCountersConfig(*advanced), logger)
	registerRedisHealthIfWriter(servicesMonitor, redisWriter)

	// Creating Workers and Tasks
	telemetryRecorder := api.NewHTTPTelemetryRecorder(cfg.Apikey, *advanced, logger)
	telemetryConfigTask := pTasks.NewTelemetryConfigFlushTask(telemetryRecorder, logger, 1, tbufferSize, tworkers)
	telemetryUsageTask := pTasks.NewTelemetryUsageFlushTask(telemetryRecorder, logger, 1, tbufferSize, tworkers)
	telemetryKeysClientSideTask := pTasks.NewTelemetryKeysClientSideFlushTask(telemetryRecorder, logger, 1, tbufferSize, tworkers)
	telemetryKeysServerSideTask := pTasks.NewTelemetryKeysServerSideFlushTask(telemetryRecorder, logger, 1, tbufferSize, tworkers)

	// impression bulks & counts - events
	ibufferSize := int(cfg.Sync.Advanced.ImpressionsBuffer)
	iworkers := int(cfg.Sync.Advanced.ImpressionsWorkers)
	impressionRecorder := api.NewHTTPImpressionRecorder(cfg.Apikey, *advanced, logger)
	impressionTask := pTasks.NewImpressionsFlushTask(impressionRecorder, logger, 1, ibufferSize, iworkers)
	impressionCountTask := pTasks.NewImpressionCountFlushTask(impressionRecorder, logger, 1, ibufferSize, iworkers)
	eventsRecorder := api.NewHTTPEventsRecorder(cfg.Apikey, *advanced, logger)
	eventsTask := pTasks.NewEventsFlushTask(eventsRecorder, logger, 1, int(cfg.Sync.Advanced.EventsBuffer), int(cfg.Sync.Advanced.EventsWorkers))

	ruleBuilder := grammar.NewRuleBuilder(
		segmentStorage,
		ruleBasedStorage,
		largeSegmentStorage,
		adminCommon.ProxyFeatureFlagsRules,
		adminCommon.ProducerRuleBasedSegmentRules,
		logger,
		nil)

	// setup feature flags, segments & local telemetry API interactions
	workers := synchronizer.Workers{
		SplitUpdater: caching.NewCacheAwareSplitSync(splitStorage, ruleBasedStorage, splitAPI.SplitFetcher, logger, localTelemetryStorage, httpCache, appMonitor, flagSetsFilter, advanced.FlagsSpecVersion, ruleBuilder),
		SegmentUpdater: caching.NewCacheAwareSegmentSync(splitStorage, segmentStorage.SyncStorage(), ruleBasedStorage, splitAPI.SegmentFetcher, logger, localTelemetryStorage, httpCache,
			appMonitor),
		TelemetryRecorder: telemetry.NewTelemetrySynchronizer(localTelemetryStorage, telemetryRecorder, splitStorage, segmentStorage, logger,
			metadata, localTelemetryStorage),
		LargeSegmentUpdater: caching.NewCacheAwareLargeSegmentSync(splitStorage, largeSegmentStorage, splitAPI.LargeSegmentFetcher, logger, localTelemetryStorage, httpCache, appMonitor),
	}

	// setup periodic tasks in case streaming is disabled or we need to fall back to polling
	stasks := synchronizer.SplitTasks{
		SplitSyncTask: tasks.NewFetchSplitsTask(workers.SplitUpdater, int(cfg.Sync.SplitRefreshRateMs/1000), logger),
		SegmentSyncTask: tasks.NewFetchSegmentsTask(workers.SegmentUpdater, int(cfg.Sync.SegmentRefreshRateMs/1000), advanced.SegmentWorkers,
			advanced.SegmentQueueSize, logger, appMonitor),
		TelemetrySyncTask:        tasks.NewRecordTelemetryTask(workers.TelemetryRecorder, int(cfg.Sync.Advanced.InternalMetricsRateMs), logger),
		ImpressionSyncTask:       impressionTask,
		ImpressionsCountSyncTask: impressionCountTask,
		EventSyncTask:            eventsTask,
		LargeSegmentSyncTask:     tasks.NewFetchLargeSegmentsTask(workers.LargeSegmentUpdater, splitStorage, advanced.LargeSegment.RefreshRate, advanced.LargeSegment.Workers, advanced.LargeSegment.QueueSize, logger, appMonitor),
	}

	// Creating Synchronizer for tasks
	sync := ssync.NewSynchronizer(*advanced, stasks, workers, logger, nil, []tasks.Task{telemetryConfigTask, telemetryUsageTask, telemetryKeysClientSideTask, telemetryKeysServerSideTask})

	mstatus := make(chan int, 1)
	syncManager, err := synchronizer.NewSynchronizerManager(
		&stopAwareSynchronizer{Synchronizer: sync, health: bootAdminServer.health},
		stopQuietLogger{LoggerInterface: logger},
		*advanced,
		splitAPI.AuthClient,
		splitStorage,
		mstatus,
		localTelemetryStorage,
		metadata,
		&clientKey,
		appMonitor,
	)
	if err != nil {
		return common.NewInitError(fmt.Errorf("error instantiating sync manager: %w", err), common.ExitTaskInitialization)
	}
	// An error return after the sync tasks start must stop them before the deferred boot db discard runs (defers run
	// last in first out), otherwise they keep writing into a closed db. Stop is a no-op if the manager never ran.
	defer func() {
		if !keepBootDB {
			syncManager.Stop()
		}
	}()

	// Try to start bg sync in BG with unlimited retries (when a valid snapshot is provided),
	// the passed function is invoked upon initialization completion
	// If no valid snapshot is provided and init fails, `errUnrecoverable` is returned and application execution is aborted
	// health monitors are only started after successful init (otherwise they'll fail if the app doesn't sync correctly within the
	/// specified refresh period)
	before := time.Now()
	var initialRetry *initialSyncRetry
	initialRetry, err = startBGSync(syncManager, mstatus, firstSyncMayRetry(haveLocalState, boot), func() {
		bootAdminServer.health.completeInitialSync(func() {
			bootReport.MarkInitialSyncComplete()
			liftRestoreState(logger, splitStorage, ruleBasedStorage, segmentStorage, exportDebt)
			logger.Info("Synchronizer tasks started")
			// Opens the writer gate. In lease mode the writer's own Start resync runs against the populated source, because the
			// gate opens before any acquire, so no second resync is scheduled (D11).
			redisGate.open()
			appMonitor.Start()
			servicesMonitor.Start()
			flagSetsAfterSanitize, _ := flagsets.SanitizeMany(cfg.FlagSetsFilter)
			workers.TelemetryRecorder.SynchronizeConfig(
				telemetry.InitConfig{
					AdvancedConfig: *advanced,
					TaskPeriods: conf.TaskPeriods{
						SplitSync:     int(cfg.Sync.SplitRefreshRateMs / 1000),
						SegmentSync:   int(cfg.Sync.SegmentRefreshRateMs / 1000),
						TelemetrySync: int(cfg.Sync.Advanced.InternalMetricsRateMs / 1000),
					},
					ListenerEnabled: cfg.Integrations.ImpressionListener.Endpoint != "",
					FlagSetsTotal:   int64(len(cfg.FlagSetsFilter)),
					FlagSetsInvalid: int64(len(cfg.FlagSetsFilter) - len(flagSetsAfterSanitize)),
				},
				time.Since(before).Milliseconds(),
				map[string]int64{cfg.Apikey: 1},
				nil,
			)
		})
	})
	switch err {
	case errRetrying:
		logger.Warning("Failed to perform initial sync with Split servers but continuing from snapshot. Will keep retrying in BG")
	case errUnrecoverable:
		logger.Error("Initial synchronization failed. Either Split is unreachable or the SDK key is incorrect. Aborting execution.")
		return common.NewInitError(fmt.Errorf("error instantiating sync manager: %w", err), common.ExitTaskInitialization)
	}

	rtm := common.NewRuntime(true, syncManager, logger, "Split Proxy", nil, nil, appMonitor, servicesMonitor)
	storages := adminCommon.Storages{
		SplitStorage:             splitStorage,
		SegmentStorage:           segmentStorage,
		LocalTelemetryStorage:    localTelemetryStorage,
		LargeSegmentStorage:      largeSegmentStorage,
		RuleBasedSegmentsStorage: ruleBasedStorage,
	}
	if redisWriter != nil {
		storages.RedisState = redisWriter
	}
	storages.BootReport = bootReport

	// --------------------------- ADMIN DASHBOARD ------------------------------
	cfgForAdmin := *cfg
	hash := util.HashAPIKey(cfgForAdmin.Apikey + cfg.FlagSpecVersion + strings.Join(cfg.FlagSetsFilter, "::"))
	cfgForAdmin.Apikey = logging.ObfuscateAPIKey(cfgForAdmin.Apikey)
	maskAdminConfigSecrets(&cfgForAdmin)

	adminTLSConfig, err := util.TLSConfigForServer(&cfg.Admin.TLS)
	if err != nil {
		return common.NewInitError(fmt.Errorf("error setting up proxy TLS config: %w", err), common.ExitTLSError)
	}

	adminServer, err := admin.NewServer(&admin.Options{
		Host:              cfg.Admin.Host,
		Port:              int(cfg.Admin.Port),
		Name:              "Split Proxy dashboard",
		Proxy:             true,
		Username:          cfg.Admin.Username,
		Password:          cfg.Admin.Password,
		Logger:            logger,
		Storages:          storages,
		Runtime:           rtm,
		Snapshotter:       dbInstance,
		HcAppMonitor:      appMonitor,
		HcServicesMonitor: servicesMonitor,
		FullConfig:        cfgForAdmin,
		TLS:               adminTLSConfig,
		ProbeReadiness:    bootAdminServer.health,
		FlagSpecVersion:   cfg.FlagSpecVersion,
		FlagSetsFilter:    cfg.FlagSetsFilter,
		Hash:              strconv.Itoa(int(hash)),

		SnapshotExportGuard: onlineSnapshotExportGuard(logger, splitStorage, ruleBasedStorage, segmentStorage, exportDebt),
	})
	if err != nil {
		return common.NewInitError(fmt.Errorf("error starting admin server: %w", err), common.ExitAdminError)
	}
	tlsConfig, err := util.TLSConfigForServer(&cfg.Server.TLS)
	if err != nil {
		return common.NewInitError(fmt.Errorf("error setting up proxy TLS config: %w", err), common.ExitTLSError)
	}

	proxyOptions := &Options{
		Logger:                      logger,
		Host:                        cfg.Server.Host,
		Port:                        int(cfg.Server.Port),
		APIKeys:                     cfg.Server.ClientApikeys,
		ImpressionListener:          nil,
		DebugOn:                     strings.ToLower(cfg.Logging.Level) == "debug" || strings.ToLower(cfg.Logging.Level) == "verbose",
		SplitFetcher:                splitAPI.SplitFetcher,
		ProxySplitStorage:           splitStorage,
		ProxySegmentStorage:         segmentStorage,
		ProxyRBSegmentStorage:       ruleBasedStorage,
		ImpressionsSink:             impressionTask,
		ImpressionCountSink:         impressionCountTask,
		EventsSink:                  eventsTask,
		TelemetryConfigSink:         telemetryConfigTask,
		TelemetryUsageSink:          telemetryUsageTask,
		TelemetryKeysClientSideSink: telemetryKeysClientSideTask,
		TelemetryKeysServerSideSink: telemetryKeysServerSideTask,
		Telemetry:                   localTelemetryStorage,
		Cache:                       httpCache,
		TLSConfig:                   tlsConfig,
		FlagSets:                    cfg.FlagSetsFilter,
		FlagSetsStrictMatching:      cfg.FlagSetStrictMatching,
		ProxyLargeSegmentStorage:    largeSegmentStorage,
		SpecVersion:                 cfg.FlagSpecVersion,
	}

	if ilcfg := cfg.Integrations.ImpressionListener; ilcfg.Endpoint != "" {
		var err error
		proxyOptions.ImpressionListener, err = newImpressionListener(ilcfg.Endpoint, int(ilcfg.QueueSize))
		if err != nil {
			return common.NewInitError(fmt.Errorf("error instantiating impression listener: %w", err), common.ExitTaskInitialization)
		}
		proxyOptions.ImpressionListener.Start()
		defer stopImpressionListener(logger, proxyOptions.ImpressionListener)
	}

	proxyAPI := New(proxyOptions)
	sdkServeResult, err := serveProxySDK(proxyAPI, bootAdminServer.health, func() {
		if initialRetry != nil {
			rtm.SetShutdownHook(func() {
				bootAdminServer.health.stop()
				initialRetry.Stop()
			})
		} else {
			rtm.SetShutdownHook(bootAdminServer.health.stop)
		}
		rtm.RegisterShutdownHandler()
		bootAdminServer.promote(adminServer.Handler())
	})
	if err != nil {
		return err
	}
	if initialRetry != nil && bootAdminServer.health.canCompleteInitialSync() {
		initialRetry.Start()
	}
	// Past this point the process serves until shutdown, so the restored boot DB is kept.
	keepBootDB = true
	shutdownDone := make(chan struct{})
	go func() {
		rtm.Block()
		close(shutdownDone)
	}()
	select {
	case <-shutdownDone:
		closeSDKOnShutdown(logger, proxyAPI, sdkServeResult)
		return nil
	case serveErr := <-sdkServeResult:
		bootAdminServer.health.stop()
		rtm.Shutdown()
		if serveErr == nil || errors.Is(serveErr, http.ErrServerClosed) {
			return common.NewInitError(errors.New("proxy SDK server stopped unexpectedly"), common.ExitTaskInitialization)
		}
		return serveErr
	}
}

var (
	errRetrying      = errors.New("error but snapshot available")
	errUnrecoverable = errors.New("error and no snapshot available")
)

// stopImpressionListener stops the listener without waiting for its in-flight post, which has no HTTP client timeout.
func stopImpressionListener(logger logging.LoggerInterface, l impressionlistener.ImpressionBulkListener) {
	if err := l.Stop(false); err != nil && !errors.Is(err, impressionlistener.ErrNotRunning) {
		logger.Error(fmt.Sprintf("stopping the impression listener: %v", err))
	}
}

// maskedSecret replaces non-empty credentials in the config served by the admin API.
const maskedSecret = "********"

// maskAdminConfigSecrets masks the credentials in the config served by the admin API: the Redis
// state connection credentials (username, password, TLS client key), the admin password, the Slack webhook
// (its URL carries a secret token) and the client apikeys. It mutates only the struct it is given, so callers pass a value copy of the
// config. The apikeys slice is replaced rather than edited, because the copy shares its backing
// array with the live config.
func maskAdminConfigSecrets(cfg *pconf.Main) {
	conn := &cfg.Storage.Redis.Connection
	for _, secret := range []*string{&conn.Username, &conn.Pass, &conn.TLSClientKey, &cfg.Storage.Redis.OfflineFingerprint, &cfg.Admin.Password, &cfg.Integrations.Slack.Webhook} {
		if *secret != "" {
			*secret = maskedSecret
		}
	}
	if cfg.Server.ClientApikeys != nil {
		masked := make([]string, len(cfg.Server.ClientApikeys))
		for i, key := range cfg.Server.ClientApikeys {
			masked[i] = key
			if key != "" {
				masked[i] = maskedSecret
			}
		}
		cfg.Server.ClientApikeys = masked
	}
}

// redisBootIsLocalState reports whether a boot decision gives the proxy a complete local state: a valid Redis restore
// with no skipped segment. It gates the preload (R8). A skipped segment is
// missing data, not a removal, so the writer must not treat it as complete. It does not decide the retry of a failed
// first cloud sync; firstSyncMayRetry does.
func redisBootIsLocalState(boot BootDecision) bool {
	return boot.Source == BootSourceRedis && boot.State != nil && len(boot.State.SkippedSegments) == 0
}

// errSnapshotConfigMismatch reports a snapshot made for another apikey, flag spec version or flag sets filter.
var errSnapshotConfigMismatch = errors.New("snapshot cfg (apikey, version, flagsets) does not match the provided one")

// newBootReport builds the latched report from records accepted by the selected restore path.
func newBootReport(boot BootDecision, restoredLocalState bool, start time.Time, splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, segs *storage.ProxySegmentStorageImpl) redisstate.BootReport {
	report := redisstate.BootReport{
		Source:         string(boot.Source),
		BootMode:       "online",
		Reason:         boot.Reason,
		BootDurationMs: time.Since(start).Milliseconds(),
	}
	switch boot.Source {
	case BootSourceRedis:
		report.SkippedSegments = boot.Summary().SkippedSegments
		if boot.Restore.Known {
			report.Flags = boot.Restore.Flags
			report.RuleBasedSegments = boot.Restore.RuleBasedSegments
			report.Segments = boot.Restore.Segments
		} else {
			report.Flags = len(splits.SplitNames())
			report.RuleBasedSegments = rbs.RestoreCount()
			report.Segments = len(segs.NamesAndCount())
		}
	case BootSourceSnapshotFile:
		if restoredLocalState {
			report.Flags = splits.RestoreCount()
			report.RuleBasedSegments = rbs.RestoreCount()
			report.Segments, report.SkippedSegments = segs.RestoreStats()
		}
	}
	if boot.Source == BootSourceSnapshotFile && !restoredLocalState {
		report.Source = string(BootSourceCold)
	}
	return report
}

// snapshotPeek holds the temporary copy of the snapshot file used to read its change number before redis is compared.
// The copy is removed unless keep is set, which start sets once the real database opened on it.
type snapshotPeek struct {
	payload []byte
	logger  logging.LoggerInterface
	path    string // temporary file, empty until written
	keep    bool
	err     error // why the snapshot file cannot be opened, nil otherwise
}

var removeSnapshotFile = os.Remove

// closeSDKOnShutdown closes the SDK server after a normal shutdown and logs a close or serve failure. A server stopped by
// Close reports http.ErrServerClosed, which is not a failure.
func closeSDKOnShutdown(logger logging.LoggerInterface, api interface{ Close() error }, sdkServeResult <-chan error) {
	if err := api.Close(); err != nil {
		logger.Error(fmt.Sprintf("error closing the proxy SDK server on shutdown: %v", err))
	}
	if err := <-sdkServeResult; err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error(fmt.Sprintf("proxy SDK server failed on shutdown: %v", err))
	}
}

// changeNumber writes the payload to a temporary file and returns the snapshot's highest flag change number. A write
// failure is an init error (exit ErrorDB); a file that cannot be opened is remembered in err and returned.
func (p *snapshotPeek) changeNumber() (int64, error) {
	path, werr := snapshot.WritePayloadToTmpFile(p.payload)
	p.path = path
	if werr != nil {
		return 0, common.NewInitError(fmt.Errorf("error writing temporary snapshot file: %w", werr), common.ExitErrorDB)
	}
	cn, perr := peekSnapshotFlagCN(path, p.logger)
	if perr != nil {
		p.logger.Warning(fmt.Sprintf("snapshot file is not usable, trying the redis state: %v", perr))
		p.err = perr
		return 0, perr
	}
	return cn, nil
}

// remove deletes the temporary copy unless it is kept. A failure is logged, not fatal (Windows cannot remove an open file).
func (p *snapshotPeek) remove() {
	if p.path == "" || p.keep {
		return
	}
	if rerr := removeSnapshotFile(p.path); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		p.logger.Warning(fmt.Sprintf("error removing the temporary snapshot file %s: %v", p.path, rerr))
	}
	p.path = ""
}

// errCountLogger counts the errors the snapshot collection logs, so undecodable flags are not silently skipped.
type errCountLogger struct {
	logging.LoggerInterface
	errors int
}

func (l *errCountLogger) Error(msg ...interface{}) { l.errors++ }

// peekSnapshotFlagCN opens the snapshot database read-only and returns its highest flag change number, archived flags
// included, like the storage does at preload: 0 or more for a readable bucket, -1 when the flags cannot be read. An
// error means the database cannot be opened. The database is closed before return, so the real open can reuse the path.
func peekSnapshotFlagCN(path string, logger logging.LoggerInterface) (int64, error) {
	db, err := persistent.NewBoltWrapper(path, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return -1, err
	}
	defer func() {
		if cerr := db.Discard(); cerr != nil {
			logger.Warning(fmt.Sprintf("error closing the snapshot database after reading its change number: %v", cerr))
		}
	}()
	counter := &errCountLogger{LoggerInterface: logging.NewLogger(nil)}
	all, err := persistent.NewSplitChangesCollection(db, counter).FetchAll()
	if err != nil {
		if !errors.Is(err, persistent.ErrorBucketNotFound) {
			logger.Warning(fmt.Sprintf("snapshot flags unreadable, comparing as -1: %v", err))
		}
		return -1, nil
	}
	if counter.errors > 0 {
		logger.Warning(fmt.Sprintf("%d feature flags in the snapshot file could not be decoded, comparing as -1", counter.errors))
		return -1, nil
	}
	var cn int64
	for i := range all {
		if all[i].ChangeNumber > cn {
			cn = all[i].ChangeNumber
		}
	}
	return cn, nil
}

// loadBootSnapshot decodes and checks the configured snapshot file and returns its payload. It logs nothing. A missing
// file is returned wrapping snapshot.ErrNonexistantFile.
func loadBootSnapshot(cfg *pconf.Main) ([]byte, error) {
	snap, err := snapshot.DecodeFromFile(cfg.Initialization.Snapshot)
	if err != nil {
		return nil, fmt.Errorf("error parsing snapshot file: %w", err)
	}
	currentHash := util.HashAPIKey(cfg.Apikey + cfg.FlagSpecVersion + strings.Join(cfg.FlagSetsFilter, "::"))
	if snap.Meta().Hash != strconv.Itoa(int(currentHash)) {
		return nil, errSnapshotConfigMismatch
	}
	payload, err := snap.Data()
	if err != nil {
		return nil, fmt.Errorf("error reading snapshot payload: %w", err)
	}
	if err := checkSnapshot(snap.Meta(), payload, cfg.FlagSpecVersion, false); err != nil {
		return nil, err
	}
	return payload, nil
}

// firstSyncMayRetry reports whether a failed first cloud sync is retried in the background instead of exiting. It is
// true for any local state, and also for a valid Redis restore with skipped segments: the first sync fetches the
// skipped segments, so the proxy can serve the restored state while it retries. It is deliberately not
// redisBootIsLocalState, because the preload needs a complete state.
func firstSyncMayRetry(haveLocalState bool, boot BootDecision) bool {
	return haveLocalState || (boot.Source == BootSourceRedis && boot.State != nil)
}

// Cold start (no local state and no Redis restore) retries the first sync a bounded number of times (D7).
const (
	coldStartMaxAttempts = 5
	coldStartBackoffBase = time.Second
	coldStartBackoffCap  = 30 * time.Second
	warmStartBackoffCap  = 10 * time.Minute
)

// coldStartSleep waits between cold start attempts. Tests replace it to avoid real sleeps.
var coldStartSleep = time.Sleep

// coldStartBackoff returns the wait before retry number attempt (1-based): base doubled per attempt, capped.
func coldStartBackoff(attempt int) time.Duration {
	d := coldStartBackoffBase << (attempt - 1)
	if d > coldStartBackoffCap {
		return coldStartBackoffCap
	}
	return d
}

func startBGSync(m synchronizer.Manager, mstatus chan int, haveLocalState bool, onReady func()) (*initialSyncRetry, error) {
	launch := func() <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.Start()
		}()
		return done
	}
	// await waits for the manager's verdict. A nil cancel waits for it alone. The warm retry passes its cancel channel so
	// a shutdown during an in-flight attempt does not leave this goroutine parked on mstatus.
	await := func(cancel <-chan struct{}, done <-chan struct{}) bool {
		var status int
		select {
		case status = <-mstatus:
		case <-cancel:
			return false
		}
		switch status {
		case synchronizer.Ready:
			onReady()
			return true
		case synchronizer.Error:
			// Contract (go-split-commons v10 ManagerImpl.Start, pinned by TestRealManagerStartReturnsAfterError): on a
			// SyncAll failure it sends Error and returns right after, which closes done. Waiting for done here keeps the
			// next Start from overlapping the previous one (see TestColdRetryJoinsPreviousManagerStart). No timeout is
			// applied: an implementation that never returns from Start blocks this retry by design.
			select {
			case <-done:
			case <-cancel:
			}
			return false
		}
		return false // should not reach here TODO:LOG!
	}
	attemptInit := func() bool {
		done := launch()
		return await(nil, done)
	}

	if attemptInit() { // succeeded at first try
		return nil, nil
	}

	if !haveLocalState {
		// A failed sync manager resets its lifecycle, so the same manager can start again.
		for attempt := 1; attempt < coldStartMaxAttempts; attempt++ {
			coldStartSleep(coldStartBackoff(attempt))
			if attemptInit() {
				return nil, nil
			}
		}
		return nil, errUnrecoverable
	}

	retry := &initialSyncRetry{cancel: make(chan struct{})}
	retry.attempt = func() bool {
		var done <-chan struct{}
		if !retry.unlessStopped(func() { done = launch() }) {
			return false
		}
		return await(retry.cancel, done)
	}
	return retry, errRetrying
}

// initialSyncRetry defers warm retries until the SDK socket is bound. Stop prevents future attempts and backoff sleeps,
// and no manager is launched once it has returned.
type initialSyncRetry struct {
	attempt func() bool
	cancel  chan struct{}
	once    sync.Once
	mtx     sync.Mutex // orders manager launches against Stop
}

// unlessStopped runs launch and reports true, unless Stop was already called.
func (r *initialSyncRetry) unlessStopped(launch func()) bool {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	select {
	case <-r.cancel:
		return false
	default:
	}
	launch()
	return true
}

func (r *initialSyncRetry) Start() {
	go func() {
		boff := backoff.New(2, warmStartBackoffCap)
		for {
			select {
			case <-r.cancel:
				return
			default:
			}
			if r.attempt() {
				return
			}
			timer := time.NewTimer(boff.Next())
			select {
			case <-r.cancel:
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

func (r *initialSyncRetry) Stop() {
	if r != nil {
		r.mtx.Lock()
		defer r.mtx.Unlock()
		r.once.Do(func() { close(r.cancel) })
	}
}

func getAppCounterConfigs() (hcAppCounter.ThresholdConfig, hcAppCounter.ThresholdConfig, hcAppCounter.ThresholdConfig) {
	splitsConfig := hcAppCounter.DefaultThresholdConfig("Splits")
	segmentsConfig := hcAppCounter.DefaultThresholdConfig("Segments")
	LargeSegmentsConfig := hcAppCounter.DefaultThresholdConfig("LargeSegments")

	return splitsConfig, segmentsConfig, LargeSegmentsConfig
}

func getServicesCountersConfig(advanced conf.AdvancedConfig) []hcServicesCounter.Config {
	var cfgs []hcServicesCounter.Config

	apiConfig := hcServicesCounter.DefaultConfig("API", advanced.SdkURL, "/version")
	eventsConfig := hcServicesCounter.DefaultConfig("Events", advanced.EventsURL, "/version")
	authConfig := hcServicesCounter.DefaultConfig("Auth", advanced.AuthServiceURL, "/health")

	telemetryURL, err := url.Parse(advanced.TelemetryServiceURL)
	if err != nil {
		log.Fatal(err)
	}
	telemetryConfig := hcServicesCounter.DefaultConfig("Telemetry", fmt.Sprintf("%s://%s", telemetryURL.Scheme, telemetryURL.Host), "/health")

	streamingURL, err := url.Parse(advanced.StreamingServiceURL)
	if err != nil {
		log.Fatal(err)
	}
	streamingConfig := hcServicesCounter.DefaultConfig("Streaming", fmt.Sprintf("%s://%s", streamingURL.Scheme, streamingURL.Host), "/health")

	return append(cfgs, telemetryConfig, authConfig, apiConfig, eventsConfig, streamingConfig)
}

// exportDebtState tracks the skipped segments a snapshot export must wait for. owed is set at preload. synced is set by
// the first successful sync; until then owed always refuses, since a Redis restore skip is not in Bolt to re-read.
type exportDebtState struct {
	owed   atomic.Bool
	synced atomic.Bool
}

// settle re-reads the stored segments and clears the debt once none is undecodable. It returns how many are, and the
// read error if the segments could not be read.
func (d *exportDebtState) settle(segs *storage.ProxySegmentStorageImpl) (int, error) {
	skipped, err := segs.UndecodableRecords()
	if err == nil && skipped == 0 {
		d.owed.Store(false)
	}
	return skipped, err
}

// onlineSnapshotExportGuard refuses a snapshot export while any restore cap is active or a skipped segment is owed. Every
// cap is installed before the admin server starts, so only lifting can change the answer afterwards. After the first
// sync each export request re-reads the stored segments while the debt is owed.
func onlineSnapshotExportGuard(
	logger logging.LoggerInterface,
	splitStorage *storage.ProxySplitStorageImpl,
	ruleBasedStorage *storage.ProxyRuleBasedSegmentsStorageImpl,
	segmentStorage *storage.ProxySegmentStorageImpl,
	exportDebt *exportDebtState,
) func() bool {
	return func() bool {
		if splitStorage.RestoreCapActive() || ruleBasedStorage.RestoreCapActive() || segmentStorage.RestoreCapActive() {
			return true
		}
		if !exportDebt.owed.Load() {
			return false
		}
		if !exportDebt.synced.Load() {
			return true
		}
		skipped, err := exportDebt.settle(segmentStorage)
		if err != nil {
			logger.Warning(fmt.Sprintf("snapshot export stays unavailable, the stored segments could not be read: %v", err))
		}
		return err != nil || skipped > 0
	}
}

// liftRestoreState runs the successful first-sync lift: it lifts the restore caps, and clears the export debt once no
// stored segment record is undecodable. The boot report and the storage skip counts are latched at preload and stay as
// they were.
func liftRestoreState(logger logging.LoggerInterface, splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, segs *storage.ProxySegmentStorageImpl, exportDebt *exportDebtState) {
	liftRestoreTillCaps(splits, rbs, segs)
	exportDebt.synced.Store(true)
	if !exportDebt.owed.Load() {
		return
	}
	skipped, err := exportDebt.settle(segs)
	if err != nil {
		logger.Warning(fmt.Sprintf("snapshot export stays unavailable, the stored segments could not be read: %v", err))
		return
	}
	if skipped > 0 {
		logger.Warning(fmt.Sprintf("snapshot export stays unavailable, %d stored segments are still undecodable", skipped))
	}
}

// flagRecordsError refuses a snapshot whose flags or rule-based segments hold undecodable records. Such a snapshot is not
// eligible, online or offline.
func flagRecordsError(flags, rbs int) error {
	if flags > 0 || rbs > 0 {
		return fmt.Errorf("snapshot is not eligible: %d undecodable feature flags and %d undecodable rule-based segments", flags, rbs)
	}
	return nil
}

// checkSnapshotEligibility reads a snapshot payload the way the preload does and returns its undecodable segments. An
// undecodable flag or rule-based segment makes the snapshot ineligible. The first sync recovers the segments, so they
// are not an error here. The payload is written to a temporary copy that is removed before return. A copy that cannot
// be written or opened makes the snapshot ineligible, since its flag/RBS refusal and segment export debt are unknown.
func checkSnapshotEligibility(payload []byte, logger logging.LoggerInterface) (int, error) {
	dbpath, err := snapshot.WritePayloadToTmpFile(payload)
	if err != nil {
		return 0, common.NewInitError(fmt.Errorf("error writing temporary snapshot eligibility copy: %w", err), common.ExitErrorDB)
	}
	defer func() {
		if rerr := removeSnapshotFile(dbpath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			logger.Warning(fmt.Sprintf("error removing the temporary snapshot file %s: %v", dbpath, rerr))
		}
	}()
	db, err := persistent.NewBoltWrapper(dbpath, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return 0, common.NewInitError(fmt.Errorf("error opening temporary snapshot eligibility copy: %w", err), common.ExitErrorDB)
	}
	defer func() {
		if cerr := db.Discard(); cerr != nil {
			logger.Warning(fmt.Sprintf("error closing the snapshot database after the eligibility check: %v", cerr))
		}
	}()

	// A missing bucket holds no records, so it is not an error.
	_, flags, err := persistent.NewSplitChangesCollection(db, logger).FetchAllWithStats()
	if err != nil && !errors.Is(err, persistent.ErrorBucketNotFound) {
		return 0, fmt.Errorf("error reading snapshot flags: %w", err)
	}
	_, rbs, err := persistent.NewRBChangesCollection(db, logger).FetchAllWithStats()
	if err != nil && !errors.Is(err, persistent.ErrorBucketNotFound) {
		return 0, fmt.Errorf("error reading snapshot rule-based segments: %w", err)
	}
	_, segments, err := persistent.NewSegmentChangesCollection(db, logger).FetchAllWithStats()
	if err != nil && !errors.Is(err, persistent.ErrorBucketNotFound) {
		return 0, fmt.Errorf("error reading snapshot segments: %w", err)
	}
	return segments, flagRecordsError(flags, rbs)
}
