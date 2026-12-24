package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// signalWriter reports the first body write, so a test can hang up mid-stream.
type signalWriter struct {
	*httptest.ResponseRecorder
	onWrite func()
}

func (w *signalWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	w.onWrite()
	return n, err
}

func TestAllProxies_StreamedUsageReachesModelStats(t *testing.T) {
	const body = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":4},\"timings\":{\"predicted_n\":4,\"predicted_per_second\":50}}\n\n" +
		"data: [DONE]\n\n"

	for _, suite := range []ProxyTestSuite{SherpaTestSuite{}, OllaTestSuite{}} {
		t.Run(suite.Name(), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(constants.HeaderContentType, "text/event-stream")
				// Split mid-event: a read boundary is not an event boundary.
				for _, part := range []string{body[:60], body[60:130], body[130:]} {
					_, _ = w.Write([]byte(part))
					w.(http.Flusher).Flush()
					time.Sleep(5 * time.Millisecond)
				}
			}))
			defer upstream.Close()

			endpoint := createTestEndpoint("test", upstream.URL, domain.StatusHealthy)
			proxy, selector, collector := createTestProxyComponents(suite, []*domain.Endpoint{endpoint})
			selector.endpoint = endpoint
			req, stats, rlog := createTestRequestWithBody("POST", "/v1/chat/completions", `{"model":"m"}`)
			stats.Model = "m"

			w, err := executeProxyRequest(proxy, req, stats, rlog)
			require.NoError(t, err)
			require.Equal(t, body, w.Body.String(), "relayed bytes changed")

			ms := collector.GetModelStats()["m"]
			require.EqualValues(t, 1, ms.SuccessfulRequests)
			require.EqualValues(t, 1, ms.TokenRequests)
			require.EqualValues(t, 11, ms.InputTokens)
			require.EqualValues(t, 4, ms.OutputTokens)
			require.EqualValues(t, 1, ms.TTFTRequests)
			require.InDelta(t, 50, ms.TokensPerSecond, 0.1)
		})
	}
}

func TestAllProxies_ClientAbortIsNeitherSuccessNorFailure(t *testing.T) {
	for _, suite := range []ProxyTestSuite{SherpaTestSuite{}, OllaTestSuite{}} {
		for _, midStream := range []bool{false, true} {
			name := suite.Name() + "/before first byte"
			if midStream {
				name = suite.Name() + "/mid stream"
			}
			t.Run(name, func(t *testing.T) {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					// The server only notices a hang-up once the body is read.
					_, _ = io.Copy(io.Discard, r.Body)
					if midStream {
						w.Header().Set(constants.HeaderContentType, "text/event-stream")
						_, _ = w.Write([]byte("data: {}\n\n"))
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
				}))
				defer upstream.Close()

				endpoint := createTestEndpoint("test", upstream.URL, domain.StatusHealthy)
				proxy, selector, collector := createTestProxyComponents(suite, []*domain.Endpoint{endpoint})
				selector.endpoint = endpoint
				req, stats, rlog := createTestRequestWithBody("POST", "/v1/chat/completions", `{"model":"m"}`)
				stats.Model = "m"

				ctx, cancel := context.WithCancel(req.Context())
				defer cancel()
				if !midStream {
					time.AfterFunc(50*time.Millisecond, cancel)
				}
				w := &signalWriter{ResponseRecorder: httptest.NewRecorder(), onWrite: cancel}
				_ = proxy.ProxyRequest(ctx, w, req.WithContext(ctx), stats, rlog)

				ms := collector.GetModelStats()["m"]
				require.EqualValues(t, 1, ms.AbortedRequests)
				require.Zero(t, ms.TotalRequests)
			})
		}
	}
}
