package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
)

type largeSegmentResolverFunc func(context.Context, string) ([]net.IPAddr, error)

func (f largeSegmentResolverFunc) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return f(ctx, host)
}

func largeSegmentPolicyForTest(t *testing.T, rawURL string) LargeSegmentDestinationPolicy {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return LargeSegmentDestinationPolicy{
		Schemes: []string{parsed.Scheme}, Hosts: []string{parsed.Hostname()}, Ports: []string{parsed.Port()}, Addresses: []string{"127.0.0.1/32"},
	}
}

func largeSegmentDefinitionForTest(rawURL string, compressedSize, decodedKeys int64) *dtos.LargeSegmentRFDResponseDTO {
	return &dtos.LargeSegmentRFDResponseDTO{
		Name: "large", NotificationType: "LS_NEW_DEFINITION", SpecVersion: "1.0", ChangeNumber: 20,
		RFD: &dtos.RFD{
			Data:   dtos.Data{Format: 1, FileSize: compressedSize, TotalKeys: decodedKeys},
			Params: dtos.Params{Method: http.MethodGet, URL: rawURL, Headers: http.Header{"Authorization": []string{"Bearer cell"}}},
		},
	}
}

func newLargeSegmentReservationForTest(t *testing.T, bytes int64) (*ResourceGovernor, *Reservation) {
	t.Helper()
	const capacity = int64(1 << 20)
	governor, err := NewResourceGovernor(conf.ResourceConfig{MaxCellBytes: capacity, MaxProcessBytes: capacity}, ResourceEnvelope{})
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := governor.TryReserveDelta(context.Background(), "cell", bytes)
	if err != nil {
		t.Fatal(err)
	}
	return governor, reservation
}

func largeSegmentRequiredForTest(limits LargeSegmentProtocolLimits) int64 {
	return limits.MaxCompressedBytes + limits.MaxDecodedBytes + limits.MaxKeys*int64(2*strconv.IntSize/8)
}

func assertLargeSegmentReservationReleased(t *testing.T, governor *ResourceGovernor, reservation *Reservation) {
	t.Helper()
	if used := governor.CellUsed("cell"); used != 0 {
		t.Fatalf("cell retained %d bytes after download", used)
	}
	if _, err := reservation.CompleteMeasured(0); err != nil {
		t.Fatalf("repeated release: %v", err)
	}
	if used := governor.CellUsed("cell"); used != 0 {
		t.Fatalf("repeated release changed cell accounting to %d", used)
	}
}

