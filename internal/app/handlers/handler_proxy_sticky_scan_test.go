package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
)

// A conversation keeps one key as it grows. The old 64 KB scan budget dropped it for
// 806 of 1035 chat requests on the live gateway.
func TestInjectStickyKey_SurvivesLongConversations(t *testing.T) {
	app := &Application{Config: config.DefaultConfig()}
	app.Config.Proxy.StickySessions.Enabled = true

	key := func(history string) string {
		body := `{"model":"m","messages":[{"role":"system","content":"SYS"},{"role":"user","content":"start"}` + history + `]}`
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		ctx, r2, _ := app.injectStickyKey(t.Context(), r, "m")
		rest, err := io.ReadAll(r2.Body)
		require.NoError(t, err)
		require.Equal(t, body, string(rest), "the backend must still get the whole body")
		return constants.GetStickyKey(ctx)
	}

	short := key("")
	require.NotEmpty(t, short)
	assert.Equal(t, short, key(`,{"role":"assistant","content":"`+strings.Repeat("x", 700_000)+`"}`))
}
