package conf

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	commonconf "github.com/splitio/split-synchronizer/v5/splitio/common/conf"
)

func validMultiEnvironmentMain() Main {
	config := Main{FlagSpecVersion: "1.3", MultiEnvironment: MultiEnvironment{
		Enabled:      true,
		MaxCellCount: 5,
		Cells: []CellConfig{
			{Reference: "cell-a", EnvironmentID: "environment-a", UpstreamAPIKey: "upstream-a", BoltPath: "cell-a.db"},
			{Reference: "cell-b", EnvironmentID: "environment-b", UpstreamAPIKey: "upstream-b", BoltPath: "cell-b.db"},
		},
		Credentials: []CredentialBinding{
			{Credential: "old-secret", CellReference: "cell-a", Scopes: []string{ScopeSDK}},
			{Credential: "new-secret", CellReference: "cell-a", Scopes: []string{ScopeSDK}},
			{Credential: "events-secret", CellReference: "cell-b", Scopes: []string{ScopeEvents, ScopeTelemetry}},
		},
		Resources: ResourceConfig{FetchPermits: 4, MaxJitterMs: 25, MaxCellBytes: 1024},
	}}
	config.Admin.Username = "admin"
	config.Admin.Password = "secret"
	config.Initialization.TimeoutMs = 10000
	config.Sync.Advanced.HTTPTimeoutMs = 30000
	return config
}

func TestValidateMultiEnvironmentCellDependencies(t *testing.T) {
	var parsed CellConfig
	if err := json.Unmarshal([]byte(`{"reference":"r","upstreamApiKey":"k","boltPath":"b.db","snapshotPath":"s.db"}`), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.UpstreamAPIKey != "k" || parsed.BoltPath != "b.db" || parsed.SnapshotPath != "s.db" {
		t.Fatalf("dependency fields not decoded exactly: %+v", parsed)
	}
	valid := validMultiEnvironmentMain()
	if err := valid.ValidateMultiEnvironment(); err != nil {
		t.Fatalf("valid dependencies were rejected: %v", err)
	}
	withSnapshot := validMultiEnvironmentMain()
	withSnapshot.MultiEnvironment.Cells[0].SnapshotPath = "snap-a.db"
	if err := withSnapshot.ValidateMultiEnvironment(); err != nil {
		t.Fatalf("snapshotPath was rejected: %v", err)
	}

	tests := []struct {
		name    string
		mutate  func(*Main)
		wantErr string
		secret  string
	}{
		{name: "missing upstream key", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].UpstreamAPIKey = "" }, wantErr: "upstream API key"},
		{name: "placeholder upstream key", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].UpstreamAPIKey = "SDK_API_KEY" }, wantErr: "placeholder"},
		{name: "padded upstream key", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].UpstreamAPIKey = " upstream-a " }, wantErr: "contains whitespace or invisible characters", secret: " upstream-a "},
		{name: "whitespace only upstream key", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].UpstreamAPIKey = "   " }, wantErr: "contains whitespace or invisible characters", secret: "   "},
		{name: "interior space upstream key", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].UpstreamAPIKey = "upstream a" }, wantErr: "contains whitespace or invisible characters", secret: "upstream a"},
		{name: "interior NBSP upstream key", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].UpstreamAPIKey = "upstream\u00a0a" }, wantErr: "contains whitespace or invisible characters", secret: "upstream\u00a0a"},
		{name: "duplicate upstream key", mutate: func(m *Main) { m.MultiEnvironment.Cells[1].UpstreamAPIKey = "upstream-a" }, wantErr: "duplicates another cell's upstream API key", secret: "upstream-a"},
		{name: "malformed flag set reuses upstream key", mutate: func(m *Main) {
			m.MultiEnvironment.Cells[0].UpstreamAPIKey = "Secret@123"
			m.MultiEnvironment.Cells[0].FlagSetsFilter = []string{"Secret@123"}
		}, wantErr: "invalid flagSetsFilter", secret: "Secret@123"},
		{name: "malformed flag set reuses downstream credential", mutate: func(m *Main) {
			m.MultiEnvironment.Credentials[0].Credential = "Secret@123"
			m.MultiEnvironment.Cells[0].FlagSetsFilter = []string{"Secret@123"}
		}, wantErr: "invalid flagSetsFilter", secret: "Secret@123"},
		{name: "missing bolt path", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].BoltPath = "" }, wantErr: "requires a boltPath"},
		{name: "bolt-to-bolt alias", mutate: func(m *Main) { m.MultiEnvironment.Cells[1].BoltPath = "./cell-a.db" }, wantErr: `cell paths "cell-a bolt path" and "cell-b bolt path" alias`},
		{name: "snapshot-to-snapshot alias", mutate: func(m *Main) {
			m.MultiEnvironment.Cells[0].SnapshotPath = "shared.snapshot"
			m.MultiEnvironment.Cells[1].SnapshotPath = "./shared.snapshot"
		}, wantErr: `cell paths "cell-a snapshot path" and "cell-b snapshot path" alias`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validMultiEnvironmentMain()
			tc.mutate(&cfg)
			err := cfg.ValidateMultiEnvironment()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateMultiEnvironment() error = %v, want substring %q", err, tc.wantErr)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("diagnostic leaked credential material: %v", err)
			}
		})
	}
}