func TestLargeSegmentProtocolBoundsAndHostileDestinations(t *testing.T) {
	t.Run("redirect policy and credential stripping", func(t *testing.T) {
		var redirectedAuth atomic.Value
		redirectedAuth.Store("not-called")
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectedAuth.Store(r.Header.Get("Authorization"))
			_, _ = w.Write([]byte("key-a\n"))
		}))
		defer target.Close()
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer cell" {
				t.Errorf("approved direct request lost credentials")
			}
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer source.Close()
		policy := largeSegmentPolicyForTest(t, source.URL)
		targetURL, _ := url.Parse(target.URL)
		policy.Ports = append(policy.Ports, targetURL.Port())
		client, err := NewLargeSegmentHTTPClient(policy, nil)
		if err != nil {
			t.Fatal(err)
		}
		request, _ := http.NewRequest(http.MethodGet, source.URL, nil)
		request.Header.Set("Authorization", "Bearer cell")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if got := redirectedAuth.Load().(string); got != "" {
			t.Fatalf("redirect forwarded credentials %q", got)
		}

		blockedTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("disallowed redirect destination received a connection")
		}))
		defer blockedTarget.Close()
		blockedSource := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, blockedTarget.URL, http.StatusFound)
		}))
		defer blockedSource.Close()
		blockedPolicy := largeSegmentPolicyForTest(t, blockedSource.URL)
		blockedClient, err := NewLargeSegmentHTTPClient(blockedPolicy, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := blockedClient.Get(blockedSource.URL); !errors.Is(err, ErrLargeSegmentDestination) {
			t.Fatalf("disallowed redirect error = %v", err)
		}
	})

	t.Run("redirect chain limit and exact release", func(t *testing.T) {
		var hits atomic.Int64
		finalPage := 0
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page := 0
			_, _ = fmt.Sscanf(r.URL.Path, "/%d", &page)
			hits.Add(1)
			if page < finalPage {
				http.Redirect(w, r, fmt.Sprintf("%s/%d", server.URL, page+1), http.StatusFound)
				return
			}
			_, _ = w.Write([]byte("key-a\n"))
		}))
		defer server.Close()
		client, err := NewLargeSegmentHTTPClient(largeSegmentPolicyForTest(t, server.URL), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tt := range []struct {
			name      string
			finalPage int
			wantErr   bool
		}{
			{name: "at limit", finalPage: maxLargeSegmentRedirects},
			{name: "above limit", finalPage: maxLargeSegmentRedirects + 1, wantErr: true},
		} {
			t.Run(tt.name, func(t *testing.T) {
				finalPage = tt.finalPage
				before := hits.Load()
				limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 1}
				governor, reservation := newLargeSegmentReservationForTest(t, largeSegmentRequiredForTest(limits))
				segment, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(server.URL+"/0", 1, 1), limits, reservation)
				if tt.wantErr {
					if !errors.Is(err, ErrLargeSegmentRedirectLimit) {
						t.Fatalf("over-limit redirect error = %v", err)
					}
				} else if err != nil || len(segment.Keys) != 1 {
					t.Fatalf("at-limit redirect failed: segment=%+v err=%v", segment, err)
				}
				if got := hits.Load() - before; got != maxLargeSegmentRedirects+1 {
					t.Fatalf("redirect chain issued %d requests, want %d", got, maxLargeSegmentRedirects+1)
				}
				assertLargeSegmentReservationReleased(t, governor, reservation)
			})
		}
	})

	t.Run("redirect destination matrix and exact release", func(t *testing.T) {
		redirectTarget := ""
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirectTarget, http.StatusFound)
		}))
		defer source.Close()
		sourceURL, _ := url.Parse(source.URL)
		for _, tt := range []struct {
			name   string
			target string
		}{
			{name: "scheme", target: "ftp://127.0.0.1:" + sourceURL.Port()},
			{name: "host", target: "http://127.0.0.2:" + sourceURL.Port()},
			{name: "address", target: "http://redirect-address.test:" + sourceURL.Port()},
			{name: "port", target: "http://127.0.0.1:1"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				redirectTarget = tt.target
				policy := largeSegmentPolicyForTest(t, source.URL)
				var resolver LargeSegmentResolver
				if tt.name == "address" {
					policy.Hosts = append(policy.Hosts, "redirect-address.test")
					resolver = largeSegmentResolverFunc(func(ctx context.Context, host string) ([]net.IPAddr, error) {
						if host == "redirect-address.test" {
							return []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}}, nil
						}
						return net.DefaultResolver.LookupIPAddr(ctx, host)
					})
				}
				client, err := NewLargeSegmentHTTPClient(policy, resolver)
				if err != nil {
					t.Fatal(err)
				}
				limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 1}
				governor, reservation := newLargeSegmentReservationForTest(t, largeSegmentRequiredForTest(limits))
				_, err = DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(source.URL, 1, 1), limits, reservation)
				if !errors.Is(err, ErrLargeSegmentDestination) {
					t.Fatalf("disallowed redirect %s error = %v", tt.name, err)
				}
				assertLargeSegmentReservationReleased(t, governor, reservation)
			})
		}
	})

	t.Run("DNS rebinding validates every resolved address", func(t *testing.T) {
		var hits atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = w.Write([]byte("key-a\n"))
		}))
		defer server.Close()
		serverURL, _ := url.Parse(server.URL)
		policy := largeSegmentPolicyForTest(t, server.URL)
		policy.Hosts = []string{"rebind.test"}
		var calls atomic.Int64
		resolver := largeSegmentResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
			if calls.Add(1) == 1 {
				return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
			}
			return []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}}, nil
		})
		client, err := NewLargeSegmentHTTPClient(policy, resolver)
		if err != nil {
			t.Fatal(err)
		}
		endpoint := "http://rebind.test:" + serverURL.Port()
		response, err := client.Get(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		client.CloseIdleConnections()
		if _, err := client.Get(endpoint); !errors.Is(err, ErrLargeSegmentDestination) {
			t.Fatalf("DNS-rebound address error = %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("rebound destination received a connection, hits = %d", hits.Load())
		}
	})

	t.Run("malformed and disallowed direct destinations", func(t *testing.T) {
		var hits atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
		defer server.Close()
		policy := largeSegmentPolicyForTest(t, server.URL)
		client, err := NewLargeSegmentHTTPClient(policy, nil)
		if err != nil {
			t.Fatal(err)
		}
		serverURL, _ := url.Parse(server.URL)
		for _, endpoint := range []string{
			"://bad", "ftp://127.0.0.1:" + serverURL.Port(), "http://127.0.0.2:" + serverURL.Port(),
			"http://user@127.0.0.1:" + serverURL.Port(), "http://127.0.0.1:1",
		} {
			if response, err := client.Get(endpoint); err == nil {
				_ = response.Body.Close()
				t.Errorf("destination %q was accepted", endpoint)
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("disallowed direct destinations caused %d connections", hits.Load())
		}
	})

	t.Run("empty definition rejects before HTTP with exact release", func(t *testing.T) {
		var hits atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
		defer server.Close()
		client, err := NewLargeSegmentHTTPClient(largeSegmentPolicyForTest(t, server.URL), nil)
		if err != nil {
			t.Fatal(err)
		}
		definition := &dtos.LargeSegmentRFDResponseDTO{
			Name: "large", NotificationType: "LS_EMPTY", SpecVersion: "1.0", ChangeNumber: 20,
		}
		limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 1}
		governor, reservation := newLargeSegmentReservationForTest(t, largeSegmentRequiredForTest(limits))
		var downloadErr error
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Fatalf("LS_EMPTY download panicked: %v", recovered)
				}
			}()
			segment, err := DownloadCellLargeSegment(context.Background(), client, definition, limits, reservation)
			if segment != nil {
				t.Fatalf("LS_EMPTY download returned a segment: %+v", segment)
			}
			downloadErr = err
		}()
		if !errors.Is(downloadErr, ErrLargeSegmentDownloadDefinition) {
			t.Fatalf("LS_EMPTY download error = %v", downloadErr)
		}
		if hits.Load() != 0 {
			t.Fatalf("LS_EMPTY download made %d HTTP calls", hits.Load())
		}
		assertLargeSegmentReservationReleased(t, governor, reservation)
	})

	t.Run("plain and compressed bounds with exact release", func(t *testing.T) {
		plain := []byte("key-a\nkey-b\n")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(plain) }))
		defer server.Close()
		client, err := NewLargeSegmentHTTPClient(largeSegmentPolicyForTest(t, server.URL), nil)
		if err != nil {
			t.Fatal(err)
		}
		limits := LargeSegmentProtocolLimits{MaxCompressedBytes: int64(len(plain)), MaxDecodedBytes: int64(len(plain)), MaxKeys: 2}
		governor, reservation := newLargeSegmentReservationForTest(t, largeSegmentRequiredForTest(limits))
		segment, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(server.URL, int64(len(plain)), 2), limits, reservation)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(segment.Keys) != "[key-a key-b]" || segment.ChangeNumber != 20 {
			t.Fatalf("unexpected downloaded segment: %+v", segment)
		}
		assertLargeSegmentReservationReleased(t, governor, reservation)
	})

	t.Run("high compression within decoded bound", func(t *testing.T) {
		var decoded bytes.Buffer
		for i := range 100 {
			fmt.Fprintf(&decoded, "key-%03d-abcdefghijabcdefghij\n", i)
		}
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		_, _ = writer.Write(decoded.Bytes())
		_ = writer.Close()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(compressed.Bytes())
		}))
		defer server.Close()
		client, err := NewLargeSegmentHTTPClient(largeSegmentPolicyForTest(t, server.URL), nil)
		if err != nil {
			t.Fatal(err)
		}
		limits := LargeSegmentProtocolLimits{MaxCompressedBytes: int64(compressed.Len()), MaxDecodedBytes: int64(decoded.Len()), MaxKeys: 100}
		governor, reservation := newLargeSegmentReservationForTest(t, largeSegmentRequiredForTest(limits))
		segment, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(server.URL, int64(compressed.Len()), 100), limits, reservation)
		if err != nil || len(segment.Keys) != 100 {
			t.Fatalf("valid high-compression input failed: keys %d, %v", len(segment.Keys), err)
		}
		assertLargeSegmentReservationReleased(t, governor, reservation)
	})

	t.Run("compressed decoded and parser overruns release", func(t *testing.T) {
		plain := []byte("key-a\nkey-b\n")
		var hits atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = w.Write(plain)
		}))
		defer server.Close()
		client, err := NewLargeSegmentHTTPClient(largeSegmentPolicyForTest(t, server.URL), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tt := range []struct {
			name     string
			limits   LargeSegmentProtocolLimits
			declared int64
			keys     int64
		}{
			{name: "declared compressed", limits: LargeSegmentProtocolLimits{MaxCompressedBytes: 5, MaxDecodedBytes: 100, MaxKeys: 2}, declared: 6, keys: 2},
			{name: "actual compressed", limits: LargeSegmentProtocolLimits{MaxCompressedBytes: int64(len(plain) - 1), MaxDecodedBytes: 100, MaxKeys: 2}, declared: 1, keys: 2},
			{name: "decoded", limits: LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: int64(len(plain) - 1), MaxKeys: 2}, declared: int64(len(plain)), keys: 2},
			{name: "parser objects", limits: LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 1}, declared: int64(len(plain)), keys: 2},
		} {
			t.Run(tt.name, func(t *testing.T) {
				before := hits.Load()
				governor, reservation := newLargeSegmentReservationForTest(t, largeSegmentRequiredForTest(tt.limits))
				_, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(server.URL, tt.declared, tt.keys), tt.limits, reservation)
				if !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) {
					t.Fatalf("overrun error = %v", err)
				}
				if tt.name == "declared compressed" && hits.Load() != before {
					t.Fatal("declared over-envelope input reached HTTP")
				}
				assertLargeSegmentReservationReleased(t, governor, reservation)
			})
		}
	})

	t.Run("membership headers own admitted peak and overflow safely", func(t *testing.T) {
		plain := bytes.Repeat([]byte("a\n"), 64)
		var hits atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = w.Write(plain)
		}))
		defer server.Close()
		client, err := NewLargeSegmentHTTPClient(largeSegmentPolicyForTest(t, server.URL), nil)
		if err != nil {
			t.Fatal(err)
		}
		limits := LargeSegmentProtocolLimits{MaxCompressedBytes: int64(len(plain)), MaxDecodedBytes: int64(len(plain)), MaxKeys: 64}
		required := largeSegmentRequiredForTest(limits)
		for _, test := range []struct {
			name     string
			reserved int64
			wantErr  bool
		}{
			{name: "one byte below", reserved: required - 1, wantErr: true},
			{name: "exact envelope", reserved: required},
		} {
			t.Run(test.name, func(t *testing.T) {
				before := hits.Load()
				governor, reservation := newLargeSegmentReservationForTest(t, test.reserved)
				definition := largeSegmentDefinitionForTest(server.URL, int64(len(plain)), 64)
				segment, err := DownloadCellLargeSegment(context.Background(), client, definition, limits, reservation)
				if test.wantErr {
					if !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) {
						t.Fatalf("under-envelope error = %v", err)
					}
					if hits.Load() != before {
						t.Fatal("under-envelope membership admission reached HTTP")
					}
				} else {
					if err != nil || len(segment.Keys) != 1 || segment.Keys[0] != "a" {
						t.Fatalf("exact-envelope duplicate download = %+v, %v", segment, err)
					}
					entity, entityErr := persistent.NewLargeSegmentEntity(*definition, *segment)
					if entityErr != nil {
						t.Fatalf("constructing entity from compacted download: %v", entityErr)
					}
					_, store := openCellLargeSegmentStoreForTest(t, t.TempDir()+"/large.db")
					if commitErr := store.Commit(entity); commitErr != nil {
						t.Fatalf("committing compacted download: %v", commitErr)
					}
				}
				assertLargeSegmentReservationReleased(t, governor, reservation)
			})
		}

		overflow := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: math.MaxInt64}
		governor, reservation := newLargeSegmentReservationForTest(t, overflow.MaxCompressedBytes+overflow.MaxDecodedBytes)
		before := hits.Load()
		_, err = DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(server.URL, 1, 1), overflow, reservation)
		if !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) {
			t.Fatalf("membership-size overflow error = %v", err)
		}
		if hits.Load() != before {
			t.Fatal("overflowing membership admission reached HTTP")
		}
		assertLargeSegmentReservationReleased(t, governor, reservation)
	})

	t.Run("cancellation releases admitted work", func(t *testing.T) {
		started := make(chan struct{})
		var once sync.Once
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			once.Do(func() { close(started) })
			<-r.Context().Done()
		}))
		defer server.Close()
		client, err := NewLargeSegmentHTTPClient(largeSegmentPolicyForTest(t, server.URL), nil)
		if err != nil {
			t.Fatal(err)
		}
		limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 2}
		governor, reservation := newLargeSegmentReservationForTest(t, largeSegmentRequiredForTest(limits))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := DownloadCellLargeSegment(ctx, client, largeSegmentDefinitionForTest(server.URL, 1, 1), limits, reservation)
			done <- err
		}()
		<-started
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), context.Canceled.Error()) {
			t.Fatalf("cancellation error = %v", err)
		}
		assertLargeSegmentReservationReleased(t, governor, reservation)
	})
}
