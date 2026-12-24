package service

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"os"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
)

// Timings are offsets from the start of one forwarding operation. Zero
// internally means unobserved. Externally -1 distinguishes it from <1ms.
type claudeCCTiming struct {
	start                                                   time.Time
	hash                                                    string
	doStart, ready, line, ping, nonPing, delta, flush       int64
	pingCount, orphan, badJSON, attempts                    int
	wroteText                                               bool
	dnsStart, dnsDone, tcpStart, tcpDone, tlsStart, tlsDone atomic.Int64
	gotConn, sent, firstByte, connCount                     atomic.Int64
	reused                                                  atomic.Bool
}

func newClaudeCCTiming(c *gin.Context, model string, stream bool, start time.Time) *claudeCCTiming {
	if !stream || model != "claude-sonnet-5" || os.Getenv("CHEAPBUDDY_CLAUDE_SSE_TIMING") != "1" {
		return nil
	}
	t := &claudeCCTiming{start: start}
	if c != nil && c.Request != nil {
		if id := c.Request.Header.Get("X-Request-ID"); id != "" {
			sum := sha256.Sum256([]byte(id))
			t.hash = hex.EncodeToString(sum[:12])
		}
	}
	return t
}

func (t *claudeCCTiming) mark(dst *int64) {
	if *dst == 0 {
		*dst = time.Since(t.start).Milliseconds() + 1
	}
}

// httptrace callbacks can race with the body reader and with each other.
// Preserve the first milestone and report attempts and connections separately.
func (t *claudeCCTiming) request(r *http.Request) *http.Request {
	t.attempts++
	t.mark(&t.doStart)
	stamp := func(dst *atomic.Int64) bool { return dst.CompareAndSwap(0, time.Since(t.start).Milliseconds()+1) }
	tr := &httptrace.ClientTrace{
		DNSStart:     func(httptrace.DNSStartInfo) { stamp(&t.dnsStart) },
		DNSDone:      func(httptrace.DNSDoneInfo) { stamp(&t.dnsDone) },
		ConnectStart: func(string, string) { stamp(&t.tcpStart) },
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				stamp(&t.tcpDone)
			}
		},
		TLSHandshakeStart: func() { stamp(&t.tlsStart) },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				stamp(&t.tlsDone)
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			t.connCount.Add(1)
			if stamp(&t.gotConn) {
				t.reused.Store(info.Reused)
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				stamp(&t.sent)
			}
		},
		GotFirstResponseByte: func() { stamp(&t.firstByte) },
	}
	return r.WithContext(httptrace.WithClientTrace(r.Context(), tr))
}

func (t *claudeCCTiming) event(ev *apicompat.AnthropicStreamEvent) {
	if ev.Type == "ping" {
		t.pingCount++
		t.mark(&t.ping)
		return
	}
	t.mark(&t.nonPing)
	if ev.Type == "content_block_delta" && ev.Delta != nil && ev.Delta.Type == "text_delta" && ev.Delta.Text != "" {
		t.mark(&t.delta)
	}
}

func (t *claudeCCTiming) written(chunk apicompat.ChatCompletionsChunk) {
	if t.wroteText {
		return
	}
	for _, choice := range chunk.Choices {
		if choice.Delta.Content != nil && *choice.Delta.Content != "" {
			t.wroteText = true
			return
		}
	}
}

func (t *claudeCCTiming) finish() {
	slog.Info("claude_cc_timing", "trace_hash", t.hash, "attempts", t.attempts, "connections", t.connCount.Load(),
		"do_start_ms", t.doStart-1, "dns_start_ms", t.dnsStart.Load()-1, "dns_done_ms", t.dnsDone.Load()-1,
		"connect_start_ms", t.tcpStart.Load()-1, "connect_done_ms", t.tcpDone.Load()-1,
		"tls_start_ms", t.tlsStart.Load()-1, "tls_done_ms", t.tlsDone.Load()-1,
		"connection_ready_ms", t.gotConn.Load()-1, "reused", t.reused.Load(),
		"sent_ms", t.sent.Load()-1, "first_byte_ms", t.firstByte.Load()-1,
		"body_ready_ms", t.ready-1, "first_line_ms", t.line-1, "first_ping_ms", t.ping-1,
		"ping_count", t.pingCount, "unpaired_data", t.orphan, "bad_json", t.badJSON,
		"first_non_ping_ms", t.nonPing-1, "first_text_delta_ms", t.delta-1,
		"first_text_flush_ms", t.flush-1, "end_ms", time.Since(t.start).Milliseconds())
}
