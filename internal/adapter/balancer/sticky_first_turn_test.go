package balancer

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// first_user_message keys affinity on the conversation, not on the prompt
// template. Agents send an identical (multi-KB) system prompt on every
// conversation, so a prefix-keyed cascade pins the whole agent to one node;
// the first user turn is unique per conversation and resent verbatim on every
// later turn, which is exactly the affinity unit KV reuse wants.

func firstTurnConfig(sources ...string) config.StickySessionConfig {
	cfg := defaultStickyConfig()
	cfg.KeySources = sources
	cfg.KeyScanBytes = 65536
	return cfg
}

// agentBody builds an OpenAI chat body with a large shared system prompt, so a
// 512-byte prefix hash sees only system-prompt bytes.
func agentBody(t *testing.T, systemPrompt string, turns ...map[string]string) []byte {
	t.Helper()

	messages := []map[string]string{{"role": "system", "content": systemPrompt}}
	messages = append(messages, turns...)
	body, err := json.Marshal(map[string]any{"model": "qwen4exp", "messages": messages})
	require.NoError(t, err)
	return body
}

func TestStickyKey_FirstTurnSeparatesConversationsThatShareASystemPrompt(t *testing.T) {
	t.Parallel()

	// ~4 KiB of identical system prompt: the shape every agent client sends.
	shared := strings.Repeat("You are a coding agent. ", 150)
	require.Greater(t, len(shared), 512, "fixture must exceed prefix_hash_bytes so the prefix collides")

	conversationA := agentBody(t, shared, map[string]string{"role": "user", "content": "fix the flaky test in billing.py"})
	conversationB := agentBody(t, shared, map[string]string{"role": "user", "content": "explain the migration lock in schema.sql"})
	req, _ := http.NewRequest(http.MethodPost, "/", nil)

	prefixCfg := firstTurnConfig("prefix_hash")
	keyA, _ := ComputeStickyKey(req, "qwen4exp", prefixCfg, conversationA, false)
	keyB, _ := ComputeStickyKey(req, "qwen4exp", prefixCfg, conversationB, false)
	assert.Equal(t, keyA, keyB, "prefix_hash keys the shared system prompt (the flocking this source replaces)")

	turnCfg := firstTurnConfig("first_user_message", "prefix_hash")
	keyA2, sourceA := ComputeStickyKey(req, "qwen4exp", turnCfg, conversationA, false)
	keyB2, sourceB := ComputeStickyKey(req, "qwen4exp", turnCfg, conversationB, false)
	assert.Equal(t, "first_user_message", sourceA)
	assert.Equal(t, "first_user_message", sourceB)
	assert.NotEqual(t, keyA2, keyB2, "two conversations must not share an affinity key")
	assert.True(t, strings.HasPrefix(keyA2, "turn:qwen4exp:"), "key must stay model-scoped, got %s", keyA2)
}

func TestStickyKey_FirstTurnIsStableAcrossLaterTurns(t *testing.T) {
	t.Parallel()

	shared := strings.Repeat("system prompt bytes. ", 200)
	first := map[string]string{"role": "user", "content": "first question"}
	turn1 := agentBody(t, shared, first)
	turn2 := agentBody(t, shared,
		first,
		map[string]string{"role": "assistant", "content": "an answer"},
		map[string]string{"role": "user", "content": "and now a follow-up that changes the whole tail of the body"},
	)
	require.Greater(t, len(turn2), len(turn1))

	req, _ := http.NewRequest(http.MethodPost, "/", nil)
	cfg := firstTurnConfig("first_user_message", "prefix_hash")

	key1, _ := ComputeStickyKey(req, "qwen4exp", cfg, turn1, false)
	key2, _ := ComputeStickyKey(req, "qwen4exp", cfg, turn2, false)
	assert.Equal(t, key1, key2, "a conversation must keep its pin as turns are appended")
}

