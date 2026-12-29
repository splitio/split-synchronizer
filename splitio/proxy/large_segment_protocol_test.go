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
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
)

type largeSegmentResolverFunc func(context.Context, string) ([]net.IPAddr, error)

func (f largeSegmentResolverFunc) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return f(ctx, host)
}

type largeSegmentRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f largeSegmentRoundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type largeSegmentCloseTrackingReader struct {
	io.Reader
	closes int
	err    error
}

func (r *largeSegmentCloseTrackingReader) Close() error {
	r.closes++
	return r.err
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

func TestLargeSegmentProtocolBoundsAndHostileDestinations(t *testing.T) {
	t.Run("destination addresses are mandatory", func(t *testing.T) {
		policy := largeSegmentPolicyForTest(t, "http://127.0.0.1")
		policy.Addresses = nil
		client, err := NewLargeSegmentHTTPClient(policy, nil)
		if !errors.Is(err, ErrLargeSegmentDestination) {
			t.Fatalf("missing destination addresses error = %v", err)
		}
		if client != nil {
			t.Fatal("missing destination addresses returned a client")
		}
	})

	t.Run("response body closes once and close errors are returned", func(t *testing.T) {
		body := &largeSegmentCloseTrackingReader{Reader: strings.NewReader("key-a\n"), err: io.ErrUnexpectedEOF}
		client := &http.Client{Transport: largeSegmentRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        make(http.Header),
				Body:          body,
				ContentLength: int64(len("key-a\n")),
				Request:       request,
			}, nil
		})}
		limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 6, MaxDecodedBytes: 6, MaxKeys: 1}
		segment, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest("http://cell.test/large", 6, 1), limits)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("body close error = %v", err)
		}
		if body.closes != 1 {
			t.Fatalf("body closed %d times, want 1", body.closes)
		}
		if segment == nil || len(segment.Keys) != 1 || segment.Keys[0] != "key-a" {
			t.Fatalf("download before close error = %+v", segment)
		}
	})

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

				segment, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(server.URL+"/0", 1, 1), limits)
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

				_, err = DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(source.URL, 1, 1), limits)
				if !errors.Is(err, ErrLargeSegmentDestination) {
					t.Fatalf("disallowed redirect %s error = %v", tt.name, err)
				}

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

		var downloadErr error
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Fatalf("LS_EMPTY download panicked: %v", recovered)
				}
			}()
			segment, err := DownloadCellLargeSegment(context.Background(), client, definition, limits)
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

		segment, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(server.URL, int64(len(plain)), 2), limits)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(segment.Keys) != "[key-a key-b]" || segment.ChangeNumber != 20 {
			t.Fatalf("unexpected downloaded segment: %+v", segment)
		}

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

		segment, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(server.URL, int64(compressed.Len()), 100), limits)
		if err != nil || len(segment.Keys) != 100 {
			t.Fatalf("valid high-compression input failed: keys %d, %v", len(segment.Keys), err)
		}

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

				_, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(server.URL, tt.declared, tt.keys), tt.limits)
				if !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) {
					t.Fatalf("overrun error = %v", err)
				}
				if tt.name == "declared compressed" && hits.Load() != before {
					t.Fatal("declared over-envelope input reached HTTP")
				}

			})
		}
	})

	t.Run("membership overflow is rejected before download", func(t *testing.T) {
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
		definition := largeSegmentDefinitionForTest(server.URL, int64(len(plain)), 64)
		segment, err := DownloadCellLargeSegment(context.Background(), client, definition, limits)
		if err != nil || len(segment.Keys) != 1 || segment.Keys[0] != "a" {
			t.Fatalf("exact-envelope duplicate download = %+v, %v", segment, err)
		}
		entity, err := persistent.NewLargeSegmentEntity(*definition, *segment)
		if err != nil {
			t.Fatalf("constructing entity from duplicate-bearing download: %v", err)
		}
		if got := entity.RFDResponse.RFD.Data.TotalKeys; got != 1 {
			t.Fatalf("canonical entity key count = %d, want 1", got)
		}
		if definition.RFD.Data.TotalKeys != 64 {
			t.Fatalf("source definition key count mutated to %d", definition.RFD.Data.TotalKeys)
		}

		overflow := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: math.MaxInt64}
		before := hits.Load()
		_, err = DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest(server.URL, 1, 1), overflow)
		if !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) {
			t.Fatalf("membership-size overflow error = %v", err)
		}
		if hits.Load() != before {
			t.Fatal("overflowing membership admission reached HTTP")
		}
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

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := DownloadCellLargeSegment(ctx, client, largeSegmentDefinitionForTest(server.URL, 1, 1), limits)
			done <- err
		}()
		<-started
		cancel()
		err = <-done
		if err == nil {
			t.Fatal("cancellation returned nil error")
		}
		if !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), context.Canceled.Error()) {
			t.Fatalf("cancellation error = %v", err)
		}

	})
}
