package workbuddy

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/reverse"
)

// retryAfterCap keeps absurd upstream retry hints from parking an account.
const retryAfterCap = 2 * time.Hour
const unknownCreditResetRetry = 30 * time.Minute

type creditAccount struct {
	id     int64
	region region
	uid    string
}

func (p *Provider) checkCreditCooldown(account creditAccount) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if remaining := time.Until(p.creditCooldowns[account]); remaining > 0 {
		return &reverse.UpstreamError{
			StatusCode: http.StatusTooManyRequests,
			Code:       creditExhaustedCode,
			Message:    "WorkBuddy credits exhausted; credential is cooling down",
			RetryAfter: remaining,
			Kind:       string(reverse.FailureKindHardCredit),
		}
	}
	delete(p.creditCooldowns, account)
	return nil
}

func (p *Provider) recordCreditFailure(account creditAccount, err error, header http.Header) error {
	var failure *reverse.UpstreamError
	if !errors.As(err, &failure) || failure.Kind != string(reverse.FailureKindHardCredit) {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	until := p.creditCooldowns[account]
	if !until.After(now) {
		wait := failure.RetryAfter
		if wait <= 0 {
			wait = parseRetryAfter(header, now)
		}
		if wait <= 0 {
			wait = unknownCreditResetRetry
		}
		until = now.Add(wait)
		if p.creditCooldowns == nil {
			p.creditCooldowns = make(map[creditAccount]time.Time)
		}
		p.creditCooldowns[account] = until
	}

	// The gateway treats 402 as a persistent billing error. A WorkBuddy
	// credential becomes eligible again once its credits reset.
	result := *failure
	result.StatusCode = http.StatusTooManyRequests
	result.RetryAfter = until.Sub(now)
	return &result
}

// upstreamError converts an upstream failure into *reverse.UpstreamError.
//
// redactSecrets removes credential material from errors and logs. Longer
// values take precedence when two credential values overlap.
func redactSecrets(message string, secrets ...string) string {
	tokens := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		if token := strings.TrimSpace(secret); token != "" {
			tokens = append(tokens, token)
		}
	}
	slices.SortFunc(tokens, func(a, b string) int { return len(b) - len(a) })
	replacements := make([]string, 0, 2*len(tokens))
	for _, token := range tokens {
		replacements = append(replacements, token, "[redacted]")
	}
	return strings.NewReplacer(replacements...).Replace(message)
}

// credentialSecrets returns the token material that must never be echoed in an
// upstream error.
func credentialSecrets(cred credential) []string {
	values := []string{cred.accessToken, cred.refreshToken, cred.deviceToken, cred.machineSalt}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			out = append(out, value)
		}
	}
	return out
}

// The body is preserved as the message (with the business code and requestId
// surfaced explicitly) because the reference protocol encodes most failures as
// HTTP status + business code + natural language; rewriting them into a
// generic sentence destroys the only evidence users can forward upstream.
func upstreamError(status int, body string, header http.Header, secrets ...string) *reverse.UpstreamError {
	out := reverse.NewUpstreamError(status, "", "")
	raw := strings.TrimSpace(body)
	defer func() {
		classifyResponse(out, status, raw)
		out.Message = truncate(redactSecrets(out.Message, secrets...), 512)
		out.Code = truncate(redactSecrets(out.Code, secrets...), 80)
	}()
	if raw == "" {
		out.Message = "empty upstream response"
		out.RetryAfter = parseRetryAfter(header, time.Now())
		return out
	}

	var payload map[string]any
	if errUnmarshal := json.Unmarshal([]byte(raw), &payload); errUnmarshal != nil {
		out.Message = raw
		out.RetryAfter = parseRetryAfter(header, time.Now())
		return out
	}

	code := firstNonEmpty(
		stringField(payload, "code"),
		stringField(payload, "errCode"),
		stringField(payload, "error_code"),
	)
	message := firstNonEmpty(
		stringField(payload, "msg"),
		stringField(payload, "message"),
	)
	requestID := firstNonEmpty(stringField(payload, "requestId"), stringField(payload, "request_id"))

	if nested := nestedObject(payload, "error"); nested != nil {
		code = firstNonEmpty(code, stringField(nested, "code"), stringField(nested, "type"))
		message = firstNonEmpty(message, stringField(nested, "message"))
	}
	if message == "" {
		message = "WorkBuddy upstream request failed"
	}
	// 11128 carries localized display text that explains what the user must do;
	// append it without replacing the upstream msg.
	if tips := localizedHint(payload); tips != "" && !strings.Contains(message, tips) {
		message += " — " + tips
	}
	if requestID != "" {
		message += " (requestId=" + requestID + ")"
	}
	out.Code = code
	out.Message = message
	out.RetryAfter = parseRetryAfter(header, time.Now())
	return out
}

