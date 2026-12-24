package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
)

const (
	maxLargeSegmentRedirects         = 10
	largeSegmentRestoreReadBatchSize = 512
	largeSegmentStringHeaderBytes    = int64(2 * strconv.IntSize / 8)
	largeSegmentEntityOwnershipBytes = int64(64)
	largeSegmentCursorOwnershipBytes = int64(64)
)

var (
	// ErrLargeSegmentRedirectLimit reports a redirect chain beyond the finite page-work bound.
	ErrLargeSegmentRedirectLimit = errors.New("large segment redirect limit exceeded")
	// ErrLargeSegmentEnvelopeExceeded reports input or owned state beyond its configured explicit-byte/object envelope.
	ErrLargeSegmentEnvelopeExceeded = errors.New("large segment configured envelope exceeded")
	// ErrLargeSegmentDestination reports a malformed or policy-disallowed URL, host, resolved address or port.
	ErrLargeSegmentDestination = errors.New("large segment destination is not allowed")
	// ErrLargeSegmentDownloadDefinition rejects a download without an online definition and non-nil RFD.
	ErrLargeSegmentDownloadDefinition = errors.New("large segment download requires LS_NEW_DEFINITION with a non-nil RFD")
)

// CellLargeSegments is an immutable, deterministic large-segment generation view.
type CellLargeSegments struct {
	entities map[string]persistent.LargeSegmentEntity
	cursors  map[string]int64
}

// CellLargeSegmentSnapshotEntity flattens the legacy entity JSON and adds its effective cursor.
// A nil EffectiveCursor decodes legacy arrays with definition-cursor fallback.
type CellLargeSegmentSnapshotEntity struct {
	persistent.LargeSegmentEntity
	// EffectiveCursor is the durable resume cursor, which may be newer than the definition cursor.
	EffectiveCursor *int64 `json:"effectiveCursor,omitempty"`
}

// NewCellLargeSegments validates and takes an independent copy of a complete generation.
func NewCellLargeSegments(entities []persistent.LargeSegmentEntity) (*CellLargeSegments, error) {
	return newCellLargeSegmentsWithCursors(entities, nil)
}

func newCellLargeSegmentsWithCursors(entities []persistent.LargeSegmentEntity, cursors map[string]int64) (*CellLargeSegments, error) {
	cell := &CellLargeSegments{
		entities: make(map[string]persistent.LargeSegmentEntity, len(entities)),
		cursors:  make(map[string]int64, len(entities)),
	}
	for _, entity := range entities {
		cloned, err := validatedCellLargeSegmentEntity(entity)
		if err != nil {
			return nil, err
		}
		name := cloned.Name()
		if _, exists := cell.entities[name]; exists {
			return nil, fmt.Errorf("duplicate large segment %q", name)
		}
		cursor := cloned.ChangeNumber()
		if cursors != nil {
			var exists bool
			cursor, exists = cursors[name]
			if !exists {
				return nil, fmt.Errorf("large segment %q effective cursor is required", name)
			}
		}
		if err := validateCellLargeSegmentCursor(name, cloned.ChangeNumber(), cursor); err != nil {
			return nil, err
		}
		cell.entities[name] = cloned
		cell.cursors[name] = cursor
	}
	for name := range cursors {
		if _, exists := cell.entities[name]; !exists {
			return nil, fmt.Errorf("unknown large segment %q effective cursor", name)
		}
	}
	return cell, nil
}

func validatedCellLargeSegmentEntity(entity persistent.LargeSegmentEntity) (persistent.LargeSegmentEntity, error) {
	return persistent.NewLargeSegmentEntity(entity.Definition(), dtos.LargeSegment{
		Name: entity.Name(), Keys: entity.Keys(), ChangeNumber: entity.ChangeNumber(),
	})
}

func validateCellLargeSegmentCursor(name string, definition, effective int64) error {
	if effective < -1 {
		return fmt.Errorf("large segment %q effective cursor must be at least -1", name)
	}
	if effective < definition {
		return fmt.Errorf("large segment %q effective cursor %d is behind definition cursor %d", name, effective, definition)
	}
	return nil
}

// ConservativeBytes returns retained map, definition and membership ownership without materializing an export.
func (c *CellLargeSegments) ConservativeBytes() int64 {
	total := int64(64)
	const perEntityOwnership = largeSegmentEntityOwnershipBytes + largeSegmentCursorOwnershipBytes
	for _, entity := range c.entities {
		size := entity.EstimateBytes()
		if size > math.MaxInt64-perEntityOwnership {
			return math.MaxInt64
		}
		owned := size + perEntityOwnership
		if total > math.MaxInt64-owned {
			return math.MaxInt64
		}
		total += owned
	}
	return total
}

