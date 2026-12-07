package thirdparty

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/status-im/go-wallet-sdk/pkg/httptraffic"

	"github.com/status-im/status-go/pkg/security"
)

func TestHTTPClient_GetRequests(t *testing.T) {
	const (
		callDoGetRequest                = "DoGetRequest"
		callDoGetRequestWithCredentials = "DoGetRequestWithCredentials"
		callDoGetRequestWithEtag        = "DoGetRequestWithHeaders"
	)

	testData := []struct {
		name            string
		call            string
		url             string
		statusCode      int
		params          url.Values
		credentials     *BasicCreds
		etag            string
		expectedHeaders map[string]string
		expectedBody    []byte
		expectedEtag    string
	}{
		{
			name:       "simple get request with no params",
			call:       callDoGetRequest,
			url:        "/test-no-params",
			statusCode: http.StatusOK,
			expectedHeaders: map[string]string{
				"Content-Type": "application/json",
			},
			expectedBody: []byte("test response for no params"),
		},
		{
			name:       "simple get request with params",
			call:       callDoGetRequest,
			url:        "/test-params",
			statusCode: http.StatusOK,
			params: url.Values{
				"param1": []string{"value1"},
				"param2": []string{"value2"},
			},
			expectedHeaders: map[string]string{
				"Content-Type": "application/json",
			},
			expectedBody: []byte("test response for params"),
		},
		{
			name:       "simple get request with credentials",
			call:       callDoGetRequestWithCredentials,
			url:        "/test-credentials",
			statusCode: http.StatusOK,
			credentials: &BasicCreds{
				User:     security.NewSensitiveString("username"),
				Password: security.NewSensitiveString("password"),
			},
			expectedHeaders: map[string]string{
				"Content-Type": "application/json",
			},
			expectedBody: []byte("test response for credentials"),
		},
		{
			name:       "simple get request with etag not modified content",
			call:       callDoGetRequestWithEtag,
			url:        "/test-etag",
			statusCode: http.StatusNotModified,
			params: url.Values{
				"param1": []string{"value1"},
				"param2": []string{"value2"},
			},
			etag: "oldEtag",
			expectedHeaders: map[string]string{
				"Content-Type": "application/json",
				"ETag":         "oldEtag",
			},
			expectedBody: nil,
			expectedEtag: "oldEtag",
		},
		{
			name:       "simple get request with etag modified content",
			call:       callDoGetRequestWithEtag,
			url:        "/test-etag",
			statusCode: http.StatusOK,
			params: url.Values{
				"param1": []string{"value1"},
				"param2": []string{"value2"},
			},
			etag: "oldEtag",
			expectedHeaders: map[string]string{
				"Content-Type": "application/json",
				"ETag":         "newEtag",
			},
			expectedBody: []byte("test response for etag"),
			expectedEtag: "newEtag",
		},
	}

	ctx := context.Background()
	client := NewHTTPClient()
	for _, data := range testData {
		t.Run(data.name, func(t *testing.T) {
			server := createMockServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "GET", r.Method)
				require.Equal(t, data.url, r.URL.Path)
				for param, value := range data.params {
					require.Equal(t, value[0], r.URL.Query().Get(param))
				}
				if data.credentials != nil {
					authToken := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%s:%s", data.credentials.User.Reveal(), data.credentials.Password.Reveal())))
					require.Equal(t, fmt.Sprintf("Basic %s", authToken), r.Header.Get("Authorization"))
				}

				if data.etag != "" {
					require.Equal(t, data.etag, r.Header.Get("If-None-Match"))
				}

				for key, value := range data.expectedHeaders {
					w.Header().Set(key, value)
				}
				w.WriteHeader(data.statusCode)
				_, _ = w.Write(data.expectedBody)
			}))
			defer server.Close()

			if data.call == callDoGetRequest {
				response, err := client.DoGetRequest(ctx, server.URL+data.url, data.params)
				require.NoError(t, err)
				require.Equal(t, data.expectedBody, response)
			} else if data.call == callDoGetRequestWithCredentials {
				response, err := client.DoGetRequestWithCredentials(ctx, server.URL+data.url, data.params, data.credentials)
				require.NoError(t, err)
				require.Equal(t, data.expectedBody, response)
			} else if data.call == callDoGetRequestWithEtag {
				response, newEtag, err := client.DoGetRequestWithEtag(ctx, server.URL+data.url, data.params, data.etag)
				require.NoError(t, err)
				require.Equal(t, data.expectedBody, response)
				require.Equal(t, data.expectedEtag, newEtag)
			}
		})
	}
}

