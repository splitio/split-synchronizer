package conf

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/common/conf"

	cconf "github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/service/api/specs"
)

// Main configuration options
type Main struct {
	Apikey                string            `json:"apikey" s-cli:"apikey" s-def:"" s-desc:"Split server side SDK key"`
	IPAddressEnabled      bool              `json:"ipAddressEnabled" s-cli:"ip-address-enabled" s-def:"true" s-desc:"Bundle host's ip address when sending data to Split"`
	FlagSetsFilter        []string          `json:"flagSetsFilter" s-cli:"flag-sets-filter" s-def:"" s-desc:"Flag Sets Filter provided"`
	FlagSetStrictMatching bool              `json:"flagSetStrictMatching" s-cli:"flag-sets-strict-matching" s-def:"false" s-desc:"filter sets not present in cache when building splitChanges responses"`
	Initialization        Initialization    `json:"initialization" s-nested:"true"`
	Server                Server            `json:"server" s-nested:"true"`
	Admin                 conf.Admin        `json:"admin" s-nested:"true"`
	Storage               Storage           `json:"storage" s-nested:"true"`
	Sync                  Sync              `json:"sync" s-nested:"true"`
	Integrations          conf.Integrations `json:"integrations" s-nested:"true"`
	Logging               conf.Logging      `json:"logging" s-nested:"true"`
	Healthcheck           Healthcheck       `json:"healthcheck" s-nested:"true"`
	Observability         Observability     `json:"observability" s-nested:"true"`
	FlagSpecVersion       string            `json:"flagSpecVersion" s-cli:"flag-spec-version" s-def:"1.3" s-desc:"Spec version for flags"`
	Offline               bool              `json:"offline" s-cli:"offline" s-def:"false" s-desc:"Serve a snapshot without contacting FME. Requires a snapshot and an empty SDK key"`
	MultiEnvironment      MultiEnvironment  `json:"multiEnvironment" s-nested:"true"`
}

// BuildAdvancedConfig generates a commons-compatible advancedconfig with default + overriden parameters
func (m *Main) BuildAdvancedConfig() *cconf.AdvancedConfig {
	tmp := conf.InitAdvancedOptions(true) // defaults + url overrides
	tmp.HTTPTimeout = int(m.Sync.Advanced.HTTPTimeoutMs / 1000)
	tmp.ImpressionsQueueSize = int(m.Sync.Advanced.ImpressionsBuffer / 1000)
	tmp.EventsQueueSize = int(m.Sync.Advanced.EventsBuffer)
	tmp.StreamingEnabled = m.Sync.Advanced.StreamingEnabled
	tmp.StreamingForceHTTP1 = m.Sync.Advanced.StreamingForceHTTP1
	tmp.SplitsRefreshRate = int(m.Sync.SplitRefreshRateMs / 1000)
	tmp.SegmentsRefreshRate = int(m.Sync.SegmentRefreshRateMs / 1000)
	tmp.LargeSegment.LazyLoad = m.Sync.Advanced.LargeSegmentLazyLoad
	tmp.LargeSegment.RefreshRate = int(m.Sync.LargeSegmentRefreshRateMs / 1000)
	tmp.LargeSegment.Version = specs.LARGESEGMENT_V10
	return tmp
}

// Initialization configuration options
type Initialization struct {
	TimeoutMs         int64  `json:"timeoutMS" s-cli:"timeout-ms" s-def:"10000" s-desc:"How long to wait until the synchronizer is ready"`
	Snapshot          string `json:"snapshot" s-cli:"snapshot" s-def:"" s-desc:"Snapshot file to use as a starting point"`
	ForceFreshStartup bool   `json:"forceFreshStartup" s-cli:"force-fresh-startup" s-def:"false" s-desc:"Wipe storage before starting the synchronizer. Not valid in offline mode when redis state is enabled"`
	OverridesFile     string `json:"overridesFile" s-cli:"overrides-file" s-def:"" s-desc:"YAML file of treatment overrides (offline mode only)"`
}

// Server configuration options
type Server struct {
	ClientApikeys  []string `json:"apikeys" s-cli:"client-apikeys" s-def:"SDK_API_KEY" s-desc:"Apikeys that clients connecting to this proxy will use."`
	Host           string   `json:"host" s-cli:"server-host" s-def:"0.0.0.0" s-desc:"Host/IP to start the proxy server on"`
	Port           int64    `json:"port" s-cli:"server-port" s-def:"3000" s-desc:"Port to listten for incoming requests from SDKs"`
	CacheSize      int64    `json:"httpCacheSize" s-cli:"http-cache-size" s-def:"1000000" s-desc:"How many responses to cache"`
	MaxConnections int64    `json:"maxConnections" s-cli:"server-max-connections" s-def:"1024" s-desc:"Maximum open client connections before authentication"`
	WriteTimeoutMs int64    `json:"writeTimeoutMs" s-def:"30000" s-desc:"Maximum response write time in milliseconds"`
	TLS            conf.TLS `json:"tls" s-nested:"true" s-cli-prefix:"server"`
}