func TestJSONSecretStringFieldClassification(t *testing.T) {
	tests := []struct {
		typ          reflect.Type
		stringFields map[string]bool // true classifies a secret; false classifies an ordinary string.
	}{
		{
			typ: reflect.TypeOf(CellConfig{}),
			stringFields: map[string]bool{
				"Reference":       false,
				"EnvironmentID":   false,
				"UpstreamAPIKey":  true,
				"BoltPath":        false,
				"SnapshotPath":    false,
				"FlagSpecVersion": false,
			},
		},
		{
			typ: reflect.TypeOf(CredentialBinding{}),
			stringFields: map[string]bool{
				"Credential":    true,
				"CellReference": false,
			},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.typ.Name(), func(t *testing.T) {
			value := reflect.New(test.typ).Elem()
			sentinels := make(map[string]string)
			classifications := make(map[string]bool)
			for i := 0; i < test.typ.NumField(); i++ {
				fieldType := test.typ.Field(i)
				field := value.Field(i)
				sentinel := test.typ.Name() + "-" + fieldType.Name
				switch {
				case fieldType.Type.Kind() == reflect.String:
					field.SetString(sentinel)
					sentinels[fieldType.Name] = sentinel
					secret, classified := test.stringFields[fieldType.Name]
					if !classified {
						t.Errorf("%s.%s string field is unclassified", test.typ.Name(), fieldType.Name)
						continue
					}
					classifications[fieldType.Name] = secret
				case fieldType.Type == reflect.TypeOf(json.RawMessage{}):
					field.SetBytes([]byte(`"` + sentinel + `"`))
				case fieldType.Type.Kind() == reflect.Slice && fieldType.Type.Elem().Kind() == reflect.String:
					field.Set(reflect.ValueOf([]string{sentinel}))
				default:
					t.Fatalf("add a distinct sentinel for %s.%s", test.typ.Name(), fieldType.Name)
				}
			}
			for name := range test.stringFields {
				if _, ok := sentinels[name]; !ok {
					t.Errorf("%s classification for %s does not match a string field", test.typ.Name(), name)
				}
			}

			marshal := func() map[string]json.RawMessage {
				t.Helper()
				data, err := json.Marshal(value.Interface())
				if err != nil {
					t.Fatalf("marshal %s: %v", test.typ.Name(), err)
				}
				var output map[string]json.RawMessage
				if err := json.Unmarshal(data, &output); err != nil {
					t.Fatalf("unmarshal %s output: %v", test.typ.Name(), err)
				}
				return output
			}
			assertStringFields := func(output map[string]json.RawMessage, emptySecrets bool) {
				t.Helper()
				for name, sentinel := range sentinels {
					secret, classified := classifications[name]
					if !classified {
						continue
					}
					field, _ := test.typ.FieldByName(name)
					jsonName := strings.Split(field.Tag.Get("json"), ",")[0]
					raw, ok := output[jsonName]
					if !ok {
						t.Errorf("%s.%s output field %q is missing", test.typ.Name(), name, jsonName)
						continue
					}
					var got string
					if err := json.Unmarshal(raw, &got); err != nil {
						t.Errorf("unmarshal %s.%s output: %v", test.typ.Name(), name, err)
						continue
					}
					want := sentinel
					if secret {
						want = "********"
						if emptySecrets {
							want = ""
						}
					}
					if got != want {
						t.Errorf("%s.%s output = %q, want %q", test.typ.Name(), name, got, want)
					}
				}
			}

			assertStringFields(marshal(), false)
			for i := 0; i < test.typ.NumField(); i++ {
				if classifications[test.typ.Field(i).Name] {
					value.Field(i).SetString("")
				}
			}
			assertStringFields(marshal(), true)
		})
	}
}