// Clone rejects an infeasible requirement before cloning. Shared stores are charged explicitly once by the caller.
func (c *CellLargeSegments) Clone(maxBytes, sharedStoreBytes int64) (*CellLargeSegments, error) {
	if maxBytes <= 0 || sharedStoreBytes < 0 {
		return nil, ErrLargeSegmentEnvelopeExceeded
	}
	owned := c.ConservativeBytes()
	if owned == math.MaxInt64 || sharedStoreBytes > math.MaxInt64-owned {
		return nil, ErrLargeSegmentEnvelopeExceeded
	}
	if owned+sharedStoreBytes > maxBytes {
		return nil, ErrLargeSegmentEnvelopeExceeded
	}
	cloned := &CellLargeSegments{
		entities: make(map[string]persistent.LargeSegmentEntity, len(c.entities)),
		cursors:  make(map[string]int64, len(c.cursors)),
	}
	for name, entity := range c.entities {
		cloned.entities[name] = entity.Clone()
		cloned.cursors[name] = c.cursors[name]
	}
	return cloned, nil
}

// Export returns a deep copy ordered by segment name and membership key.
func (c *CellLargeSegments) Export() []persistent.LargeSegmentEntity {
	names := make([]string, 0, len(c.entities))
	for name := range c.entities {
		names = append(names, name)
	}
	slices.Sort(names)
	entities := make([]persistent.LargeSegmentEntity, 0, len(names))
	for _, name := range names {
		entities = append(entities, c.entities[name].Clone())
	}
	return entities
}

// ExportSnapshot returns a deterministic, detached snapshot with every effective cursor present.
func (c *CellLargeSegments) ExportSnapshot() []CellLargeSegmentSnapshotEntity {
	entities := c.Export()
	snapshot := make([]CellLargeSegmentSnapshotEntity, 0, len(entities))
	for _, entity := range entities {
		cursor := c.cursors[entity.Name()]
		snapshot = append(snapshot, CellLargeSegmentSnapshotEntity{
			LargeSegmentEntity: entity,
			EffectiveCursor:    &cursor,
		})
	}
	return snapshot
}

// RestoreCellLargeSegments admits source, decode and candidate ownership before reading.
// It admits candidate entities incrementally, commits the complete durable generation, then publishes it.
func addBytes(a, b int64) (int64, error) {
	if a > math.MaxInt64-b {
		return 0, errors.New("byte total overflows int64")
	}
	return a + b, nil
}

