package health

import (
	"context"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

func scheduleTestChecker(t *testing.T, client HTTPClient, endpoints ...*domain.Endpoint) *HTTPHealthChecker {
	t.Helper()
	log, cleanup, _ := logger.New(&logger.Config{Level: "error", Theme: "default"})
	t.Cleanup(cleanup)
	repo := newMockRepository()
	for _, ep := range endpoints {
		repo.endpoints[ep.URLString] = ep
	}
	return NewHTTPHealthChecker(repo, logger.NewPlainStyledLogger(log), client)
}

func scheduleTestEndpoint(host string, status domain.EndpointStatus) *domain.Endpoint {
	u, _ := url.Parse("http://" + host)
	hc, _ := url.Parse("http://" + host + "/health")
	return &domain.Endpoint{Name: host, URL: u, URLString: u.String(), HealthCheckURL: hc,
		HealthCheckURLString: hc.String(), Status: status, CheckTimeout: 5 * time.Second}
}

// hangingClient never answers for host "hung" and answers 200 for the others.
type hangingClient struct{ hung atomic.Int32 }

func (c *hangingClient) Do(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "hung" {
		c.hung.Add(1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestCheckBudget_CoversTheConfiguredTimeout(t *testing.T) {
	t.Parallel()
	assert.Greater(t, checkBudget(&domain.Endpoint{CheckTimeout: 30 * time.Second}), 30*time.Second)
	assert.Equal(t, HealthCheckMinBudget, checkBudget(&domain.Endpoint{CheckTimeout: 3 * time.Second}))
}

func TestPerformHealthChecks_HungEndpointIsNotCheckedTwice(t *testing.T) {
	t.Parallel()
	client := &hangingClient{}
	hung, ok := scheduleTestEndpoint("hung", domain.StatusHealthy), scheduleTestEndpoint("ok", domain.StatusOffline)
	checker := scheduleTestChecker(t, client, hung, ok)
	ctx, cancel := context.WithCancel(t.Context())

	first := checker.performHealthChecks(ctx)
	assert.Eventually(t, func() bool { return client.hung.Load() == 1 }, 2*time.Second, 5*time.Millisecond)

	// The next tick runs while the first check still hangs.
	checker.performHealthChecks(ctx).Wait()
	assert.Equal(t, int32(1), client.hung.Load())

	cancel()
	first.Wait()
}

func TestRecoveryCallback_BusyCountsAsUp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		from  domain.EndpointStatus
		queue float64
		want  bool
	}{
		{"queue drained", domain.StatusBusy, 0, false},
		{"back and busy", domain.StatusOffline, 9, true},
		{"back and idle", domain.StatusOffline, 0, true},
		{"finished warming", domain.StatusWarming, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ep := scheduleTestEndpoint("ok", tc.from)
			checker := scheduleTestChecker(t, &hangingClient{}, ep)
			checker.SetLoadAwareness(3, fakeLoad{tc.queue, true})
			fired := make(chan struct{}, 1)
			checker.SetRecoveryCallback(RecoveryCallbackFunc(func(context.Context, *domain.Endpoint) error {
				fired <- struct{}{}
				return nil
			}))
			checker.checkEndpoint(t.Context(), ep)
			got := false
			select {
			case <-fired:
				got = true
			case <-time.After(200 * time.Millisecond):
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