func TestValidateMultiEnvironment(t *testing.T) {
	var zero Main
	if zero.MultiEnvironment.Enabled {
		t.Fatal("multi-environment mode must be default off")
	}
	if err := zero.ValidateMultiEnvironment(); err != nil {
		t.Fatalf("zero-value legacy configuration must remain valid: %v", err)
	}
	valid := validMultiEnvironmentMain()
	if err := valid.ValidateMultiEnvironment(); err != nil {
		t.Fatalf("valid static configuration was rejected: %v", err)
	}

	tests := []struct {
		name    string
		mutate  func(*Main)
		wantErr string
		secret  string
	}{
		{name: "missing cells", mutate: func(m *Main) { m.MultiEnvironment.Cells = nil }, wantErr: "multi-environment mode requires at least one cell"},
		{name: "empty reference", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].Reference = "" }, wantErr: "multi-environment cell 0 has an empty reference"},
		{name: "reserved legacy reference", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].Reference = "legacy" }, wantErr: "multi-environment cell 0 reference is reserved"},
		{name: "blank reference", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].Reference = "  " }, wantErr: "multi-environment cell 0 has an empty reference"},
		{name: "ambiguous surrounding whitespace", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].Reference = " cell-a " }, wantErr: "reference has ambiguous surrounding whitespace"},
		{name: "duplicate reference", mutate: func(m *Main) { m.MultiEnvironment.Cells[1].Reference = "cell-a" }, wantErr: "multi-environment duplicate cell reference"},
		{name: "missing credentials", mutate: func(m *Main) { m.MultiEnvironment.Credentials = nil }, wantErr: "multi-environment mode requires at least one credential"},
		{name: "empty credential", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].Credential = "" }, wantErr: "multi-environment credential 0: credential is required"},
		{name: "padded credential", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].Credential = " padded-secret " }, wantErr: "multi-environment credential 0 contains whitespace or invisible characters", secret: "padded-secret"},
		{name: "whitespace only credential", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].Credential = "\t " }, wantErr: "multi-environment credential 0 contains whitespace or invisible characters", secret: "\t "},
		{name: "duplicate credential", mutate: func(m *Main) { m.MultiEnvironment.Credentials[1].Credential = "old-secret" }, wantErr: "multi-environment duplicate credential at binding 1"},
		{name: "missing binding reference", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].CellReference = "" }, wantErr: "multi-environment credential 0: cell reference is required"},
		{name: "unknown binding reference", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].CellReference = "missing" }, wantErr: "multi-environment credential 0 names an unknown cell reference"},
		{name: "missing scopes", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].Scopes = nil }, wantErr: "multi-environment credential 0 requires at least one scope"},
		{name: "empty scope", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].Scopes = []string{""} }, wantErr: "multi-environment credential 0 has unknown scope"},
		{name: "duplicate scope", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].Scopes = []string{ScopeSDK, ScopeSDK} }, wantErr: "multi-environment credential 0 has duplicate scope"},
		{name: "unknown scope", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].Scopes = []string{"unknown"} }, wantErr: "multi-environment credential 0 has unknown scope"},
		{name: "zero fetch permits", mutate: func(m *Main) { m.MultiEnvironment.Resources.FetchPermits = 0 }, wantErr: "multi-environment resources.fetchPermits must be positive"},
		{name: "negative fetch permits", mutate: func(m *Main) { m.MultiEnvironment.Resources.FetchPermits = -1 }, wantErr: "multi-environment resources.fetchPermits must be positive"},
		{name: "negative jitter", mutate: func(m *Main) { m.MultiEnvironment.Resources.MaxJitterMs = -1 }, wantErr: "multi-environment resources.maxJitterMs must not be negative"},
		{name: "zero http timeout", mutate: func(m *Main) { m.Sync.Advanced.HTTPTimeoutMs = 0 }, wantErr: "sync.advanced.httpTimeoutMs must be at least 1000"},
		{name: "negative http timeout", mutate: func(m *Main) { m.Sync.Advanced.HTTPTimeoutMs = -1 }, wantErr: "sync.advanced.httpTimeoutMs must be at least 1000"},
		{name: "zero initialization timeout", mutate: func(m *Main) { m.Initialization.TimeoutMs = 0 }, wantErr: "initialization.timeoutMS must be positive"},
		{name: "negative initialization timeout", mutate: func(m *Main) { m.Initialization.TimeoutMs = -1 }, wantErr: "initialization.timeoutMS must be positive"},
		{name: "negative cell bytes", mutate: func(m *Main) { m.MultiEnvironment.Resources.MaxCellBytes = -1 }, wantErr: "multi-environment resources.maxCellBytes must be positive"},
		{name: "offline conflict", mutate: func(m *Main) { m.Offline = true }, wantErr: "multi-environment offline cell"},
		{name: "legacy redis state conflict", mutate: func(m *Main) { m.Storage.Redis.Enabled = true }, wantErr: "multi-environment mode and legacy Redis state are mutually exclusive"},
		{name: "reserved per cell redis", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].Redis = json.RawMessage(`{}`) }, wantErr: `multi-environment cell "cell-a" contains reserved per-cell Redis configuration`},
		{name: "reserved null per cell redis", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].Redis = json.RawMessage(`null`) }, wantErr: `multi-environment cell "cell-a" contains reserved per-cell Redis configuration`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validMultiEnvironmentMain()
			tc.mutate(&cfg)
			err := cfg.ValidateMultiEnvironment()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateMultiEnvironment() error = %v, want substring %q", err, tc.wantErr)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatal("diagnostic exposed credential material")
			}
		})
	}
}

func TestInitializationDefaultTimeout(t *testing.T) {
	var config Main
	if err := commonconf.PopulateDefaults(&config); err != nil {
		t.Fatalf("PopulateDefaults returned error: %v", err)
	}
	if config.Initialization.TimeoutMs != 10000 {
		t.Fatalf("initialization timeout = %d, want 10000", config.Initialization.TimeoutMs)
	}
}

func TestServerPreAuthConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		var config Main
		if err := commonconf.PopulateDefaults(&config); err != nil {
			t.Fatalf("PopulateDefaults returned error: %v", err)
		}
		if config.Server.MaxConnections != 1024 {
			t.Errorf("server.maxConnections = %d, want 1024", config.Server.MaxConnections)
		}
		if config.Server.WriteTimeoutMs != 30000 {
			t.Errorf("server.writeTimeoutMs = %d, want 30000", config.Server.WriteTimeoutMs)
		}
	})

	tests := []struct {
		name           string
		maxConnections int64
		writeTimeoutMs int64
		wantErr        string
	}{
		{name: "positive", maxConnections: 2048, writeTimeoutMs: 45000},
		{name: "zero connections", maxConnections: 0, writeTimeoutMs: 1, wantErr: "server.maxConnections"},
		{name: "negative connections", maxConnections: -1, writeTimeoutMs: 1, wantErr: "server.maxConnections"},
		{name: "zero write timeout", maxConnections: 1, writeTimeoutMs: 0, wantErr: "server.writeTimeoutMs"},
		{name: "negative write timeout", maxConnections: 1, writeTimeoutMs: -1, wantErr: "server.writeTimeoutMs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := &Server{MaxConnections: tt.maxConnections, WriteTimeoutMs: tt.writeTimeoutMs}
			err := server.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate returned error for positive limits: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate error = %v, want field %q", err, tt.wantErr)
			}
		})
	}
}