func createMockServer(handler http.HandlerFunc) *httptest.Server {
	return httptest.NewServer(handler)
}

func TestBuildURL(t *testing.T) {
	tests := []struct {
		name     string
		baseURL  string
		endpoint string
		wantURL  string
	}{
		{
			name:     "no slashes",
			baseURL:  "https://api.example.com",
			endpoint: "v1/data",
			wantURL:  "https://api.example.com/v1/data",
		},
		{
			name:     "proxy URL with trailing slash",
			baseURL:  "https://api.example.com/",
			endpoint: "v1/data",
			wantURL:  "https://api.example.com/v1/data",
		},
		{
			name:     "endpoint with leading slash",
			baseURL:  "https://api.example.com",
			endpoint: "/v1/data",
			wantURL:  "https://api.example.com/v1/data",
		},
		{
			name:     "both with slashes",
			baseURL:  "https://api.example.com/",
			endpoint: "/v1/data",
			wantURL:  "https://api.example.com/v1/data",
		},
		{
			name:     "multiple trailing slashes",
			baseURL:  "https://api.example.com///",
			endpoint: "v1/data",
			wantURL:  "https://api.example.com/v1/data",
		},
		{
			name:     "multiple leading slashes",
			baseURL:  "https://api.example.com",
			endpoint: "///v1/data",
			wantURL:  "https://api.example.com/v1/data",
		},
	}

	client := NewHTTPClient()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := client.BuildURL(tt.baseURL, tt.endpoint)
			require.Equal(t, tt.wantURL, got)
		})
	}
}

func TestFetchDataCompression(t *testing.T) {
	tests := []struct {
		name           string
		useGzip        bool
		enableGzip     bool
		responseBody   string
		expectedStatus int
	}{
		{
			name:           "server sends plain text when gzip not requested",
			useGzip:        false,
			enableGzip:     false,
			responseBody:   `{"data": "test"}`,
			expectedStatus: http.StatusOK,
		},
		{
			name:           "server sends plain text when gzip requested",
			useGzip:        false,
			enableGzip:     true,
			responseBody:   `{"data": "test"}`,
			expectedStatus: http.StatusOK,
		},
		{
			name:           "server sends gzip when requested",
			useGzip:        true,
			enableGzip:     true,
			responseBody:   `{"data": "test"}`,
			expectedStatus: http.StatusOK,
		},
	}

	ctx := context.Background()
	client := NewHTTPClient()
	creds := BasicCreds{User: security.NewSensitiveString("testuser"), Password: security.NewSensitiveString("testpass")}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create test server
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Check if client requested gzip
				acceptsGzip := false
				for _, encoding := range r.Header["Accept-Encoding"] {
					if encoding == "gzip" {
						acceptsGzip = true
						break
					}
				}

				// Verify auth
				username, password, ok := r.BasicAuth()
				require.True(t, ok)
				require.Equal(t, "testuser", username)
				require.Equal(t, "testpass", password)

				if tt.useGzip && acceptsGzip {
					// Send gzipped response
					gzippedData, err := gzipEncode([]byte(tt.responseBody))
					require.NoError(t, err)

					w.Header().Set("Content-Encoding", "gzip")
					w.WriteHeader(tt.expectedStatus)
					_, err = w.Write(gzippedData)
					require.NoError(t, err)
				} else {
					// Send plain response
					w.WriteHeader(tt.expectedStatus)
					_, err := w.Write([]byte(tt.responseBody))
					require.NoError(t, err)
				}
			}))
			defer server.Close()

			options := []RequestOption{}
			if tt.enableGzip {
				options = append(options, WithGzip())
			}
			// Make request
			body, err := client.DoGetRequestWithCredentials(ctx, server.URL, nil, &creds, options...)

			// Verify response
			require.NoError(t, err)
			require.Equal(t, tt.responseBody, string(body))
		})
	}
}

