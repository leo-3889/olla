package core

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// tapTailSize is how much of the end of a response is kept. Engines report
// usage in their last one or two events, well under this.
const tapTailSize = 16 * 1024

// ResponseTap observes a response body as an engine relays it: when the first
// data arrived, and the last bytes, where backends report token usage. It
// never alters or delays what the reader gets.
type ResponseTap struct {
	io.ReadCloser

	firstData time.Time
	tail      []byte

	// Sherpa reads from a goroutine it can abandon on cancellation.
	mu sync.Mutex

	keepTail bool
	stream   bool
}

// TapResponse wraps resp.Body and returns the tap.
func TapResponse(resp *http.Response) *ResponseTap {
	contentType := strings.ToLower(resp.Header.Get(constants.HeaderContentType))
	stream := strings.Contains(contentType, "event-stream") || strings.Contains(contentType, "ndjson")
	encoding := resp.Header.Get(constants.HeaderContentEncoding)

	tap := &ResponseTap{
		ReadCloser: resp.Body,
		stream:     stream,
		// A compressed tail cannot be read without the whole body.
		keepTail: (stream || strings.Contains(contentType, "json")) && (encoding == "" || strings.EqualFold(encoding, "identity")),
	}
	resp.Body = tap
	return tap
}

func (t *ResponseTap) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if n > 0 {
		t.observe(p[:n])
	}
	return n, err
}

// hasEventData reports whether p holds more than SSE comments (lines starting
// with a colon), which backends send as keepalives before the answer.
func hasEventData(p []byte) bool {
	for line := range bytes.Lines(p) {
		if line = bytes.TrimSpace(line); len(line) > 0 && line[0] != ':' {
			return true
		}
	}
	return false
}

func (t *ResponseTap) observe(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.stream && t.firstData.IsZero() && hasEventData(p) {
		t.firstData = time.Now()
	}
	if !t.keepTail {
		return
	}
	if len(p) >= tapTailSize {
		t.tail = append(t.tail[:0], p[len(p)-tapTailSize:]...)
		return
	}
	// Let the slice grow to twice the size before sliding it back, so a stream
	// of small chunks does not move the whole tail on every read.
	if len(t.tail)+len(p) > 2*tapTailSize {
		keep := tapTailSize - len(p)
		t.tail = t.tail[:copy(t.tail, t.tail[len(t.tail)-keep:])]
	}
	t.tail = append(t.tail, p...)
}

// Usage reports what a completed response said about itself. started is when
// the request arrived. fallback, which may be nil, supplies token counts for
// formats that only the provider profile knows how to read.
func (t *ResponseTap) Usage(started time.Time, fallback *domain.ProviderMetrics) ports.ModelUsage {
	t.mu.Lock()
	defer t.mu.Unlock()

	usage := parseUsage(t.tail)
	if !usage.HasTokens && fallback != nil && (fallback.InputTokens > 0 || fallback.OutputTokens > 0) {
		usage.HasTokens = true
		usage.InputTokens = int64(fallback.InputTokens)
		usage.OutputTokens = int64(fallback.OutputTokens)
		usage.GenerationMs = float64(fallback.GenerationMs)
	}

	if !t.firstData.IsZero() {
		usage.TTFTMs = max(t.firstData.Sub(started).Milliseconds(), 1)
		// Only when the engine gave no timing of its own. One token has no
		// measurable generation time.
		if usage.GenerationMs == 0 && usage.OutputTokens > 1 {
			usage.GenerationMs = float64(time.Since(t.firstData).Microseconds()) / 1000
		}
	}
	return usage
}

// parseUsage reads the last "usage" object (OpenAI, Anthropic) and the last
// "timings" object (llama.cpp, radiance) in tail. Radiance always sends
// timings, but usage only to streaming clients that ask for it.
func parseUsage(tail []byte) ports.ModelUsage {
	var u ports.ModelUsage

	lastObject(tail, "usage", func(o gjson.Result) bool {
		switch {
		case o.Get("prompt_tokens").Exists():
			u.InputTokens = o.Get("prompt_tokens").Int()
			u.OutputTokens = o.Get("completion_tokens").Int()
			u.CachedTokens = o.Get("prompt_tokens_details.cached_tokens").Int()
		case o.Get("input_tokens").Exists() && o.Get("output_tokens").Exists():
			u.InputTokens = o.Get("input_tokens").Int()
			u.OutputTokens = o.Get("output_tokens").Int()
			if cached := o.Get("input_tokens_details.cached_tokens"); cached.Exists() {
				u.CachedTokens = cached.Int() // OpenAI Responses: already in the input
			} else {
				// Anthropic counts cached input separately.
				u.CachedTokens = o.Get("cache_read_input_tokens").Int()
				u.InputTokens += u.CachedTokens + o.Get("cache_creation_input_tokens").Int()
			}
		default:
			return false
		}
		u.HasTokens = true
		return true
	})

	lastObject(tail, "timings", func(o gjson.Result) bool {
		predicted := o.Get("predicted_n")
		if !predicted.Exists() {
			return false
		}
		if !u.HasTokens {
			u.HasTokens = true
			u.OutputTokens = predicted.Int()
			u.CachedTokens = o.Get("cache_n").Int()
			u.InputTokens = o.Get("prompt_n").Int() + u.CachedTokens
		}
		if perSecond := o.Get("predicted_per_second").Float(); perSecond > 0 {
			u.GenerationMs = float64(u.OutputTokens) * 1000 / perSecond
		}
		return true
	})
	return u
}

// lastObject calls accept with each complete `"key": {...}` in data, last
// first, until one is accepted. Searching for the quoted key keeps generated
// text out: inside a JSON string the closing quote would be escaped.
func lastObject(data []byte, key string, accept func(gjson.Result) bool) {
	quoted := []byte(`"` + key + `"`)
	for end := len(data); ; {
		i := bytes.LastIndex(data[:end], quoted)
		if i < 0 {
			return
		}
		value := bytes.TrimLeft(data[i+len(quoted):], " \t\r\n")
		if len(value) > 0 && value[0] == ':' {
			value = bytes.TrimLeft(value[1:], " \t\r\n")
			// A decoder stops at the end of the object; gjson would take the
			// rest of the stream as part of it.
			var raw json.RawMessage
			if len(value) > 0 && value[0] == '{' &&
				json.NewDecoder(bytes.NewReader(value)).Decode(&raw) == nil && accept(gjson.ParseBytes(raw)) {
				return
			}
		}
		end = i
	}
}

// RecordModelCompletion records per-model detail for a relayed response, after
// RecordSuccess has counted the request.
func (b *BaseProxyComponents) RecordModelCompletion(modelName string, tap *ResponseTap, stats *ports.RequestStats) {
	if recorder, ok := b.StatsCollector.(ports.ModelUsageRecorder); ok && modelName != "" {
		recorder.RecordModelUsage(modelName, tap.Usage(stats.StartTime, stats.ProviderMetrics))
	}
}

// RecordModelAbort counts a request against its model as abandoned by the
// client. Backend health, proxy totals and the breaker are not touched.
func (b *BaseProxyComponents) RecordModelAbort(modelName string) {
	if recorder, ok := b.StatsCollector.(ports.ModelUsageRecorder); ok && modelName != "" {
		recorder.RecordModelAbort(modelName)
	}
}