func TestStickyKey_FirstTurnPinsTheConversationToOneBackend(t *testing.T) {
	t.Parallel()

	w := makeWrapper(t, firstTurnConfig("first_user_message", "prefix_hash"))
	a := makeEndpoint("a", "http://backend-a:8000")
	b := makeEndpoint("b", "http://backend-b:8000")
	endpoints := []*domain.Endpoint{a, b}
	req, _ := http.NewRequest(http.MethodPost, "/", nil)
	shared := strings.Repeat("system. ", 300)

	// 20 conversations: each first turn must land on the next node in the
	// rotation (even queue), and every later turn of that conversation must hit
	// the same node (pinning).
	byEndpoint := map[string]int{}
	for i := range 20 {
		first := map[string]string{"role": "user", "content": fmt.Sprintf("conversation %d opens here", i)}
		body := agentBody(t, shared, first)

		key, source := ComputeStickyKey(req, "qwen4exp", w.cfg, body, false)
		require.Equal(t, "first_user_message", source)
		ctx, _ := injectKey(t.Context(), key, source)
		chosen, err := w.Select(ctx, endpoints)
		require.NoError(t, err)
		byEndpoint[chosen.Name]++

		for turn := range 5 {
			grown := agentBody(t, shared, first,
				map[string]string{"role": "assistant", "content": fmt.Sprintf("answer %d", turn)},
				map[string]string{"role": "user", "content": fmt.Sprintf("follow-up %d", turn)},
			)
			grownKey, grownSource := ComputeStickyKey(req, "qwen4exp", w.cfg, grown, false)
			require.Equal(t, source, grownSource)
			grownCtx, grownOutcome := injectKey(t.Context(), grownKey, grownSource)
			again, err := w.Select(grownCtx, endpoints)
			require.NoError(t, err)
			assert.Equal(t, chosen.URLString, again.URLString, "turn %d of conversation %d left its pin", turn, i)
			assert.Equal(t, "hit", grownOutcome.Result)
		}
	}

	assert.Equal(t, 10, byEndpoint["a"], "new conversations must spread evenly across the twins")
	assert.Equal(t, 10, byEndpoint["b"], "new conversations must spread evenly across the twins")
}

func TestStickyKey_FirstTurnFallsBackToPrefixHashWithoutAUserTurn(t *testing.T) {
	t.Parallel()

	// A system-only body (e.g. a probe) has no conversation to key on.
	body := agentBody(t, "only a system prompt here")
	req, _ := http.NewRequest(http.MethodPost, "/", nil)

	key, source := ComputeStickyKey(req, "qwen4exp", firstTurnConfig("first_user_message", "prefix_hash"), body, false)
	assert.Equal(t, "prefix_hash", source)
	assert.NotEmpty(t, key)
}

func TestStickyKey_FirstTurnHandlesCompletionsPrompt(t *testing.T) {
	t.Parallel()

	cfg := firstTurnConfig("first_user_message")
	req, _ := http.NewRequest(http.MethodPost, "/", nil)

	key1, source := ComputeStickyKey(req, "qwen4exp", cfg, []byte(`{"model":"qwen4exp","prompt":"once upon a time"}`), false)
	assert.Equal(t, "first_user_message", source)
	key2, _ := ComputeStickyKey(req, "qwen4exp", cfg, []byte(`{"model":"qwen4exp","prompt":"once upon a time"}`), false)
	key3, _ := ComputeStickyKey(req, "qwen4exp", cfg, []byte(`{"model":"qwen4exp","prompt":"a different story"}`), false)
	assert.Equal(t, key1, key2)
	assert.NotEqual(t, key1, key3)
}