func RestoreCellLargeSegments(
	ctx context.Context,
	source io.Reader,
	sourceBytes int64,
	durable *persistent.LargeSegmentsStorage,
	maxBytes int64,
	publish func(*CellLargeSegments) error,
) error {
	if durable == nil || source == nil || sourceBytes < 0 || maxBytes <= 0 {
		return errors.New("large segment restore requires a source, durable store and positive envelope")
	}
	if sourceBytes > maxBytes || sourceBytes > (math.MaxInt64-maxBytes)/2 {
		return ErrLargeSegmentEnvelopeExceeded
	}

	bounded := &largeSegmentBoundedReader{ctx: ctx, reader: source, remaining: sourceBytes}
	decoder := json.NewDecoder(newLargeSegmentRestoreAdmission(bounded, maxBytes))
	opening, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("decoding large segment restore: %w", err)
	}
	if delimiter, ok := opening.(json.Delim); !ok || delimiter != '[' {
		return errors.New("decoding large segment restore: expected an entity array")
	}
	candidate := &CellLargeSegments{
		entities: make(map[string]persistent.LargeSegmentEntity),
		cursors:  make(map[string]int64),
	}
	owned := int64(64)
	for decoder.More() {
		var snapshot CellLargeSegmentSnapshotEntity
		if err := decoder.Decode(&snapshot); err != nil {
			if name := snapshot.Name(); name != "" {
				return fmt.Errorf("decoding large segment restore entity %q: %w", name, err)
			}
			return fmt.Errorf("decoding large segment restore entity: %w", err)
		}
		entity := snapshot.LargeSegmentEntity
		name := entity.Name()
		if _, exists := candidate.entities[name]; exists {
			return fmt.Errorf("duplicate large segment %q", name)
		}
		size := entity.EstimateBytes()
		const perEntityOwnership = largeSegmentEntityOwnershipBytes + largeSegmentCursorOwnershipBytes
		if size > math.MaxInt64-perEntityOwnership {
			return ErrLargeSegmentEnvelopeExceeded
		}
		entityOwnership := size + perEntityOwnership
		if owned > math.MaxInt64-entityOwnership {
			return ErrLargeSegmentEnvelopeExceeded
		}
		nextOwned := owned + entityOwnership
		if nextOwned > maxBytes {
			return ErrLargeSegmentEnvelopeExceeded
		}
		cloned, err := validatedCellLargeSegmentEntity(entity)
		if err != nil {
			return fmt.Errorf("validating large segment restore: %w", err)
		}
		cursor := cloned.ChangeNumber()
		if snapshot.EffectiveCursor != nil {
			cursor = *snapshot.EffectiveCursor
		}
		if err := validateCellLargeSegmentCursor(name, cloned.ChangeNumber(), cursor); err != nil {
			return fmt.Errorf("validating large segment restore: %w", err)
		}
		candidate.entities[name] = cloned
		candidate.cursors[name] = cursor
		owned = nextOwned
	}
	if _, err := decoder.Token(); err != nil {
		return fmt.Errorf("closing large segment restore: %w", err)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("decoding large segment restore: trailing JSON value")
		}
		return fmt.Errorf("decoding large segment restore trailer: %w", err)
	}

	commitErr := durable.ReplaceAllWithCursors(candidate.Export(), cloneCursors(candidate.cursors))
	if commitErr != nil && !errors.Is(commitErr, persistent.ErrLargeSegmentCommitCommitted) {
		return fmt.Errorf("committing large segment restore: %w", commitErr)
	}
	if publish != nil {
		if err := publish(candidate); err != nil {
			outcome := errors.Join(persistent.ErrLargeSegmentCommitCommitted, err)
			return fmt.Errorf("publishing committed large segment restore: %w", outcome)
		}
	}
	if commitErr != nil {
		return fmt.Errorf("large segment restore committed after durable error: %w", commitErr)
	}
	return nil
}

// LargeSegmentDestinationPolicy is an exact allowlist. Empty lists and implicit destinations are rejected.
type LargeSegmentDestinationPolicy struct {
	// Schemes is the exact allowed URL scheme list.
	Schemes []string
	// Hosts is the exact allowed destination hostname list.
	Hosts []string
	// Ports is the exact allowed destination port list.
	Ports []string
	// Addresses is the allowed resolved-address CIDR list.
	Addresses []string
}

// LargeSegmentResolver resolves destination addresses before each connection.
type LargeSegmentResolver interface {
	// LookupIPAddr resolves a destination host for policy validation before dialing.
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
}

type compiledLargeSegmentPolicy struct {
	schemes   map[string]struct{}
	hosts     map[string]struct{}
	ports     map[string]struct{}
	addresses []netip.Prefix
	resolver  LargeSegmentResolver
}

// NewLargeSegmentHTTPClient builds a client that validates every request URL and every resolved dial address.
// Redirects drop all headers and bodies so credentials are never forwarded. Compression is decoded by the bounded reader.
func NewLargeSegmentHTTPClient(policy LargeSegmentDestinationPolicy, resolver LargeSegmentResolver) (*http.Client, error) {
	compiled, err := compileLargeSegmentPolicy(policy, resolver)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DisableCompression = true
	transport.DialContext = compiled.dialContext
	client := &http.Client{Transport: largeSegmentRoundTripper{policy: compiled, next: transport}}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > maxLargeSegmentRedirects {
			return ErrLargeSegmentRedirectLimit
		}
		if err := compiled.validateURL(req.URL); err != nil {
			return err
		}
		clear(req.Header)
		req.Body = nil
		req.GetBody = nil
		req.ContentLength = 0
		return nil
	}
	return client, nil
}

