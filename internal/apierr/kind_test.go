package apierr

import "testing"

func TestKind(t *testing.T) {
	for msg, want := range map[string]string{
		"":                                    KindNone,
		"expired: not finished in time":       KindExpired,
		"moved: dropped while moving servers": KindMoved,
		"waiting for LLM budget":              KindLLMBudget,
		"server rate limited":                 KindRateLimit,
		"misskey api 429 RATE_LIMIT_EXCEEDED POST /api/notes/timeline: x": KindRateLimit,
		"user token rejected by server (revoked?)":                        KindAuth,
		"misskey api 401 POST /api/i: (body: x)":                          KindAuth,
		"mastodon api 503 GET /api/v1/timelines/home: (body: <html>)":     KindServer,
		"mistral: http 500": KindServer,
		"misskey api 400 INVALID_PARAM POST /api/notes: bad":              KindClient,
		`Post "https://x/v1/chat/completions": context deadline exceeded`: KindTimeout,
		"dial tcp: lookup x: no such host":                                KindNetwork,
		"llm reply is not valid JSON":                                     KindLLMReply,
		"run setup: account gone":                                         KindSetup,
		"something else":                                                  KindOther,
	} {
		if got := Kind(msg); got != want {
			t.Errorf("Kind(%q) = %q, want %q", msg, got, want)
		}
	}
}

func TestRedact(t *testing.T) {
	if got := Redact("misskey api 500 POST /api/i: (body: secret reply)"); got != "misskey api 500 POST /api/i: (body omitted)" {
		t.Errorf("redact: %q", got)
	}
	if got := Redact("http 429"); got != "http 429" {
		t.Errorf("redact plain: %q", got)
	}
}