func TestStickyKey_FirstTurnHandlesMultimodalContent(t *testing.T) {
	t.Parallel()

	cfg := firstTurnConfig("first_user_message")
	req, _ := http.NewRequest(http.MethodPost, "/", nil)

	body := []byte(`{"model":"qwen4exp","messages":[{"role":"system","content":"sys"},{"role":"user","content":[{"type":"text","text":"what is in this image"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`)
	key, source := ComputeStickyKey(req, "qwen4exp", cfg, body, false)
	assert.Equal(t, "first_user_message", source)

	// The same conversation with a different image must move to a new pin, and
	// the key must be stable for an identical body.
	other := strings.Replace(string(body), "AAAA", "BBBB", 1)
	keyOther, _ := ComputeStickyKey(req, "qwen4exp", cfg, []byte(other), false)
	keySame, _ := ComputeStickyKey(req, "qwen4exp", cfg, body, false)
	assert.Equal(t, key, keySame)
	assert.NotEqual(t, key, keyOther)
}

func TestStickyKey_FirstTurnSkippedWhenBodyNotBuffered(t *testing.T) {
	t.Parallel()

	// No body at all (streaming path that never buffered): the source must
	// contribute nothing rather than fabricate a key, so the cascade continues.
	cfg := firstTurnConfig("first_user_message", "auth_header")
	req, _ := http.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("Authorization", "Bearer key-1")

	key, source := ComputeStickyKey(req, "qwen4exp", cfg, nil, false)
	assert.Equal(t, "auth_header", source)
	assert.Contains(t, key, "auth:")
}

func TestStickyKey_FirstTurnFoldsSystemPromptIntoKey(t *testing.T) {
	t.Parallel()

	cfg := firstTurnConfig("first_user_message")
	req, _ := http.NewRequest(http.MethodPost, "/", nil)

	// Two agents share a fixed opener ("continue" — the fixed-job / wa-bot
	// class). Turn-alone hashing collides and re-flocks every such
	// conversation onto one node; the system-prompt fingerprint separates
	// them.
	a := agentBody(t, "You are agent A. "+strings.Repeat("a", 100),
		map[string]string{"role": "user", "content": "continue"})
	b := agentBody(t, "You are agent B. "+strings.Repeat("b", 100),
		map[string]string{"role": "user", "content": "continue"})

	keyA, _ := ComputeStickyKey(req, "qwen4exp", cfg, a, false)
	keyB, _ := ComputeStickyKey(req, "qwen4exp", cfg, b, false)
	assert.NotEqual(t, keyA, keyB, "the same opener on two different agents must not share a pin")

	// Byte-identical agent+opener stays ONE pin: from the gateway's view the
	// requests are indistinguishable, and no key can separate them (documented
	// residue, strictly better than the prefix_hash design).
	a2 := agentBody(t, "You are agent A. "+strings.Repeat("a", 100),
		map[string]string{"role": "user", "content": "continue"})
	keyA2, _ := ComputeStickyKey(req, "qwen4exp", cfg, a2, false)
	assert.Equal(t, keyA, keyA2)
}

// The scan-budget trap. key_scan_bytes bounds how far the handler reads before
// the first turn; a body cut short inside a multi-KB system prompt yields no
// first turn at all. Falling through the cascade in that state lands on
// auth_header, which hashes the SHARED Authorization value: every conversation
// of one credential - an entire fleet of agents behind one API key - pins to
// one node, silently and far coarser than the prefix_hash flock this source
// replaced. The cascade must stop at no_key (bypass: plain balancer routing,
// visible in the sticky_source=no_key counter) instead.
func TestStickyKey_TruncatedBodyStopsAtNoKeyNeverSharedCredential(t *testing.T) {
	t.Parallel()

	newReq := func() *http.Request {
		r, err := http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		require.NoError(t, err)
		r.Header.Set("Authorization", "Bearer shared-client-key")
		return r
	}
	cfg := firstTurnConfig("session_header", "first_user_message", "prefix_hash", "auth_header")

	// A snapshot cut inside the system prompt: `messages` no longer parses, so
	// both body-scanning sources decline - exactly what the handler sees when the
	// first user turn starts beyond the budget.
	truncated := []byte(`{"model":"qwen4exp","messages":[{"role":"system","content":"` + strings.Repeat("p", 4096))

	key, source := ComputeStickyKey(newReq(), "qwen4exp", cfg, truncated, true)
	assert.Empty(t, key, "a truncated snapshot must not produce a pin")
	assert.Empty(t, source)

	// Same client, complete body: the normal path is untouched.
	complete := agentBody(t, strings.Repeat("p", 4096), map[string]string{"role": "user", "content": "first unique turn"})
	keyFull, sourceFull := ComputeStickyKey(newReq(), "qwen4exp", cfg, complete, false)
	assert.NotEmpty(t, keyFull)
	assert.Equal(t, "first_user_message", sourceFull)

	// And the shared-credential source still works on its own (an operator who
	// opts into it by name gets it): only the truncated-body fall-through is cut.
	keyAuth, sourceAuth := ComputeStickyKey(newReq(), "qwen4exp", firstTurnConfig("auth_header"), truncated, true)
	assert.NotEmpty(t, keyAuth)
	assert.Equal(t, "auth_header", sourceAuth)
}