func TestServerValidateHTTPCacheSize(t *testing.T) {
	tests := []struct {
		name    string
		size    int64
		wantErr bool
	}{
		{name: "negative", size: -1, wantErr: true},
		{name: "zero uses default", size: 0, wantErr: false},
		{name: "max", size: maxHTTPCacheSize, wantErr: false},
		{name: "max plus one", size: maxHTTPCacheSize + 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{CacheSize: tt.size, MaxConnections: 1, WriteTimeoutMs: 1}
			err := s.Validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Validate() with CacheSize=%d: err = %v, wantErr %v", tt.size, err, tt.wantErr)
			}
		})
	}
}

func TestMultiEnvironmentPlatformBounds(t *testing.T) {
	maxInt := int64(^uint(0) >> 1)
	maxTimeoutSeconds := int64(math.MaxInt64) / int64(time.Second)

	t.Run("shutdown deadline duration boundary", func(t *testing.T) {
		config := validMultiEnvironmentMain()
		config.Initialization.TimeoutMs = int64(math.MaxInt64)/int64(time.Millisecond) + 1
		if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "timeoutMS") {
			t.Fatalf("shutdown deadline overflow error = %v", err)
		}
		config.Initialization.TimeoutMs--
		if err := config.ValidateMultiEnvironment(); err != nil {
			t.Fatalf("largest safe shutdown deadline was rejected: %v", err)
		}
	})

	t.Run("duration boundary", func(t *testing.T) {
		config := validMultiEnvironmentMain()
		maxMillis := int64(math.MaxInt64) / int64(time.Millisecond)
		config.Sync.Advanced.HTTPTimeoutMs = maxMillis + 1
		if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "httpTimeoutMs") {
			t.Fatalf("duration overflow error = %v", err)
		}
		if maxInt >= maxTimeoutSeconds {
			config.Sync.Advanced.HTTPTimeoutMs = maxMillis
			if err := config.ValidateMultiEnvironment(); err != nil {
				t.Fatalf("largest safe duration was rejected: %v", err)
			}
		}
	})

	t.Run("32-bit http timeout int boundary", func(t *testing.T) {
		if maxInt >= maxTimeoutSeconds {
			t.Skip("platform int is wider than the duration range")
		}
		config := validMultiEnvironmentMain()
		config.Sync.Advanced.HTTPTimeoutMs = maxInt * 1000
		if err := config.ValidateMultiEnvironment(); err != nil {
			t.Fatalf("exact platform int http timeout boundary was rejected: %v", err)
		}
		config.Sync.Advanced.HTTPTimeoutMs = (maxInt + 1) * 1000
		if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "httpTimeoutMs") {
			t.Fatalf("http timeout platform int overflow error = %v", err)
		}
	})

	t.Run("jitter duration boundary", func(t *testing.T) {
		config := validMultiEnvironmentMain()
		config.MultiEnvironment.Resources.MaxJitterMs = int64(math.MaxInt64)/int64(time.Millisecond) + 1
		if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "maxJitterMs") {
			t.Fatalf("jitter duration overflow error = %v", err)
		}
		config.MultiEnvironment.Resources.MaxJitterMs--
		if err := config.ValidateMultiEnvironment(); err != nil {
			t.Fatalf("largest safe jitter was rejected: %v", err)
		}
	})

	t.Run("fetch permits exact int boundary", func(t *testing.T) {
		config := validMultiEnvironmentMain()
		config.MultiEnvironment.Resources.FetchPermits = maxInt
		if err := config.ValidateMultiEnvironment(); err != nil {
			t.Fatalf("exact platform int boundary was rejected: %v", err)
		}
		if maxInt < math.MaxInt64 {
			config.MultiEnvironment.Resources.FetchPermits = maxInt + 1
			if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "fetchPermits") {
				t.Fatalf("fetch permit overflow error = %v", err)
			}
		}
	})

	t.Run("queue buffers exact int boundary and sum overflow", func(t *testing.T) {
		config := validMultiEnvironmentMain()
		config.Sync.Advanced.ImpressionsBuffer = maxInt
		if err := config.ValidateMultiEnvironment(); err != nil {
			t.Fatalf("exact queue int boundary was rejected: %v", err)
		}
		config.Sync.Advanced.EventsBuffer = 1
		if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "buffer") {
			t.Fatalf("queue sum overflow error = %v", err)
		}
		if maxInt < math.MaxInt64 {
			for _, field := range []string{"impressions", "events", "telemetry"} {
				config = validMultiEnvironmentMain()
				switch field {
				case "impressions":
					config.Sync.Advanced.ImpressionsBuffer = maxInt + 1
				case "events":
					config.Sync.Advanced.EventsBuffer = maxInt + 1
				case "telemetry":
					config.Sync.Advanced.TelemetryBuffer = maxInt + 1
				}
				if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), field) {
					t.Fatalf("%s buffer overflow error = %v", field, err)
				}
			}
		}
	})
}

