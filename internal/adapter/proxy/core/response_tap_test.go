package core

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

func tapFor(contentType, encoding string, body io.Reader) *ResponseTap {
	resp := &http.Response{Header: http.Header{}, Body: io.NopCloser(body)}
	resp.Header.Set("Content-Type", contentType)
	if encoding != "" {
		resp.Header.Set("Content-Encoding", encoding)
	}
	return TapResponse(resp)
}

const radianceTimings = `"timings":{"cache_n":40,"prompt_n":60,"predicted_n":20,"predicted_per_second":100.0}`

func TestParseUsage(t *testing.T) {
	tests := map[string]struct {
		body string
		want ports.ModelUsage
	}{
		"openai stream": {
			`data: {"choices":[],"usage":null}` + "\n\n" +
				`data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4}}}` + "\n\ndata: [DONE]\n\n",
			ports.ModelUsage{HasTokens: true, InputTokens: 10, OutputTokens: 5, CachedTokens: 4},
		},
		"timings without usage": {
			`data: {"choices":[],` + radianceTimings + "}\n\ndata: [DONE]\n\n",
			ports.ModelUsage{HasTokens: true, InputTokens: 100, OutputTokens: 20, CachedTokens: 40, GenerationMs: 200},
		},
		"anthropic": {
			`data: {"type":"message_delta","usage":{"cache_creation_input_tokens":3,"cache_read_input_tokens":20,"input_tokens":5,"output_tokens":7}}` + "\n\n",
			ports.ModelUsage{HasTokens: true, InputTokens: 28, OutputTokens: 7, CachedTokens: 20},
		},
		"openai responses": {
			`data: {"response":{"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":30},"output_tokens":7}}}` + "\n\n",
			ports.ModelUsage{HasTokens: true, InputTokens: 50, OutputTokens: 7, CachedTokens: 30},
		},
		"usage only inside generated text": {
			`data: {"delta":{"content":"\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":9}"}}` + "\n\n",
			ports.ModelUsage{},
		},
		"pretty printed": {
			"{\n  \"usage\":\n  {\"prompt_tokens\": 10, \"completion_tokens\": 5}\n}",
			ports.ModelUsage{HasTokens: true, InputTokens: 10, OutputTokens: 5},
		},
		"truncated":  {`data: {"usage":{"prompt_tokens":10,"completion_tok`, ports.ModelUsage{}},
		"no figures": {"data: [DONE]\n\n", ports.ModelUsage{}},
		"empty":      {"", ports.ModelUsage{}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, parseUsage([]byte(tc.body)))
		})
	}
}

// Whatever the read sizes, the reader gets the exact bytes and the usage at
// the very end is still found.
func TestResponseTap_LongStreamInAnyChunking(t *testing.T) {
	body := strings.Repeat(`data: {"choices":[{"delta":{"content":"word "}}]}`+"\n\n", 3000) +
		`data: {` + radianceTimings + "}\n\ndata: [DONE]\n\n"

	readers := map[string]io.Reader{
		"one byte":    iotest.OneByteReader(strings.NewReader(body)),
		"half":        iotest.HalfReader(strings.NewReader(body)),
		"with eof":    iotest.DataErrReader(strings.NewReader(body)),
		"all at once": strings.NewReader(body),
	}
	for name, r := range readers {
		t.Run(name, func(t *testing.T) {
			tap := tapFor("text/event-stream", "", r)
			got, err := io.ReadAll(tap)
			require.NoError(t, err)
			require.Equal(t, body, string(got))
			require.LessOrEqual(t, len(tap.tail), 2*tapTailSize)

			u := tap.Usage(time.Now().Add(-time.Second), nil)
			require.EqualValues(t, 20, u.OutputTokens)
			require.InDelta(t, 200, u.GenerationMs, 0.01)
			require.Positive(t, u.TTFTMs)
		})
	}
}

func TestResponseTap_KeepaliveIsNotFirstData(t *testing.T) {
	tap := tapFor("text/event-stream", "", strings.NewReader(""))
	tap.observe([]byte(": keepalive\n\n"))
	require.True(t, tap.firstData.IsZero())
	// Both can arrive in one read.
	tap.observe([]byte(": keepalive\n\ndata: {}\n\n"))
	require.False(t, tap.firstData.IsZero())
}

func TestResponseTap_UnknownStaysUnknown(t *testing.T) {
	usage := `{"usage":{"prompt_tokens":10,"completion_tokens":5}}`

	gz := tapFor("application/json", "gzip", strings.NewReader(usage))
	_, _ = io.ReadAll(gz)
	require.Equal(t, ports.ModelUsage{}, gz.Usage(time.Now(), nil))

	// A plain JSON answer has tokens, but no first-token time or speed.
	plain := tapFor("application/json", "Identity", strings.NewReader(usage))
	_, _ = io.ReadAll(plain)
	require.Equal(t, ports.ModelUsage{HasTokens: true, InputTokens: 10, OutputTokens: 5}, plain.Usage(time.Now(), nil))

	// Formats only the provider profile understands fall back to it.
	other := tapFor("application/json", "", strings.NewReader(`{"eval_count":5}`))
	_, _ = io.ReadAll(other)
	got := other.Usage(time.Now(), &domain.ProviderMetrics{InputTokens: 3, OutputTokens: 5, GenerationMs: 50})
	require.Equal(t, ports.ModelUsage{HasTokens: true, InputTokens: 3, OutputTokens: 5, GenerationMs: 50}, got)
}