// Anthropic-format requests keep the system prompt at the TOP LEVEL, and the
// sticky key is computed from the raw body before the translator folds it into
// messages. Without the fold, the fingerprint is the opener alone: "hi" from
// solarbot and "hi" from wa-router become one pin on one node.
func TestStickyKey_AnthropicTopLevelSystemFoldsIntoTheFingerprint(t *testing.T) {
	t.Parallel()

	anthropicBody := func(t *testing.T, system any, opener string) []byte {
		t.Helper()
		b, err := json.Marshal(map[string]any{
			"model":      "claude-ish",
			"max_tokens": 64,
			"system":     system,
			"messages": []map[string]any{{
				"role":    "user",
				"content": []map[string]any{{"type": "text", "text": opener}},
			}},
		})
		require.NoError(t, err)
		return b
	}

	req, err := http.NewRequest(http.MethodPost, "/v1/messages", nil)
	require.NoError(t, err)
	cfg := firstTurnConfig("first_user_message")

	// The fingerprint folds at most sysFingerprintBytes of the system prompt, so
	// the distinguishing text goes FIRST (agents name themselves up front, and a
	// shared prefix beyond the window is a documented collision, not this defect).
	shared := strings.Repeat("You are a careful assistant. ", 120)
	require.Greater(t, len(shared), 2048, "fixture: padding past the fingerprint window")
	stringSystem := anthropicBody(t, "You are solarbot. "+shared, "hi")
	blocksSystem := anthropicBody(t, []map[string]string{{"type": "text", "text": "You are wa-router. " + shared}}, "hi")

	keyA, sourceA := ComputeStickyKey(req, "m", cfg, stringSystem, false)
	require.Equal(t, "first_user_message", sourceA)
	keyB, _ := ComputeStickyKey(req, "m", cfg, blocksSystem, false)
	assert.NotEqual(t, keyA, keyB, "same opener under different system prompts must not share a pin")

	keyA2, _ := ComputeStickyKey(req, "m", cfg, stringSystem, false)
	assert.Equal(t, keyA, keyA2, "the fold must be deterministic across turns")

	// The two Anthropic system shapes must agree with each other: a plain
	// string and the equivalent single text block are the same prompt.
	sameAsBlocks := anthropicBody(t, "You are wa-router. "+shared, "hi")
	keyC, _ := ComputeStickyKey(req, "m", cfg, sameAsBlocks, false)
	assert.Equal(t, keyB, keyC, "string and [{type:text}] system forms are one prompt")
}

// "developer" is OpenAI's newer name for the system role. Keying on it put every
// conversation of one agent on one node.
func TestStickyKey_DeveloperRoleIsASystemPrompt(t *testing.T) {
	t.Parallel()
	key := func(user string) string {
		k, _ := stickyKeyFromFirstTurn([]byte(`{"messages":[{"role":"developer","content":"SYS"},{"role":"user","content":"`+user+`"}]}`), "m")
		return k
	}
	assert.NotEqual(t, key("one"), key("two"))
	assert.Equal(t, key("one"), key("one"))
}