func gzipEncode(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gzipWriter := gzip.NewWriter(&buf)
	_, err := gzipWriter.Write(data)
	if err != nil {
		return nil, err
	}
	err = gzipWriter.Close()
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func TestDoWithExponentialBackoff_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("success"))
	}))
	defer server.Close()

	client := &http.Client{}
	req, err := http.NewRequest(http.MethodGet, server.URL, nil)
	require.NoError(t, err)

	resp, err := DoWithExponentialBackoff(client, req, "test-provider")
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()
}

func TestDoWithExponentialBackoff_RateLimit(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
		} else {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("success after retry"))
		}
	}))
	defer server.Close()

	client := &http.Client{}
	req, err := http.NewRequest(http.MethodGet, server.URL, nil)
	require.NoError(t, err)

	resp, err := DoWithExponentialBackoff(client, req, "test-provider")
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.GreaterOrEqual(t, attempts, 3, "Should have retried at least twice before succeeding")
	resp.Body.Close()
}

func TestDoWithExponentialBackoff_CancelsRateLimitWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusTooManyRequests, Body: http.NoBody}, nil
		})}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.invalid", nil)
		require.NoError(t, err)

		result := make(chan error, 1)
		go func() {
			_, err := DoWithExponentialBackoff(client, req, "test-provider")
			result <- err
		}()

		// The first response has been processed and backoff is waiting on its timer.
		synctest.Wait()
		require.Equal(t, 1, attempts)
		require.Empty(t, result)

		cancel()
		select {
		case err := <-result:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(100 * time.Millisecond):
			t.Error("retry wait did not return after cancellation")
			<-result // Let the worker exit even if cancellation fails to stop the timer.
			return
		}
		require.Equal(t, 1, attempts)
	})
}

func TestDoWithExponentialBackoff_PermanentErrors(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
	}{
		{"400 error", http.StatusBadRequest},
		{"404 error", http.StatusNotFound},
		{"500 error", http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var attempts int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts++
				w.WriteHeader(tt.statusCode)
			}))
			defer server.Close()

			client := &http.Client{}
			req, err := http.NewRequest(http.MethodGet, server.URL, nil)
			require.NoError(t, err)

			resp, err := DoWithExponentialBackoff(client, req, "test-provider")
			require.Error(t, err)
			require.Nil(t, resp)
			require.Contains(t, err.Error(), "unsuccessful request")
			require.Equal(t, 1, attempts)
		})
	}
}

func TestDoWithExponentialBackoff_NetworkError(t *testing.T) {
	client := &http.Client{}
	req, err := http.NewRequest(http.MethodGet, "http://localhost:1", nil)
	require.NoError(t, err)

	resp, err := DoWithExponentialBackoff(client, req, "test-provider")
	require.Error(t, err)
	require.Nil(t, resp)
}

func TestDoWithExponentialBackoff_RetryExhaustion(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	client := &http.Client{}
	req, err := http.NewRequest(http.MethodGet, server.URL, nil)
	require.NoError(t, err)

	resp, err := DoWithExponentialBackoff(client, req, "test-provider")
	require.Error(t, err)
	require.Nil(t, resp)
	require.Contains(t, err.Error(), "unsuccessful request")
	require.Greater(t, attempts, 1)
}

func TestDoWithExponentialBackoff_WithBody(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, "test-body", string(body))
		if attempts < 2 {
			w.WriteHeader(http.StatusTooManyRequests)
		} else {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("success"))
		}
	}))
	defer server.Close()

	client := &http.Client{}
	req, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader("test-body"))
	require.NoError(t, err)

	resp, err := DoWithExponentialBackoff(client, req, "test-provider")
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.GreaterOrEqual(t, attempts, 2)
	resp.Body.Close()
}

