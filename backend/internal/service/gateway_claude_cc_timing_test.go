//go:build unit

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestClaudeCCDiagnostic(t *testing.T) {
	const traceID = "synthetic-private-trace"
	const frames = `event: ping
data: {"type":"ping"}

data: {"type":"unpaired"}

event: malformed
data: invalid

event: message_start
data: {"type":"message_start","message":{"role":"assistant","content":[],"usage":{"input_tokens":3}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"private-reply"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}

event: message_stop
data: {"type":"message_stop"}

`
	var logs bytes.Buffer
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	run := func(flag, model string) string {
		t.Helper()
		logs.Reset()
		t.Setenv("CHEAPBUDDY_CLAUDE_SSE_TIMING", flag)
		body := []byte(`{"model":"` + model + `","stream":true,"messages":[{"role":"user","content":"private-prompt"}]}`)
		upstream := chatMetaStreamUpstream()
		upstream.resp.Body = io.NopCloser(strings.NewReader(frames))
		gateway := &GatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
		account := &Account{ID: 9, Type: AccountTypeAPIKey, Platform: PlatformAnthropic, Credentials: map[string]any{"api_key": "private-placeholder"}}
		c := chatMetaContext(body)
		c.Request.Header.Set("X-Request-ID", traceID)
		res, err := gateway.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
		require.NoError(t, err)
		require.NotNil(t, res.FirstTokenMs)
		require.Equal(t, 3, res.Usage.InputTokens)
		require.Equal(t, 7, res.Usage.OutputTokens)
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "claude_cc_timing") {
				return line
			}
		}
		return ""
	}
	require.Empty(t, run("", "claude-sonnet-5"))
	require.Empty(t, run("1", "claude-sonnet-4-5"))
	line := run("1", "claude-sonnet-5")
	require.NotEmpty(t, line, "missing opt-in timing event")
	require.NotContains(t, line, "private")
	require.NotContains(t, line, "invalid")
	var record map[string]any
	require.NoError(t, json.Unmarshal([]byte(line), &record))
	digest := sha256.Sum256([]byte(traceID))
	require.Equal(t, hex.EncodeToString(digest[:12]), record["trace_hash"])
	for _, key := range []string{"ping_count", "unpaired_data", "bad_json"} {
		require.EqualValues(t, 1, record[key])
	}
	prev := float64(0)
	for _, key := range []string{"do_start_ms", "body_ready_ms", "first_line_ms", "first_ping_ms", "first_non_ping_ms", "first_text_delta_ms", "first_text_flush_ms", "end_ms"} {
		v, ok := record[key].(float64)
		require.True(t, ok, "missing or non-numeric timing field %s", key)
		require.GreaterOrEqual(t, v, prev, key)
		prev = v
	}
	require.EqualValues(t, -1, record["first_byte_ms"])
}

func TestClaudeCCDiagnosticTransportMilestones(t *testing.T) {
	t.Setenv("CHEAPBUDDY_CLAUDE_SSE_TIMING", "1")
	start := time.Now()
	require.Nil(t, newClaudeCCTiming(nil, "claude-sonnet-5", false, start))
	timing := newClaudeCCTiming(nil, "claude-sonnet-5", true, start)
	require.NotNil(t, timing)
	r := httptest.NewRequest("POST", "/v1/messages", nil)
	trace := httptrace.ContextClientTrace(timing.request(r).Context())
	require.NotNil(t, trace)
	require.Nil(t, httptrace.ContextClientTrace(r.Context()))

	trace.DNSStart(httptrace.DNSStartInfo{})
	trace.DNSDone(httptrace.DNSDoneInfo{})
	trace.ConnectStart("tcp", "")
	trace.ConnectDone("tcp", "", io.EOF)
	trace.TLSHandshakeStart()
	trace.TLSHandshakeDone(tls.ConnectionState{}, io.EOF)
	trace.WroteRequest(httptrace.WroteRequestInfo{Err: io.EOF})
	require.Zero(t, timing.tcpDone.Load())
	require.Zero(t, timing.tlsDone.Load())
	require.Zero(t, timing.sent.Load())

	trace.ConnectDone("tcp", "", nil)
	trace.TLSHandshakeDone(tls.ConnectionState{}, nil)
	trace.GotConn(httptrace.GotConnInfo{Reused: true})
	trace.WroteRequest(httptrace.WroteRequestInfo{})
	trace.GotFirstResponseByte()
	for _, mark := range []int64{
		timing.dnsStart.Load(), timing.dnsDone.Load(), timing.tcpStart.Load(), timing.tcpDone.Load(),
		timing.tlsStart.Load(), timing.tlsDone.Load(), timing.gotConn.Load(), timing.sent.Load(), timing.firstByte.Load(),
	} {
		require.Positive(t, mark)
	}

	retry := httptrace.ContextClientTrace(timing.request(r).Context())
	retry.GotConn(httptrace.GotConnInfo{Reused: false})
	require.Equal(t, 2, timing.attempts)
	require.EqualValues(t, 2, timing.connCount.Load())
	require.True(t, timing.reused.Load(), "preserve the first connection's reuse status")
}