// maxHTTPCacheSize caps the number of cached responses, which bounds startup allocation.
const maxHTTPCacheSize = 1 << 22

// Upper bounds that keep a mistyped value from disabling the pre-auth protections.
const (
	maxServerConnections    = 1 << 20
	maxServerWriteTimeoutMs = int64(10 * time.Minute / time.Millisecond)
)

// Validate rejects invalid HTTP cache and pre-auth resource bounds.
func (s *Server) Validate() error {
	if s.MaxConnections <= 0 {
		return fmt.Errorf("server.maxConnections must be positive, got %d", s.MaxConnections)
	}
	if s.MaxConnections > maxServerConnections {
		return fmt.Errorf("server.maxConnections must not exceed %d, got %d", maxServerConnections, s.MaxConnections)
	}
	if s.WriteTimeoutMs <= 0 {
		return fmt.Errorf("server.writeTimeoutMs must be positive, got %d", s.WriteTimeoutMs)
	}
	if s.WriteTimeoutMs > maxServerWriteTimeoutMs {
		return fmt.Errorf("server.writeTimeoutMs must not exceed %d, got %d", maxServerWriteTimeoutMs, s.WriteTimeoutMs)
	}
	if s.CacheSize < 0 {
		return fmt.Errorf("server.httpCacheSize must not be negative, got %d", s.CacheSize)
	}
	if s.CacheSize > maxHTTPCacheSize {
		return fmt.Errorf("server.httpCacheSize must not exceed %d, got %d", maxHTTPCacheSize, s.CacheSize)
	}
	return nil
}

// Storage configuration options
type Storage struct {
	Volatile   Volatile   `json:"volatile" s-nested:"true"`
	Persistent Persistent `json:"persistent" s-nested:"true"`
	Redis      RedisState `json:"redis" s-nested:"true"`
}

// RedisState configuration options (the proxy writes its state to Redis; the proxy reads it back at boot).
// The proxy state keys have no TTL and the reader cannot detect keys evicted by Redis, so the database must use
// maxmemory-policy noeviction (or have no maxmemory limit).
type RedisState struct {
	Enabled            bool       `json:"enabled" s-cli:"redis-state-enabled" s-def:"false" s-desc:"Write the proxy state to Redis and read it back at boot. With Redis enabled and online, proxies sharing a namespace elect one writer through a lease in Redis (needs permission to run EVAL/EVALSHA and SET/DEL); the other proxies only read Redis at boot. The Redis wipe of force-fresh-startup happens when this proxy first becomes the writer. The Redis database must not evict keys (maxmemory-policy noeviction)"`
	Namespace          string     `json:"namespace" s-cli:"redis-state-namespace" s-def:"" s-desc:"Optional readable name for this environment in Redis (letters, digits, - and _); default is a hash of the API key, so proxies with the same API key share it. Proxies with the same namespace and API key share one writer chosen by lease; the fingerprint changes with the flag sets and the flag spec version, so proxies must use the same ones"`
	RetentionHours     int64      `json:"retentionHours" s-cli:"redis-state-retention-hours" s-def:"168" s-desc:"How long removed flags and rule-based segments stay in Redis; removed segment keys are kept (1 to 2562047 hours)"`
	WriteMaxAttempts   int64      `json:"writeMaxAttempts" s-cli:"redis-state-write-max-attempts" s-def:"3" s-desc:"Attempts per Redis write (1 to 100) before the change is dropped; the next resync repairs a dropped change"`
	WriteBackoffMaxMs  int64      `json:"writeBackoffMaxMs" s-cli:"redis-state-write-backoff-max-ms" s-def:"60000" s-desc:"Maximum wait between Redis write attempts in milliseconds (1 to 3600000)"`
	MaxPendingChanges  int64      `json:"maxPendingChanges" s-cli:"redis-state-max-pending-changes" s-def:"3000000" s-desc:"Queued changes (1 to 10000000) above which the queue is dropped, the affected entities stop advancing in Redis and a resync is scheduled"`
	ChunkSize          int64      `json:"chunkSize" s-cli:"redis-state-chunk-size" s-def:"1000" s-desc:"Entities written per Redis script call (1 to 10000)"`
	PurgeBatch         int64      `json:"purgeBatch" s-cli:"redis-state-purge-batch" s-def:"500" s-desc:"Expired entries removed per Redis purge script call (1 to 5000)"`
	StopTimeoutMs      int64      `json:"stopTimeoutMs" s-cli:"redis-state-stop-timeout-ms" s-def:"10000" s-desc:"Maximum time to drain queued Redis writes on shutdown (1 to 60000); the process manager grace period must exceed it plus the other shutdown stops"`
	LeaseTtlMs         int64      `json:"leaseTtlMs" s-cli:"redis-state-lease-ttl-ms" s-def:"15000" s-desc:"Lease time to live in milliseconds (6000 to 3600000). The renew interval is a third of it. A proxy that cannot renew stops writing before the lease expires; lower values fail over faster"`
	OfflineFingerprint string     `json:"offlineFingerprint" s-cli:"redis-state-offline-fingerprint" s-def:"" s-desc:"Offline mode only: the fingerprint of the environment that wrote the Redis state (copy it from the redis state writer log line of the online proxy). It is derived from the API key, flag spec version and flag sets, so treat it as sensitive"`
	Connection         conf.Redis `json:"connection" s-nested:"true"`
}

