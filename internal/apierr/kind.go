package apierr

import (
	"regexp"
	"strings"
)

// Error kinds, as the admin commands show them (Kind). They name what went
// wrong, never quote it: an error string can carry a reply excerpt.
const (
	KindNone      = ""
	KindRateLimit = "rate_limit" // 429, "rate limited"
	KindAuth      = "auth"       // 401 / 403, a token rejected
	KindServer    = "server_5xx" // the server or provider failed (5xx)
	KindClient    = "client_4xx" // a request refused (other 4xx)
	KindTimeout   = "timeout"    // deadline exceeded, client timeout
	KindNetwork   = "network"    // DNS, refused, reset, guard, TLS
	KindLLMReply  = "llm_reply"  // a reply that was not usable JSON / truncated
	KindLLMBudget = "llm_budget" // waiting for an LLM provider (a deferral)
	KindExpired   = "expired"    // cancelled after retention.max_run_hours
	KindMoved     = "moved"      // dropped by import -drop-active
	KindSetup     = "setup"      // the run could not be set up (owner, period)
	KindOther     = "other"
)

var statusRE = regexp.MustCompile(`(?:api|http) ([1-5][0-9][0-9])\b`)

// Kind classifies an error message (an error's text, or runs.error as
// stored) into one of the Kind* names. It reads only the shape of the
// message (status codes and the fixed phrases fedisum writes), so the
// result is safe to show where the message itself is not.
func Kind(msg string) string {
	m := strings.ToLower(strings.TrimSpace(msg))
	if m == "" {
		return KindNone
	}
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(m, s) {
				return true
			}
		}
		return false
	}
	switch {
	case strings.HasPrefix(m, "expired:"):
		return KindExpired
	case strings.HasPrefix(m, "moved:"):
		return KindMoved
	case has("waiting for llm budget", "over budget"):
		return KindLLMBudget
	case has("rate limited", "too many requests"):
		return KindRateLimit
	case has("token rejected", "token replaced"):
		return KindAuth
	case strings.HasPrefix(m, "run setup"):
		return KindSetup
	}
	if sm := statusRE.FindStringSubmatch(m); sm != nil {
		switch c := sm[1]; {
		case c == "429":
			return KindRateLimit
		case c == "401" || c == "403":
			return KindAuth
		case c[0] == '5':
			return KindServer
		case c[0] == '4':
			return KindClient
		}
	}
	switch {
	case has("deadline exceeded", "timeout", "timed out"):
		return KindTimeout
	case has("no json", "not valid json", "reply truncated", "not a chat completion", "no choices"):
		return KindLLMReply
	case has("connection refused", "no such host", "connection reset", "netguard", "eof", "tls:", "network is unreachable", "i/o"):
		return KindNetwork
	}
	return KindOther
}

// Redact drops the reply excerpt BodyNote put into an error message
// ("(body: …)" and everything after it), leaving the request line and the
// status: what an operator may read without seeing a server's reply text.
func Redact(msg string) string {
	if i := strings.Index(msg, "(body:"); i >= 0 {
		return strings.TrimSpace(msg[:i]) + " (body omitted)"
	}
	return msg
}