func TestMultiEnvironmentConfigApprovedDefaults(t *testing.T) {
	var config Main
	if err := commonconf.PopulateDefaults(&config); err != nil {
		t.Fatal(err)
	}
	resources := config.MultiEnvironment.Resources
	if resources.FetchPermits != 1 || resources.MaxCellBytes != 512<<20 || resources.MaxJitterMs != 1000 {
		t.Fatalf("resource defaults = %+v", resources)
	}
}

func TestMultiEnvironmentConfigCellIdentityAndSelectionValidation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Main)
		want   string
	}{
		{name: "missing environment", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].EnvironmentID = "" }, want: "environment ID"},
		{name: "duplicate environment", mutate: func(m *Main) { m.MultiEnvironment.Cells[1].EnvironmentID = "environment-a" }, want: "duplicates another cell's environment ID"},
		{name: "reference starts with punctuation", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].Reference = ".cell-a" }, want: "reference must match"},
		{name: "reference has slash", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].Reference = "cell/a" }, want: "reference must match"},
		{name: "reference has colon", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].Reference = "cell:a" }, want: "reference must match"},
		{name: "reference too long", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].Reference = strings.Repeat("a", 65) }, want: "reference must match"},
		{name: "process snapshot", mutate: func(m *Main) { m.Initialization.Snapshot = "shared.snapshot" }, want: "snapshotPath"},
		{name: "unsupported cell spec", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].FlagSpecVersion = "9.9" }, want: "flagSpecVersion"},
		{name: "empty root spec inherited by cell", mutate: func(m *Main) {
			m.FlagSpecVersion = ""
			m.MultiEnvironment.Cells[0].FlagSpecVersion = ""
		}, want: "ROOT flagSpecVersion is invalid"},
		{name: "unsupported root spec inherited by cell", mutate: func(m *Main) {
			m.FlagSpecVersion = "9.9"
			m.MultiEnvironment.Cells[0].FlagSpecVersion = ""
		}, want: "ROOT flagSpecVersion is invalid"},
		{name: "invalid cell flag set", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].FlagSetsFilter = []string{"not a flag set"} }, want: "has invalid flagSetsFilter"},
		{name: "cell bytes above absolute bound", mutate: func(m *Main) {
			m.MultiEnvironment.Resources.MaxCellBytes = 1<<40 + 1
		}, want: "multi-environment resources.maxCellBytes must not exceed 1 TiB"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := validMultiEnvironmentMain()
			test.mutate(&config)
			err := config.ValidateMultiEnvironment()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateMultiEnvironment() error = %v, want substring %q", err, test.want)
			}
		})
	}

	config := validMultiEnvironmentMain()
	config.FlagSetsFilter = []string{"process_set"}
	config.MultiEnvironment.Cells[1].FlagSetsFilter = []string{}
	if err := config.ValidateMultiEnvironment(); err != nil {
		t.Fatalf("valid cell selection was rejected: %v", err)
	}
	first, second := config.MultiEnvironment.Cells[0], config.MultiEnvironment.Cells[1]
	if first.FlagSpecVersion != "1.3" || second.FlagSpecVersion != "1.3" {
		t.Fatalf("cell spec defaults were not applied: %+v %+v", first, second)
	}
	if len(first.FlagSetsFilter) != 1 || first.FlagSetsFilter[0] != "process_set" {
		t.Fatalf("process flag sets were not inherited: %+v", first.FlagSetsFilter)
	}
	if second.FlagSetsFilter == nil || len(second.FlagSetsFilter) != 0 {
		t.Fatalf("explicit empty cell flag sets were not preserved: %+v", second.FlagSetsFilter)
	}
}

func TestMultiEnvironmentConfigCellCap(t *testing.T) {
	configWithCells := func(count int) Main {
		config := validMultiEnvironmentMain()
		config.MultiEnvironment.Cells = nil
		for i := 0; i < count; i++ {
			suffix := string(rune('a' + i))
			config.MultiEnvironment.Cells = append(config.MultiEnvironment.Cells, CellConfig{
				Reference: "cell-" + suffix, EnvironmentID: "environment-" + suffix,
				UpstreamAPIKey: "upstream-" + suffix, BoltPath: "cell-" + suffix + ".db",
			})
		}
		return config
	}

	t.Run("default is five", func(t *testing.T) {
		var config Main
		if err := commonconf.PopulateDefaults(&config); err != nil {
			t.Fatal(err)
		}
		if config.MultiEnvironment.MaxCellCount != 5 {
			t.Fatalf("maxCellCount default = %d, want 5", config.MultiEnvironment.MaxCellCount)
		}
	})

	t.Run("default accepts five cells", func(t *testing.T) {
		config := configWithCells(5)
		if err := config.ValidateMultiEnvironment(); err != nil {
			t.Fatalf("five cells were rejected by the default cap: %v", err)
		}
	})

	t.Run("default rejects six cells", func(t *testing.T) {
		config := configWithCells(6)
		if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "at most 5 cells") {
			t.Fatalf("six cells error = %v, want default maximum-cell rejection", err)
		}
	})

	t.Run("configured cap accepts twenty cells", func(t *testing.T) {
		config := configWithCells(20)
		config.MultiEnvironment.MaxCellCount = 20
		if err := config.ValidateMultiEnvironment(); err != nil {
			t.Fatalf("twenty cells were rejected by a configured cap of 20: %v", err)
		}

		config = configWithCells(21)
		config.MultiEnvironment.MaxCellCount = 20
		if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "at most 20 cells") {
			t.Fatalf("twenty-one cells error = %v, want configured maximum-cell rejection", err)
		}
	})

	t.Run("non-positive values are rejected", func(t *testing.T) {
		for _, value := range []int64{0, -1} {
			config := configWithCells(2)
			config.MultiEnvironment.MaxCellCount = value
			err := config.ValidateMultiEnvironment()
			if err == nil || !strings.Contains(err.Error(), "multi-environment maxCellCount must be positive") {
				t.Errorf("maxCellCount %d error = %v, want positive-value rejection", value, err)
			}
		}
	})
}