func TestHTTPClient_PostRequestOptions(t *testing.T) {
	var receivedHeader, receivedContentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHeader = r.Header.Get("x-api-key")
		receivedContentType = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"bad","errorCode":"AMOUNT_TOO_LOW"}`))
	}))
	defer srv.Close()

	client := NewHTTPClient()
	body, err := client.DoPostRequest(context.Background(), srv.URL, map[string]interface{}{"a": 1}, nil, WithHeader("x-api-key", "secret"))
	require.NoError(t, err) // non-2xx bodies are returned verbatim (Paraswap relies on this)
	require.Equal(t, "secret", receivedHeader)
	require.Equal(t, "application/json", receivedContentType)
	require.JSONEq(t, `{"message":"bad","errorCode":"AMOUNT_TOO_LOW"}`, string(body))
}

func TestHTTPClient_RecordsCompressedTraffic(t *testing.T) {
	const path = "/traffic-stats"
	payload := strings.Repeat("price ", 1000)
	gzipped, err := gzipEncode([]byte(payload))
	require.NoError(t, err)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gzipped)
	}))
	defer server.Close()

	rec := httptraffic.NewRecorder()
	body, err := NewHTTPClient(WithTrafficRecorder(rec)).DoGetRequest(context.Background(), server.URL+path, url.Values{"ids": {"bitcoin"}})
	require.NoError(t, err)
	require.Equal(t, payload, string(body))

	var stats *httptraffic.EndpointStats
	for _, e := range rec.Snapshot().Endpoints {
		if e.Path == path {
			stats = &e
		}
	}
	require.NotNil(t, stats)
	require.Equal(t, uint64(1), stats.Requests)
	require.Equal(t, uint64(len(payload)), stats.DecodedBodyBytes)
	require.Less(t, stats.ResponseBytes, uint64(len(payload)), "the compressed size has to be counted")
	require.Greater(t, stats.ResponseBytes, uint64(len(gzipped)))
}

func TestHTTPClient_WithTransportWrapper(t *testing.T) {
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Values("X-Wrapper")
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	// mark returns a wrapper that adds its name to the request on the way out.
	mark := func(name string) func(http.RoundTripper) http.RoundTripper {
		return func(base http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				req = req.Clone(req.Context())
				req.Header.Add("X-Wrapper", name)
				return base.RoundTrip(req)
			})
		}
	}

	// The wrappers are given before an option that replaces the transport
	// and still end up in front of it.
	client := NewHTTPClient(
		WithTransportWrapper(mark("first")),
		WithTransportWrapper(mark("second")),
		WithDetailedTimeouts(time.Second, time.Second, time.Second, time.Second),
	)

	body, err := client.DoGetRequest(context.Background(), server.URL, nil)
	require.NoError(t, err)
	require.Equal(t, "ok", string(body))

	// The last wrapper sees the request first
	require.Equal(t, []string{"second", "first"}, seen)
}

// A wrapper always gets a transport to send with, also when no option set one.
func TestHTTPClient_WithTransportWrapper_BaseIsNeverNil(t *testing.T) {
	var base http.RoundTripper
	NewHTTPClient(WithTransportWrapper(func(rt http.RoundTripper) http.RoundTripper {
		base = rt
		return rt
	}))

	require.NotNil(t, base)
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// Wrappers sit in front of the traffic recording, so every request a wrapper
// sends is recorded, not only the one the client asked for.
func TestHTTPClient_WithTransportWrapper_RecordsTraffic(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	// A wrapper that sends every request twice, the way one that retries would
	twice := func(base http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := base.RoundTrip(req.Clone(req.Context()))
			if err != nil {
				return nil, err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return base.RoundTrip(req)
		})
	}

	rec := httptraffic.NewRecorder()
	client := NewHTTPClient(WithTrafficRecorder(rec), WithTransportWrapper(twice))

	_, err := client.DoGetRequest(context.Background(), server.URL+"/resource", nil)
	require.NoError(t, err)

	var requests uint64
	for _, e := range rec.Snapshot().Endpoints {
		if e.Path == "/resource" {
			requests = e.Requests
		}
	}
	require.Equal(t, uint64(2), requests)
}