func compileLargeSegmentPolicy(policy LargeSegmentDestinationPolicy, resolver LargeSegmentResolver) (*compiledLargeSegmentPolicy, error) {
	if len(policy.Schemes) == 0 || len(policy.Hosts) == 0 || len(policy.Ports) == 0 || len(policy.Addresses) == 0 {
		return nil, fmt.Errorf("%w: policy allowlists must be explicit", ErrLargeSegmentDestination)
	}
	compiled := &compiledLargeSegmentPolicy{
		schemes: make(map[string]struct{}, len(policy.Schemes)), hosts: make(map[string]struct{}, len(policy.Hosts)),
		ports: make(map[string]struct{}, len(policy.Ports)), resolver: resolver,
	}
	if compiled.resolver == nil {
		compiled.resolver = net.DefaultResolver
	}
	for _, scheme := range policy.Schemes {
		compiled.schemes[strings.ToLower(scheme)] = struct{}{}
	}
	for _, host := range policy.Hosts {
		if host == "" {
			return nil, fmt.Errorf("%w: empty host", ErrLargeSegmentDestination)
		}
		compiled.hosts[strings.ToLower(host)] = struct{}{}
	}
	for _, port := range policy.Ports {
		value, err := strconv.Atoi(port)
		if err != nil || value < 1 || value > 65535 {
			return nil, fmt.Errorf("%w: invalid port", ErrLargeSegmentDestination)
		}
		compiled.ports[port] = struct{}{}
	}
	for _, address := range policy.Addresses {
		prefix, err := netip.ParsePrefix(address)
		if err != nil {
			addr, addrErr := netip.ParseAddr(address)
			if addrErr != nil {
				return nil, fmt.Errorf("%w: invalid address policy", ErrLargeSegmentDestination)
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		compiled.addresses = append(compiled.addresses, prefix)
	}
	return compiled, nil
}

type largeSegmentRoundTripper struct {
	policy *compiledLargeSegmentPolicy
	next   http.RoundTripper
}

func (t largeSegmentRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := t.policy.validateURL(request.URL); err != nil {
		return nil, err
	}
	return t.next.RoundTrip(request)
}

func (t largeSegmentRoundTripper) CloseIdleConnections() {
	if closer, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (p *compiledLargeSegmentPolicy) validateURL(destination *url.URL) error {
	if destination == nil || destination.User != nil || destination.Host == "" {
		return fmt.Errorf("%w: malformed URL or embedded credentials", ErrLargeSegmentDestination)
	}
	scheme := strings.ToLower(destination.Scheme)
	if _, ok := p.schemes[scheme]; !ok {
		return fmt.Errorf("%w: scheme", ErrLargeSegmentDestination)
	}
	port := destination.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		default:
			return fmt.Errorf("%w: missing port", ErrLargeSegmentDestination)
		}
	}
	return p.validateHostPort(destination.Hostname(), port)
}

func (p *compiledLargeSegmentPolicy) validateHostPort(host, port string) error {
	if _, ok := p.hosts[strings.ToLower(host)]; !ok {
		return fmt.Errorf("%w: host", ErrLargeSegmentDestination)
	}
	if _, ok := p.ports[port]; !ok {
		return fmt.Errorf("%w: port", ErrLargeSegmentDestination)
	}
	return nil
}

func (p *compiledLargeSegmentPolicy) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("%w: malformed dial address", ErrLargeSegmentDestination)
	}
	if err := p.validateHostPort(host, port); err != nil {
		return nil, err
	}
	resolved, err := p.resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolving large segment destination: %w", err)
	}
	if len(resolved) == 0 {
		return nil, fmt.Errorf("%w: no resolved addresses", ErrLargeSegmentDestination)
	}
	for _, candidate := range resolved {
		addr, ok := netip.AddrFromSlice(candidate.IP)
		if !ok || !p.addressAllowed(addr.Unmap()) {
			return nil, fmt.Errorf("%w: resolved address", ErrLargeSegmentDestination)
		}
	}
	var dialer net.Dialer
	var lastErr error
	for _, candidate := range resolved {
		host := candidate.IP.String()
		if candidate.Zone != "" {
			host += "%" + candidate.Zone
		}
		connection, err := dialer.DialContext(ctx, network, net.JoinHostPort(host, port))
		if err == nil {
			return connection, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("connecting to approved large segment destination: %w", lastErr)
}

func (p *compiledLargeSegmentPolicy) addressAllowed(address netip.Addr) bool {
	for _, prefix := range p.addresses {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

// LargeSegmentProtocolLimits bounds compressed bytes, decoded bytes and parsed membership objects.
type LargeSegmentProtocolLimits struct {
	// MaxCompressedBytes bounds response bytes before decompression.
	MaxCompressedBytes int64
	// MaxDecodedBytes bounds CSV bytes after decompression.
	MaxDecodedBytes int64
	// MaxKeys bounds parsed membership objects.
	MaxKeys int64
}

// DownloadCellLargeSegment downloads and parses one CSV definition within explicit bounds. Response bodies and gzip
// readers are closed on every return path, and close errors join the returned error. Dependency-internal transient
// allocations remain outside this local bound.
func DownloadCellLargeSegment(
	ctx context.Context,
	client *http.Client,
	definition *dtos.LargeSegmentRFDResponseDTO,
	limits LargeSegmentProtocolLimits,
) (segment *dtos.LargeSegment, resultErr error) {
	if client == nil || definition == nil {
		return nil, errors.New("large segment download requires a client and definition")
	}
	if err := persistent.ValidateLargeSegmentDefinition(*definition); err != nil {
		return nil, err
	}
	if definition.NotificationType != persistent.LargeSegmentNewDefinition || definition.RFD == nil {
		return nil, ErrLargeSegmentDownloadDefinition
	}
	if limits.MaxCompressedBytes <= 0 || limits.MaxDecodedBytes <= 0 || limits.MaxKeys < 0 {
		return nil, errors.New("large segment protocol limits are invalid")
	}
	if limits.MaxKeys > math.MaxInt64/largeSegmentStringHeaderBytes {
		return nil, ErrLargeSegmentEnvelopeExceeded
	}
	required, err := addBytes(limits.MaxCompressedBytes, limits.MaxDecodedBytes)
	if err == nil {
		required, err = addBytes(required, limits.MaxKeys*largeSegmentStringHeaderBytes)
	}
	if err != nil {
		return nil, ErrLargeSegmentEnvelopeExceeded
	}
	rfd := definition.RFD
	if rfd.Data.FileSize > limits.MaxCompressedBytes || rfd.Data.TotalKeys > limits.MaxKeys {
		return nil, ErrLargeSegmentEnvelopeExceeded
	}
	method := rfd.Params.Method
	if method == "" {
		method = http.MethodGet
	}
	request, err := http.NewRequestWithContext(ctx, method, rfd.Params.URL, bytes.NewReader(rfd.Params.Body))
	if err != nil {
		return nil, fmt.Errorf("constructing large segment request: %w", err)
	}
	request.Header = rfd.Params.Headers.Clone()
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("downloading large segment: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, response.Body.Close()) }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("downloading large segment: HTTP status %d", response.StatusCode)
	}
	if response.ContentLength > limits.MaxCompressedBytes {
		return nil, ErrLargeSegmentEnvelopeExceeded
	}
	compressed, err := readLargeSegmentBytes(ctx, response.Body, limits.MaxCompressedBytes)
	if err != nil {
		return nil, err
	}
	var decoded io.Reader = bytes.NewReader(compressed)
	if strings.EqualFold(response.Header.Get("Content-Encoding"), "gzip") {
		gzipReader, err := gzip.NewReader(decoded)
		if err != nil {
			return nil, fmt.Errorf("opening large segment gzip stream: %w", err)
		}
		defer func() { resultErr = errors.Join(resultErr, gzipReader.Close()) }()
		decoded = gzipReader
	}
	reader := csv.NewReader(&largeSegmentBoundedReader{ctx: ctx, reader: decoded, remaining: limits.MaxDecodedBytes})
	reader.FieldsPerRecord = 1
	reader.ReuseRecord = true
	keys := make([]string, 0, min(rfd.Data.TotalKeys, 1024))
	for {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parsing bounded large segment CSV: %w", err)
		}
		if int64(len(keys)) >= limits.MaxKeys {
			return nil, ErrLargeSegmentEnvelopeExceeded
		}
		keys = append(keys, strings.Clone(record[0]))
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	return &dtos.LargeSegment{Name: definition.Name, Keys: keys, ChangeNumber: definition.ChangeNumber}, nil
}

func readLargeSegmentBytes(ctx context.Context, reader io.Reader, limit int64) ([]byte, error) {
	encoded, err := io.ReadAll(&largeSegmentBoundedReader{ctx: ctx, reader: reader, remaining: limit})
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

type largeSegmentRestorePath uint8

const (
	restoreJSONUnknown largeSegmentRestorePath = iota
	restoreJSONRoot
	restoreJSONEntity
	restoreJSONDefinition
	restoreJSONRFD
	restoreJSONData
	restoreJSONParams
	restoreJSONKeys
	restoreJSONHeaders
	restoreJSONHeaderValues
	restoreJSONName
	restoreJSONType
	restoreJSONSpec
	restoreJSONMethod
	restoreJSONURL
	restoreJSONBody
	restoreJSONObjectKey
	restoreJSONHeaderName
	restoreJSONKey
	restoreJSONHeaderValue
)

type largeSegmentRestoreFrame struct {
	path      largeSegmentRestorePath
	object    bool
	expectKey bool
	value     largeSegmentRestorePath
}

// largeSegmentRestoreAdmission observes the JSON stream before the decoder receives it.
// It charges retained fields as their decoded bytes arrive, so one oversized entity cannot be fully materialized first.
type largeSegmentRestoreAdmission struct {
	reader   io.Reader
	max      int64
	owned    int64
	err      error
	frames   []largeSegmentRestoreFrame
	inString bool
	kind     largeSegmentRestorePath

	escape          byte
	unicodeLeft     int
	unicodeValue    rune
	pendingHigh     bool
	highSurrogate   rune
	stringBytes     int64
	last            [2]byte
	capture         [32]byte
	captureLen      int
	captureOverflow bool
	utf8Expected    int
	utf8Length      int
	utf8Buffer      [utf8.UTFMax]byte
}

func newLargeSegmentRestoreAdmission(reader io.Reader, maxBytes int64) *largeSegmentRestoreAdmission {
	return &largeSegmentRestoreAdmission{reader: reader, max: maxBytes, owned: 64, frames: make([]largeSegmentRestoreFrame, 0, 8)}
}

func (a *largeSegmentRestoreAdmission) Read(buffer []byte) (int, error) {
	if a.err != nil {
		return 0, a.err
	}
	if len(buffer) == 0 {
		return 0, nil
	}
	readBuffer := buffer
	if len(readBuffer) > largeSegmentRestoreReadBatchSize {
		readBuffer = readBuffer[:largeSegmentRestoreReadBatchSize]
	}
	read, err := a.reader.Read(readBuffer)
	for idx := 0; idx < read; idx++ {
		if admissionErr := a.consume(readBuffer[idx]); admissionErr != nil {
			a.err = admissionErr
			return idx, a.err
		}
	}
	return read, err
}

func (a *largeSegmentRestoreAdmission) consume(value byte) error {
	if a.inString {
		return a.consumeStringByte(value)
	}
	switch value {
	case ' ', '\t', '\r', '\n':
		return nil
	case '"':
		return a.startString()
	case '{', '[':
		return a.startContainer(value)
	case '}', ']':
		if len(a.frames) == 0 {
			return errors.New("decoding large segment restore: unexpected container close")
		}
		a.frames = a.frames[:len(a.frames)-1]
	case ',':
		if len(a.frames) > 0 {
			frame := &a.frames[len(a.frames)-1]
			if frame.object {
				frame.expectKey = true
				frame.value = restoreJSONUnknown
			}
		}
	}
	return nil
}

func (a *largeSegmentRestoreAdmission) startContainer(delimiter byte) error {
	if len(a.frames) >= 64 {
		return ErrLargeSegmentEnvelopeExceeded
	}
	path := restoreJSONRoot
	if len(a.frames) > 0 {
		parent := a.frames[len(a.frames)-1]
		path = restoreJSONUnknown
		if parent.object {
			path = parent.value
		} else if parent.path == restoreJSONRoot {
			path = restoreJSONEntity
		}
	}
	switch path {
	case restoreJSONEntity:
		if err := a.add(256 + largeSegmentEntityOwnershipBytes + largeSegmentCursorOwnershipBytes); err != nil { // Entity plus entity/cursor map ownership.
			return err
		}
	case restoreJSONRFD:
		if err := a.add(128); err != nil {
			return err
		}
	}
	a.frames = append(a.frames, largeSegmentRestoreFrame{
		path: path, object: delimiter == '{', expectKey: delimiter == '{',
	})
	return nil
}

func (a *largeSegmentRestoreAdmission) startString() error {
	if len(a.frames) == 0 {
		return errors.New("decoding large segment restore: string outside a container")
	}
	frame := &a.frames[len(a.frames)-1]
	a.kind = restoreJSONUnknown
	if frame.object {
		if frame.expectKey {
			a.kind = restoreJSONObjectKey
			if frame.path == restoreJSONHeaders {
				a.kind = restoreJSONHeaderName
			}
		} else {
			a.kind = frame.value
		}
	} else {
		switch frame.path {
		case restoreJSONKeys:
			a.kind = restoreJSONKey
		case restoreJSONHeaderValues:
			a.kind = restoreJSONHeaderValue
		}
	}
	a.inString = true
	a.escape = 0
	a.unicodeLeft = 0
	a.unicodeValue = 0
	a.pendingHigh = false
	a.highSurrogate = 0
	a.stringBytes = 0
	a.last = [2]byte{}
	a.captureLen = 0
	a.captureOverflow = false
	a.utf8Expected = 0
	a.utf8Length = 0
	switch a.kind {
	case restoreJSONKey:
		return a.add(24)
	case restoreJSONHeaderValue:
		return a.add(16)
	case restoreJSONHeaderName:
		return a.add(32)
	default:
		return nil
	}
}

func (a *largeSegmentRestoreAdmission) consumeStringByte(value byte) error {
	if a.escape != 0 {
		return a.consumeEscape(value)
	}
	if a.pendingHigh && value != '\\' {
		if err := a.flushHighSurrogate(); err != nil {
			return err
		}
	}
	if a.utf8Expected > 0 {
		return a.consumeUTF8Continuation(value)
	}
	switch value {
	case '"':
		return a.finishString()
	case '\\':
		a.escape = value
		return nil
	}
	if value < 0x20 {
		return errors.New("decoding large segment restore: control byte in string")
	}
	if value < utf8.RuneSelf {
		return a.recordStringByte(value)
	}
	a.utf8Length = 1
	a.utf8Buffer[0] = value
	switch {
	case value >= 0xC2 && value <= 0xDF:
		a.utf8Expected = 1
	case value >= 0xE0 && value <= 0xEF:
		a.utf8Expected = 2
	case value >= 0xF0 && value <= 0xF4:
		a.utf8Expected = 3
	default:
		return errors.New("decoding large segment restore: invalid UTF-8")
	}
	return a.recordStringByte(value)
}

func (a *largeSegmentRestoreAdmission) consumeUTF8Continuation(value byte) error {
	if value < 0x80 || value > 0xBF || a.utf8Length >= utf8.UTFMax {
		return errors.New("decoding large segment restore: invalid UTF-8 continuation")
	}
	a.utf8Buffer[a.utf8Length] = value
	a.utf8Length++
	a.utf8Expected--
	if a.utf8Expected == 0 {
		r, size := utf8.DecodeRune(a.utf8Buffer[:a.utf8Length])
		if r == utf8.RuneError && size == 1 {
			return errors.New("decoding large segment restore: invalid UTF-8 sequence")
		}
	}
	return a.recordStringByte(value)
}

func (a *largeSegmentRestoreAdmission) consumeEscape(value byte) error {
	if a.escape == 'u' {
		if a.unicodeLeft == 4 {
			a.unicodeValue = 0
		}
		nibble := largeSegmentHexNibble(value)
		if nibble < 0 {
			return errors.New("decoding large segment restore: invalid Unicode escape")
		}
		a.unicodeValue = a.unicodeValue<<4 | nibble
		a.unicodeLeft--
		if a.unicodeLeft == 0 {
			a.escape = 0
			return a.recordUnicodeCodeUnit(a.unicodeValue)
		}
		return nil
	}
	if a.pendingHigh && value != 'u' {
		if err := a.flushHighSurrogate(); err != nil {
			return err
		}
	}
	a.escape = 0
	switch value {
	case '"', '\\', '/':
		return a.recordStringByte(value)
	case 'b':
		return a.recordStringByte('\b')
	case 'f':
		return a.recordStringByte('\f')
	case 'n':
		return a.recordStringByte('\n')
	case 'r':
		return a.recordStringByte('\r')
	case 't':
		return a.recordStringByte('\t')
	case 'u':
		a.escape = 'u'
		a.unicodeLeft = 4
		return nil
	default:
		return errors.New("decoding large segment restore: invalid string escape")
	}
}

func largeSegmentHexNibble(value byte) rune {
	switch {
	case value >= '0' && value <= '9':
		return rune(value - '0')
	case value >= 'a' && value <= 'f':
		return rune(value-'a') + 10
	case value >= 'A' && value <= 'F':
		return rune(value-'A') + 10
	default:
		return -1
	}
}

func (a *largeSegmentRestoreAdmission) recordUnicodeCodeUnit(r rune) error {
	if a.pendingHigh {
		high := a.highSurrogate
		a.pendingHigh = false
		if r >= 0xDC00 && r <= 0xDFFF {
			return a.recordStringRune(utf16.DecodeRune(high, r))
		}
		if err := a.recordStringRune(utf8.RuneError); err != nil {
			return err
		}
	}
	if r >= 0xD800 && r <= 0xDBFF {
		a.pendingHigh = true
		a.highSurrogate = r
		return nil
	}
	if r >= 0xDC00 && r <= 0xDFFF {
		r = utf8.RuneError
	}
	return a.recordStringRune(r)
}

func (a *largeSegmentRestoreAdmission) flushHighSurrogate() error {
	a.pendingHigh = false
	return a.recordStringRune(utf8.RuneError)
}

func (a *largeSegmentRestoreAdmission) recordStringRune(r rune) error {
	var encoded [utf8.UTFMax]byte
	size := utf8.EncodeRune(encoded[:], r)
	for _, value := range encoded[:size] {
		if err := a.recordStringByte(value); err != nil {
			return err
		}
	}
	return nil
}

func (a *largeSegmentRestoreAdmission) recordStringByte(value byte) error {
	if a.kind == restoreJSONBody && (value == '\r' || value == '\n') {
		return nil
	}
	a.stringBytes++
	a.last = [2]byte{a.last[1], value}
	if a.kind == restoreJSONObjectKey {
		if a.captureLen < len(a.capture) {
			a.capture[a.captureLen] = value
			a.captureLen++
		} else {
			a.captureOverflow = true
		}
	}
	switch a.kind {
	case restoreJSONName, restoreJSONType, restoreJSONSpec, restoreJSONMethod, restoreJSONURL,
		restoreJSONKey, restoreJSONHeaderValue, restoreJSONHeaderName:
		return a.add(1)
	case restoreJSONBody:
		if a.stringBytes > 1 && a.stringBytes%4 == 1 {
			return a.add(3)
		}
	}
	return nil
}

func (a *largeSegmentRestoreAdmission) finishString() error {
	if a.escape != 0 || a.unicodeLeft != 0 || a.utf8Expected != 0 {
		return errors.New("decoding large segment restore: incomplete string escape")
	}
	if a.pendingHigh {
		if err := a.flushHighSurrogate(); err != nil {
			return err
		}
	}
	a.inString = false
	if a.kind == restoreJSONBody {
		remainder := a.stringBytes % 4
		decoded := remainder * 6 / 8
		if remainder == 0 && a.stringBytes > 0 {
			decoded = 3
		}
		if a.last[1] == '=' {
			decoded--
			if a.last[0] == '=' {
				decoded--
			}
		}
		if decoded > 0 {
			if err := a.add(decoded); err != nil {
				return err
			}
		}
	}
	if len(a.frames) == 0 {
		return nil
	}
	frame := &a.frames[len(a.frames)-1]
	if a.kind == restoreJSONObjectKey || a.kind == restoreJSONHeaderName {
		frame.expectKey = false
		frame.value = restoreJSONUnknown
		if a.kind == restoreJSONHeaderName {
			frame.value = restoreJSONHeaderValues
		} else if !a.captureOverflow {
			frame.value = largeSegmentRestoreField(frame.path, a.capture[:a.captureLen])
		}
	}
	return nil
}

func largeSegmentRestoreField(container largeSegmentRestorePath, name []byte) largeSegmentRestorePath {
	matches := func(want string) bool { return bytes.EqualFold(name, []byte(want)) }
	switch container {
	case restoreJSONEntity:
		if matches("definition") {
			return restoreJSONDefinition
		}
		if matches("keys") {
			return restoreJSONKeys
		}
	case restoreJSONDefinition:
		if matches("n") {
			return restoreJSONName
		}
		if matches("t") {
			return restoreJSONType
		}
		if matches("v") {
			return restoreJSONSpec
		}
		if matches("rfd") {
			return restoreJSONRFD
		}
	case restoreJSONRFD:
		if matches("d") {
			return restoreJSONData
		}
		if matches("p") {
			return restoreJSONParams
		}
	case restoreJSONParams:
		if matches("m") {
			return restoreJSONMethod
		}
		if matches("u") {
			return restoreJSONURL
		}
		if matches("h") {
			return restoreJSONHeaders
		}
		if matches("b") {
			return restoreJSONBody
		}
	}
	return restoreJSONUnknown
}

func (a *largeSegmentRestoreAdmission) add(bytes int64) error {
	if bytes < 0 || a.owned > math.MaxInt64-bytes || a.owned+bytes > a.max {
		return ErrLargeSegmentEnvelopeExceeded
	}
	a.owned += bytes
	return nil
}

type largeSegmentBoundedReader struct {
	ctx       context.Context
	reader    io.Reader
	remaining int64
}

func (r *largeSegmentBoundedReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.remaining < 0 {
		return 0, ErrLargeSegmentEnvelopeExceeded
	}
	if int64(len(buffer)) > r.remaining+1 {
		buffer = buffer[:r.remaining+1]
	}
	read, err := r.reader.Read(buffer)
	if int64(read) > r.remaining {
		r.remaining = -1
		return read, ErrLargeSegmentEnvelopeExceeded
	}
	r.remaining -= int64(read)
	return read, err
}