// Volatile storage configuration options
type Volatile struct {
}

// Persistent storage configuration options
type Persistent struct {
	Filename string `json:"filename" s-cli:"persistent-storage-fn" s-def:"" s-desc:"Where to store flags & user-generated data. (Default: temporary file)"`
}

// Sync configuration options
type Sync struct {
	SplitRefreshRateMs        int64        `json:"splitRefreshRateMs" s-cli:"split-refresh-rate-ms" s-def:"60000" s-desc:"How often to refresh feature flags"`
	SegmentRefreshRateMs      int64        `json:"segmentRefreshRateMs" s-cli:"segment-refresh-rate-ms" s-def:"60000" s-desc:"How often to refresh segments"`
	LargeSegmentRefreshRateMs int64        `json:"largeSegmentRefreshRateMs" s-cli:"largesegment-refresh-rate-ms" s-def:"600000" s-desc:"How often to refresh large segments"`
	Advanced                  AdvancedSync `json:"advanced" s-nested:"true"`
}

// AdvancedSync configuration options
type AdvancedSync struct {
	StreamingEnabled      bool  `json:"streamingEnabled" s-cli:"streaming-enabled" s-def:"true" s-desc:"Enable/disable streaming functionality"`
	StreamingForceHTTP1   bool  `json:"streamingForceHttp1" s-cli:"streaming-force-http1" s-def:"false" s-desc:"Pin the streaming (SSE) connection to HTTP/1.1 (default is HTTP/2)"`
	HTTPTimeoutMs         int64 `json:"httpTimeoutMs" s-cli:"http-timeout-ms" s-def:"30000" s-desc:"Total HTTP request timeout in milliseconds; accepted values are floored to whole seconds"`
	ImpressionsBuffer     int64 `json:"impressionsBufferSize" s-cli:"impressions-buffer-size" s-def:"500" s-desc:"How many impressions bulks to keep in memory"`
	EventsBuffer          int64 `json:"eventsBufferSize" s-cli:"events-buffer-size" s-def:"500" s-desc:"How many events bulks to keep in memory"`
	TelemetryBuffer       int64 `json:"telemetryBufferSize" s-cli:"telemetry-buffer-size" s-def:"500" s-desc:"How many telemetry bulks to keep in memory"`
	ImpressionsWorkers    int64 `json:"impressionsWorkers" s-cli:"impressions-workers" s-def:"10" s-desc:"#workers to forward impressions to Split servers"`
	EventsWorkers         int64 `json:"eventsWorkers" s-cli:"events-workers" s-def:"10" s-desc:"#workers to forward events to Split servers"`
	TelemetryWorkers      int64 `json:"telemetryWorkers" s-cli:"telemetry-workers" s-def:"10" s-desc:"#workers to forward telemetry to Split servers"`
	InternalMetricsRateMs int64 `json:"internalTelemetryRateMs" s-cli:"internal-metrics-rate-ms" s-def:"3600000" s-desc:"How often to send internal metrics"`
	LargeSegmentLazyLoad  bool  `json:"largeSegmentLazyLoad" s-cli:"largesegment-lazy-load" s-def:"false" s-desc:"On/Off Large Segment Lazy Load"`
}

// Healthcheck configuration options
type Healthcheck struct {
	Dependecies HealthcheckDependecines `json:"dependencies" s-nested:"true"`
}