func TestMultiEnvironmentConfigCLIJSONArrays(t *testing.T) {
	cells := `[{"reference":"cli-cell","environmentId":"cli-environment","upstreamApiKey":"cli-upstream","boltPath":"cli.db","flagSpecVersion":"1.3","flagSetsFilter":["cli_set"]}]`
	credentials := `[{"credential":"cli-downstream","cellReference":"cli-cell","scopes":["sdk"]}]`
	config := validMultiEnvironmentMain()
	config.MultiEnvironment.Cells = nil
	config.MultiEnvironment.Credentials = nil
	commonconf.PopulateFromArguments(&config, commonconf.ArgMap{
		"multi-environment-cells-json":       &cells,
		"multi-environment-credentials-json": &credentials,
	})
	if err := config.ValidateMultiEnvironment(); err != nil {
		t.Fatalf("CLI JSON arrays were rejected: %v", err)
	}
	if len(config.MultiEnvironment.Cells) != 1 || config.MultiEnvironment.Cells[0].Reference != "cli-cell" || len(config.MultiEnvironment.Credentials) != 1 {
		t.Fatalf("CLI JSON arrays were not decoded: %+v", config.MultiEnvironment)
	}

	config.MultiEnvironment.CellsJSON = cells
	if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("structured cells plus CLI JSON error = %v", err)
	}
	config.MultiEnvironment.CellsJSON = ""
	config.MultiEnvironment.CredentialsJSON = credentials
	if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("structured credentials plus CLI JSON error = %v", err)
	}

	malformed := validMultiEnvironmentMain()
	malformed.MultiEnvironment.Cells = nil
	malformed.MultiEnvironment.CellsJSON = "{"
	if err := malformed.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "CLI JSON") {
		t.Fatalf("malformed cells CLI JSON error = %v", err)
	}
}

func TestMultiEnvironmentConfigCLIJSONAtomicRetry(t *testing.T) {
	const (
		validCells       = `[{"reference":"cli-cell","environmentId":"cli-environment","upstreamApiKey":"cli-upstream","boltPath":"cli.db"}]`
		validCredentials = `[{"credential":"cli-credential","cellReference":"cli-cell","scopes":["sdk"]}]`
	)
	newJSONConfig := func() Main {
		config := validMultiEnvironmentMain()
		config.MultiEnvironment.Cells = nil
		config.MultiEnvironment.Credentials = nil
		config.MultiEnvironment.CellsJSON = validCells
		config.MultiEnvironment.CredentialsJSON = validCredentials
		return config
	}
	assertSourcesUnchanged := func(t *testing.T, config *Main, cellsJSON, credentialsJSON string) {
		t.Helper()
		multi := &config.MultiEnvironment
		if multi.Cells != nil || multi.Credentials != nil {
			t.Fatalf("failed validation populated structured arrays: cells=%+v credentials=%+v", multi.Cells, multi.Credentials)
		}
		if multi.CellsJSON != cellsJSON || multi.CredentialsJSON != credentialsJSON {
			t.Fatalf("failed validation changed CLI JSON sources: cells=%q credentials=%q", multi.CellsJSON, multi.CredentialsJSON)
		}
	}
	assertValidAndIdempotent := func(t *testing.T, config *Main) {
		t.Helper()
		for attempt := 0; attempt < 2; attempt++ {
			if err := config.ValidateMultiEnvironment(); err != nil {
				t.Fatalf("validation attempt %d failed: %v", attempt+1, err)
			}
		}
		multi := &config.MultiEnvironment
		if len(multi.Cells) != 1 || multi.Cells[0].Reference != "cli-cell" || len(multi.Credentials) != 1 || multi.Credentials[0].CellReference != "cli-cell" {
			t.Fatalf("corrected CLI JSON was not decoded: cells=%+v credentials=%+v", multi.Cells, multi.Credentials)
		}
		if multi.CellsJSON != "" || multi.CredentialsJSON != "" {
			t.Fatalf("successful validation retained CLI JSON sources: cells=%q credentials=%q", multi.CellsJSON, multi.CredentialsJSON)
		}
	}

	t.Run("cells type error and corrected retry", func(t *testing.T) {
		config := newJSONConfig()
		invalidCells := `[{"reference":"partial-cell","environmentId":"partial-environment","upstreamApiKey":"partial-upstream","boltPath":"partial.db"},{"reference":7}]`
		config.MultiEnvironment.CellsJSON = invalidCells
		for attempt := 0; attempt < 2; attempt++ {
			err := config.ValidateMultiEnvironment()
			if err == nil || !strings.Contains(err.Error(), "cells CLI JSON") {
				t.Fatalf("cells type-error attempt %d = %v, want cells CLI JSON error", attempt+1, err)
			}
			assertSourcesUnchanged(t, &config, invalidCells, validCredentials)
		}
		config.MultiEnvironment.CellsJSON = validCells
		assertValidAndIdempotent(t, &config)
	})

	t.Run("credentials type error and corrected retry", func(t *testing.T) {
		config := newJSONConfig()
		invalidCredentials := `[{"credential":"partial-credential","cellReference":"cli-cell","scopes":["sdk"]},{"credential":7}]`
		config.MultiEnvironment.CredentialsJSON = invalidCredentials
		for attempt := 0; attempt < 2; attempt++ {
			err := config.ValidateMultiEnvironment()
			if err == nil || !strings.Contains(err.Error(), "credentials CLI JSON") {
				t.Fatalf("credentials type-error attempt %d = %v, want credentials CLI JSON error", attempt+1, err)
			}
			assertSourcesUnchanged(t, &config, validCells, invalidCredentials)
		}
		config.MultiEnvironment.CredentialsJSON = validCredentials
		assertValidAndIdempotent(t, &config)
	})

	t.Run("cells later validation failure and corrected retry", func(t *testing.T) {
		config := newJSONConfig()
		invalidCells := `[{"reference":"cli-cell","environmentId":"cli-environment","upstreamApiKey":"cli-upstream","boltPath":""}]`
		config.MultiEnvironment.CellsJSON = invalidCells
		for attempt := 0; attempt < 2; attempt++ {
			err := config.ValidateMultiEnvironment()
			if err == nil || !strings.Contains(err.Error(), "boltPath") {
				t.Fatalf("cells validation attempt %d = %v, want boltPath error", attempt+1, err)
			}
			assertSourcesUnchanged(t, &config, invalidCells, validCredentials)
		}
		config.MultiEnvironment.CellsJSON = validCells
		assertValidAndIdempotent(t, &config)
	})

	t.Run("credentials later validation failure and corrected retry", func(t *testing.T) {
		config := newJSONConfig()
		invalidCredentials := `[{"credential":"cli-credential","cellReference":"cli-cell","scopes":["invalid"]}]`
		config.MultiEnvironment.CredentialsJSON = invalidCredentials
		for attempt := 0; attempt < 2; attempt++ {
			err := config.ValidateMultiEnvironment()
			if err == nil || !strings.Contains(err.Error(), "unknown scope") {
				t.Fatalf("credentials validation attempt %d = %v, want unknown scope error", attempt+1, err)
			}
			assertSourcesUnchanged(t, &config, validCells, invalidCredentials)
		}
		config.MultiEnvironment.CredentialsJSON = validCredentials
		assertValidAndIdempotent(t, &config)
	})
}