func classifyResponse(out *reverse.UpstreamError, status int, raw string) {
	classified := Classify(status, raw)
	out.Kind = string(classified.Kind)
	switch classified.Kind {
	case reverse.FailureKindChannelRejected, reverse.FailureKindContentBlocked, reverse.FailureKindBadParams,
		reverse.FailureKindPromptTooLong, reverse.FailureKindImageInvalid:
		out.StatusCode = http.StatusBadRequest
	case reverse.FailureKindSessionDead:
		out.StatusCode = http.StatusUnauthorized
	case reverse.FailureKindHardCredit:
		out.StatusCode = http.StatusPaymentRequired
	case reverse.FailureKindSoftRate:
		out.StatusCode = http.StatusTooManyRequests
	}
	now := time.Now()
	if reset := ParseRateReset(upstreamMessageText(raw)); reset.After(now) {
		if classified.Kind == reverse.FailureKindHardCredit {
			out.RetryAfter = reset.Sub(now)
		} else if out.RetryAfter == 0 {
			out.RetryAfter = clampRetryAfter(reset.Sub(now))
		}
	}
}

func creditStreamError(payload string, secrets ...string) *reverse.UpstreamError {
	if !strings.Contains(payload, creditExhaustedCode) || !hasBusinessCode(payload, creditExhaustedCode) {
		return nil
	}
	failure := upstreamError(http.StatusTooManyRequests, payload, nil, secrets...)
	if failure.Kind != string(reverse.FailureKindHardCredit) {
		return nil
	}
	return failure
}

// localizedHint reads the CN/EN display text the 11128 channel-rejection body
// embeds under displayTips/displayMsg.
func localizedHint(payload map[string]any) string {
	for _, key := range []string{"displayTips", "displayMsg"} {
		nested := nestedObject(payload, key)
		if nested == nil {
			continue
		}
		for _, lang := range []string{"zh", "en", "zh-hant"} {
			if text := stringField(nested, lang); text != "" {
				return text
			}
		}
	}
	return ""
}

// parseRetryAfter reads the upstream's wait hints. HTTP-Date values and
// durations above the sanity cap are ignored.
func parseRetryAfter(header http.Header, now time.Time) time.Duration {
	if header == nil {
		return 0
	}
	if raw := strings.TrimSpace(header.Get("Retry-After")); raw != "" {
		if seconds, okParse := parseSeconds(raw); okParse {
			return clampRetryAfter(time.Duration(seconds) * time.Second)
		}
	}
	if raw := strings.TrimSpace(header.Get("Retry-After-Ms")); raw != "" {
		if millis, okParse := parseSeconds(raw); okParse {
			return clampRetryAfter(time.Duration(millis) * time.Millisecond)
		}
	}
	if raw := strings.TrimSpace(header.Get("X-Ratelimit-Reset")); raw != "" {
		if value, okParse := parseSeconds(raw); okParse {
			if len(raw) >= 12 {
				value /= 1000
			}
			if resetAt := time.Unix(value, 0); resetAt.After(now) {
				return clampRetryAfter(resetAt.Sub(now))
			}
		}
	}
	return 0
}

func parseSeconds(raw string) (int64, bool) {
	value, errParse := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return value, errParse == nil && value > 0
}

func clampRetryAfter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	if d > retryAfterCap {
		return retryAfterCap
	}
	return d
}

// isAlreadyCheckin reports the upstream's idempotent "checked in today" reply.
func isAlreadyCheckin(err error) bool {
	return IsAlreadyCheckin(err)
}