// HealthcheckDependecines configuration options
type HealthcheckDependecines struct {
	DependenciesCheckRateMs int64 `json:"dependenciesCheckRateMs" s-cli:"dependencies-check-rate-ms" s-def:"3600000" s-desc:"How often to check dependecies health"`
}

// Observability configuration options
type Observability struct {
	TimeSliceWidthSecs int64 `json:"timeSliceWidthSecs" s-cli:"observability-time-slice-width-secs" s-def:"300" s-desc:"time slice size in seconds"`
	MaxTimeSliceCount  int64 `json:"maxTimeSliceCount" s-cli:"observability-time-slice-max-count" s-def:"100" s-desc:"max time slices to keep in memory before rotating"`
}

// Route scopes a downstream credential can be granted
const (
	ScopeSDK       = "sdk"
	ScopeEvents    = "events"
	ScopeTelemetry = "telemetry"
)

// ValidRouteScopes returns a fresh slice with every route scope
func ValidRouteScopes() []string {
	return []string{ScopeSDK, ScopeEvents, ScopeTelemetry}
}

// MultiEnvironment configuration options
type MultiEnvironment struct {
	Enabled         bool                `json:"enabled" s-cli:"multi-environment-enabled" s-def:"false" s-desc:"Serve multiple environments (cells) from this proxy, each with its own upstream API key and storage, selected by downstream credential (not yet supported; startup rejects an enabled configuration)"`
	Cells           []CellConfig        `json:"cells"`
	CellsJSON       string              `json:"-" s-cli:"multi-environment-cells-json" s-def:"" s-desc:"JSON array of multi-environment cells, including upstream API keys; visible in process listings, so prefer the config file (not yet supported; startup rejects an enabled configuration)"`
	Credentials     []CredentialBinding `json:"credentials"`
	CredentialsJSON string              `json:"-" s-cli:"multi-environment-credentials-json" s-def:"" s-desc:"JSON array of credential bindings, including credentials; visible in process listings, so prefer the config file (not yet supported; startup rejects an enabled configuration)"`
	Resources       ResourceConfig      `json:"resources" s-nested:"true"`
}

// CellConfig declares one environment cell
type CellConfig struct {
	Reference       string          `json:"reference"`
	EnvironmentID   string          `json:"environmentId"`
	UpstreamAPIKey  string          `json:"upstreamApiKey"`
	BoltPath        string          `json:"boltPath"`
	SnapshotPath    string          `json:"snapshotPath,omitempty"`
	FlagSpecVersion string          `json:"flagSpecVersion,omitempty"`
	FlagSetsFilter  []string        `json:"flagSetsFilter,omitempty"`
	DownloadHosts   []string        `json:"downloadHosts,omitempty"`
	Redis           json.RawMessage `json:"redis,omitempty"`
}

const maskedSecret = "********"

func maskSecret(secret string) string {
	if secret == "" {
		return ""
	}
	return maskedSecret
}

// MarshalJSON masks upstream credentials and omits reserved per-cell Redis configuration.
func (c CellConfig) MarshalJSON() ([]byte, error) {
	type cellConfigJSON CellConfig
	masked := cellConfigJSON(c)
	masked.UpstreamAPIKey = maskSecret(masked.UpstreamAPIKey)
	masked.Redis = nil
	return json.Marshal(masked)
}

// CredentialBinding maps a downstream credential to an opaque cell reference and route scopes
type CredentialBinding struct {
	Credential    string   `json:"credential"`
	CellReference string   `json:"cellReference"`
	Scopes        []string `json:"scopes"`
}

// MarshalJSON masks downstream credentials.
func (c CredentialBinding) MarshalJSON() ([]byte, error) {
	type credentialBindingJSON CredentialBinding
	masked := credentialBindingJSON(c)
	masked.Credential = maskSecret(masked.Credential)
	return json.Marshal(masked)
}

// ResourceConfig configures shared multi-environment resource limits
type ResourceConfig struct {
	FetchPermits int64 `json:"fetchPermits" s-def:"1"`
	MaxJitterMs  int64 `json:"maxJitterMs" s-def:"1000"`
	MaxCellBytes int64 `json:"maxCellBytes" s-def:"536870912"`
}

// Validate rejects Redis state options the writer does not support. It accepts anything while the feature is disabled.
func (r *RedisState) Validate() error {
	if !r.Enabled {
		return nil
	}
	if r.Connection.ClusterMode || strings.TrimSpace(r.Connection.ClusterNodes) != "" {
		return errors.New("storage.redis: cluster mode is not supported by the Redis state writer; unset clusterMode and clusterNodes or use a single Redis or Sentinel")
	}
	return nil
}