func TestMultiEnvironmentConfigOfflineEmptyUpstreamRules(t *testing.T) {
	config := validMultiEnvironmentMain()
	config.Offline = true
	config.MultiEnvironment.Cells = config.MultiEnvironment.Cells[:1]
	config.MultiEnvironment.Credentials = config.MultiEnvironment.Credentials[:1]
	config.MultiEnvironment.Cells[0].UpstreamAPIKey = ""
	config.MultiEnvironment.Cells[0].SnapshotPath = "offline.snapshot"
	if err := config.ValidateMultiEnvironment(); err != nil {
		t.Fatalf("fully configured offline snapshot cell rejected: %v", err)
	}
	config.MultiEnvironment.Cells[0].SnapshotPath = ""
	if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "snapshotPath") {
		t.Fatalf("empty upstream without snapshot error = %v", err)
	}
}

func TestMultiEnvironmentValidationDoesNotMutateRejectedConfig(t *testing.T) {
	config := validMultiEnvironmentMain()
	config.MultiEnvironment.Cells[0].FlagSpecVersion = ""
	config.MultiEnvironment.Cells[1].BoltPath = ""
	if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "boltPath") {
		t.Fatalf("expected a rejection for the missing boltPath, got %v", err)
	}
	if got := config.MultiEnvironment.Cells[0].FlagSpecVersion; got != "" {
		t.Fatalf("a rejected configuration was partially normalized: flagSpecVersion=%q", got)
	}
}

func TestMultiEnvironmentCLIJSONIsStrict(t *testing.T) {
	for name, c := range map[string]struct {
		mutate func(*Main)
		want   string
	}{
		"unknown cell field": {want: "cells CLI JSON is invalid", mutate: func(m *Main) {
			m.MultiEnvironment.Cells = nil
			m.MultiEnvironment.CellsJSON = `[{"reference":"a","environmentId":"e","upstreamApiKey":"k","boltPath":"a.db","upstreamKey":"typo"}]`
		}},
		"cell trailing data": {want: "cells CLI JSON is invalid", mutate: func(m *Main) {
			m.MultiEnvironment.Cells = nil
			m.MultiEnvironment.CellsJSON = `[{"reference":"a","environmentId":"e","upstreamApiKey":"k","boltPath":"a.db"}] []`
		}},
		"unknown credential field": {want: "credentials CLI JSON is invalid", mutate: func(m *Main) {
			m.MultiEnvironment.Credentials = nil
			m.MultiEnvironment.CredentialsJSON = `[{"credential":"c","cellReference":"cell-a","scopes":["sdk"],"scope":"sdk"}]`
		}},
	} {
		t.Run(name, func(t *testing.T) {
			config := validMultiEnvironmentMain()
			c.mutate(&config)
			err := config.ValidateMultiEnvironment()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want it to contain %q", err, c.want)
			}
			if strings.Contains(err.Error(), "typo") || strings.Contains(err.Error(), `"k"`) {
				t.Fatalf("error leaked configuration content: %v", err)
			}
		})
	}
}

func TestMultiEnvironmentCredentialMustNotReuseUpstreamKey(t *testing.T) {
	config := validMultiEnvironmentMain()
	config.MultiEnvironment.Credentials[0].Credential = "upstream-b"
	err := config.ValidateMultiEnvironment()
	if err == nil || !strings.Contains(err.Error(), "must not reuse an upstream API key") {
		t.Fatalf("expected the reused upstream key to be rejected, got %v", err)
	}
	if strings.Contains(err.Error(), "upstream-b") {
		t.Fatalf("error leaked the credential: %v", err)
	}
}

func TestMultiEnvironmentValidationRejectsUnsafeAndAmbiguousSettings(t *testing.T) {
	for name, c := range map[string]struct {
		mutate func(*Main)
		want   string
	}{
		"uppercase reserved spelling rejected by lowercase pattern": {want: "reference must match", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].Reference = "LEGACY" }},
		"uppercase cell reference":                                  {want: "reference must match", mutate: func(m *Main) { m.MultiEnvironment.Cells[1].Reference = "CELL-A" }},
		"padded bolt path":                                          {want: "database path has ambiguous surrounding whitespace", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].BoltPath = "a.db " }},
		"padded snapshot path":                                      {want: "database path has ambiguous surrounding whitespace", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].SnapshotPath = " s.db" }},
		"invisible upstream key rune":                               {want: "upstream API key contains whitespace or invisible characters", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].UpstreamAPIKey = "key\u200b" }},
		"newline in credential":                                     {want: "multi-environment credential 0 contains whitespace or invisible characters", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].Credential = "se\ncret" }},
		"lowercase placeholder key":                                 {want: "has a placeholder upstream API key", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].UpstreamAPIKey = "sdk_api_key" }},
		"whitespace admin password":                                 {want: "requires both admin username and password", mutate: func(m *Main) { m.Admin.Password = "   " }},
		"treatment overrides":                                       {want: "incompatible with treatment overrides", mutate: func(m *Main) { m.Initialization.OverridesFile = "o.yaml" }},
		"missing admin":                                             {want: "requires both admin username and password", mutate: func(m *Main) { m.Admin.Username = "" }},
		"ambiguous environment id":                                  {want: "environment ID has ambiguous surrounding whitespace", mutate: func(m *Main) { m.MultiEnvironment.Cells[0].EnvironmentID = " environment-a" }},
		"sub-second http timeout":                                   {want: "sync.advanced.httpTimeoutMs must be at least 1000", mutate: func(m *Main) { m.Sync.Advanced.HTTPTimeoutMs = 999 }},
		"credential with internal space":                            {want: "multi-environment credential 0 contains whitespace or invisible characters", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].Credential = "team key" }},
		"placeholder credential":                                    {want: "multi-environment credential 0 is a placeholder", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].Credential = "sdk_api_key" }},
		"credential reuses legacy key":                              {want: "must not reuse a legacy client API key", mutate: func(m *Main) { m.Server.ClientApikeys = []string{m.MultiEnvironment.Credentials[0].Credential} }},
		"credential reuses top-level key":                           {want: "must not reuse the upstream API key", mutate: func(m *Main) { m.Apikey = m.MultiEnvironment.Credentials[0].Credential }},
		"mixed-case credential cell binding":                        {want: "multi-environment credential 0 names an unknown cell reference", mutate: func(m *Main) { m.MultiEnvironment.Credentials[0].CellReference = "CELL-A" }},
		"negative buffer":                                           {want: "sync.advanced.impressions buffer must not be negative", mutate: func(m *Main) { m.Sync.Advanced.ImpressionsBuffer = -1 }},
	} {
		t.Run(name, func(t *testing.T) {
			config := validMultiEnvironmentMain()
			c.mutate(&config)
			if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want it to contain %q", err, c.want)
			}
		})
	}

	nilConfig := (*Main)(nil)
	if err := nilConfig.ValidateMultiEnvironment(); err == nil {
		t.Fatal("a nil configuration was accepted")
	}

	t.Run("explicit empty structured slices accept CLI JSON", func(t *testing.T) {
		config := validMultiEnvironmentMain()
		config.MultiEnvironment.Cells = []CellConfig{}
		config.MultiEnvironment.CellsJSON = `[{"reference":"a","environmentId":"e","upstreamApiKey":"k","boltPath":"a.db"}]`
		config.MultiEnvironment.Credentials = []CredentialBinding{}
		config.MultiEnvironment.CredentialsJSON = `[{"credential":"c","cellReference":"a","scopes":["sdk"]}]`
		if err := config.ValidateMultiEnvironment(); err != nil {
			t.Fatalf("empty structured lists blocked CLI JSON: %v", err)
		}
	})

	t.Run("cell byte limit above platform int", func(t *testing.T) {
		if ^uint(0)>>32 != 0 {
			t.Skip("maximum platform int exceeds the 1 TiB cap on 64-bit")
		}
		config := validMultiEnvironmentMain()
		config.MultiEnvironment.Resources.MaxCellBytes = maximumByteSetting
		if err := config.ValidateMultiEnvironment(); err == nil || !strings.Contains(err.Error(), "multi-environment resources.maxCellBytes exceeds the platform int range") {
			t.Fatalf("cell byte limit above the platform int error = %v, want platform int bound", err)
		}
	})
}
