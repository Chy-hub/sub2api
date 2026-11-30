package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/reverse"
)

const (
	reverseLoginSessionTTL   = 15 * time.Minute
	reverseLoginQoderTTL     = 10 * time.Minute
	reverseLoginPollInterval = 2 * time.Second
	reverseLoginTicketTTL    = 5 * time.Minute
	reverseUpstreamTimeout   = 15 * time.Minute
	// Streaming generations can legitimately run far longer than a short RPC.
	// The stream is still bounded so an idle upstream cannot pin a connection
	// forever; callers additionally cancel it when the client disconnects.
	reverseStreamTimeout          = 60 * time.Minute
	workBuddyCreditCooldownReason = "workbuddy_credits_exhausted"

	// Check-in is one request per account per day, so a single throttled
	// response losing the day's reward is a bad trade. Retry the same kinds of
	// upstream failure that mean "try again shortly"; the attempts are safe
	// because check-in is idempotent upstream (an already-claimed answer is a
	// success, not a second reward).
	reverseCheckinAttempts   = 3
	reverseCheckinRetryDelay = time.Second
	reverseCheckinRetryCap   = 2 * time.Hour
)

type reverseLoginSession struct {
	ID          string
	Platform    string
	Provider    string
	Region      string
	AccountID   int64
	ActorUserID int64
	State       any
	ExpiresAt   time.Time
	LastPoll    time.Time
	Polling     bool
}

type reverseLoginTicket struct {
	Platform    string
	Credentials map[string]any
	ActorUserID int64
	ExpiresAt   time.Time
}

// ReverseLoginStart is returned when a browser login starts.
type ReverseLoginStart struct {
	SessionID string    `json:"session_id"`
	LoginURL  string    `json:"login_url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ReverseLoginPoll is one browser login poll outcome.
type ReverseLoginPoll struct {
	Pending     bool                 `json:"pending"`
	LoginTicket string               `json:"login_ticket,omitempty"`
	Profile     reverse.LoginProfile `json:"profile,omitempty"`
	Account     *Account             `json:"account,omitempty"`
}

// ReverseGateway adapts reverse providers to the OpenAI gateway.
type ReverseGateway struct {
	accountRepo AccountRepository
	registry    *reverse.Registry

	mu       sync.Mutex
	sessions map[string]*reverseLoginSession
	tickets  map[string]*reverseLoginTicket

	refreshLocks   sync.Map // account id -> *sync.Mutex
	operationLocks sync.Map
	lockCache      LeaderLockCache
	lockDB         *sql.DB

	// Per-request upstream bounds; zero falls back to the package defaults.
	upstreamTimeout       time.Duration
	streamUpstreamTimeout time.Duration
}

// NewReverseGateway builds the gateway and registers the built-in providers.
func NewReverseGateway(accountRepo AccountRepository) *ReverseGateway {
	registry := reverse.NewRegistry()
	registerReverseProviders(registry)
	return &ReverseGateway{
		accountRepo: accountRepo,
		registry:    registry,
		sessions:    map[string]*reverseLoginSession{},
		tickets:     map[string]*reverseLoginTicket{},

		upstreamTimeout:       reverseUpstreamTimeout,
		streamUpstreamTimeout: reverseStreamTimeout,
	}
}

func reverseRandomID() string {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func (g *ReverseGateway) providerName(account *Account) (string, string, bool) {
	if account == nil {
		return "", "", false
	}
	return domain.ReverseProviderOf(account.Platform)
}

func (g *ReverseGateway) reverseAccount(account *Account) (*reverse.Account, string, error) {
	provider, region, ok := domain.ReverseProviderOf(account.Platform)
	if !ok {
		return nil, "", fmt.Errorf("platform %s is not a reverse platform", account.Platform)
	}
	return &reverse.Account{
		ID:          account.ID,
		Platform:    account.Platform,
		Provider:    provider,
		Region:      region,
		Credentials: account.Credentials,
		Extra:       account.Extra,
		ProxyURL:    resolveAccountProxyURL(account),
	}, provider, nil
}

func (g *ReverseGateway) providerFor(account *Account) (reverse.Provider, *reverse.Account, error) {
	acc, name, err := g.reverseAccount(account)
	if err != nil {
		return nil, nil, err
	}
	provider, ok := g.registry.Get(name)
	if !ok {
		return nil, nil, fmt.Errorf("reverse provider %s is not registered", name)
	}
	return provider, acc, nil
}

// Forward sends a Chat Completions request through the reverse provider.
func (g *ReverseGateway) Forward(ctx context.Context, account *Account, body []byte, stream bool) (*http.Response, error) {
	if g == nil {
		return nil, errors.New("reverse gateway is not configured")
	}
	provider, acc, err := g.providerFor(account)
	if err != nil {
		return nil, err
	}
	timeout := g.upstreamTimeout
	if timeout <= 0 {
		timeout = reverseUpstreamTimeout
	}
	if stream {
		timeout = g.streamUpstreamTimeout
		if timeout <= 0 {
			timeout = reverseStreamTimeout
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)

	resp, forwardErr := provider.Forward(callCtx, acc, body, stream)
	if forwardErr == nil {
		resp.Body = g.wrapResponseBody(ctx, account, resp.Body, cancel)
		return resp, nil
	}
	var upstreamErr *reverse.UpstreamError
	if !errors.As(forwardErr, &upstreamErr) {
		cancel()
		return nil, forwardErr
	}
	if upstreamErr.StatusCode == http.StatusUnauthorized && g.refreshAccount(ctx, account) == nil {
		provider, acc, err = g.providerFor(account)
		if err == nil {
			resp, forwardErr = provider.Forward(callCtx, acc, body, stream)
			if forwardErr == nil {
				resp.Body = g.wrapResponseBody(ctx, account, resp.Body, cancel)
				return resp, nil
			}
			if !errors.As(forwardErr, &upstreamErr) {
				cancel()
				return nil, forwardErr
			}
		}
	}
	cancel()
	if upstreamErr.Kind == string(reverse.FailureKindModelBlocked) || upstreamErr.Code == "6004" {
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &payload)
		if payload.Model != "" && g.accountRepo != nil {
			wait := upstreamErr.RetryAfter
			if wait <= 0 {
				wait = 5 * time.Minute
			}
			if upstreamErr.Kind == string(reverse.FailureKindModelBlocked) {
				wait = time.Hour
			}
			if err := g.accountRepo.SetModelRateLimit(ctx, account.ID, payload.Model, time.Now().Add(wait), "reverse "+upstreamErr.Code); err != nil {
				logger.LegacyPrintf("service.reverse", "persist reverse model cooldown failed: account=%d err=%v", account.ID, err)
			}
		}
		// Route through the gateway's existing account-specific model failover;
		// the rest of this account's models remain available.
		originalCode := upstreamErr.Code
		upstreamErr.StatusCode = http.StatusBadRequest
		upstreamErr.Code = "model_not_found"
		if originalCode == "6004" {
			upstreamErr.Code = "model_rate_limited"
		}
		upstreamErr.Message = originalCode + ": " + upstreamErr.Message
	}
	return reverseErrorResponse(upstreamErr), nil
}

type reverseCancelReadCloser struct {
	io.ReadCloser
	cancel    context.CancelFunc
	observe   func(error)
	errorOnce sync.Once
}

func (g *ReverseGateway) wrapResponseBody(ctx context.Context, account *Account, body io.ReadCloser, cancel context.CancelFunc) io.ReadCloser {
	wrapped := &reverseCancelReadCloser{ReadCloser: body, cancel: cancel}
	if g.accountRepo == nil || !IsReverseProvider(account.Platform, "workbuddy") {
		return wrapped
	}
	accountID := account.ID
	wrapped.observe = func(err error) {
		var failure *reverse.UpstreamError
		if !errors.As(err, &failure) || failure.Kind != string(reverse.FailureKindHardCredit) || failure.RetryAfter <= 0 {
			return
		}
		cooldownCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer done()
		if err := g.accountRepo.SetTempUnschedulable(cooldownCtx, accountID, time.Now().Add(failure.RetryAfter), workBuddyCreditCooldownReason); err != nil {
			logger.LegacyPrintf("service.reverse", "persist WorkBuddy stream cooldown failed: account=%d err=%v", accountID, err)
		}
	}
	return wrapped
}

func (c *reverseCancelReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if err != nil && err != io.EOF && c.observe != nil {
		c.errorOnce.Do(func() { c.observe(err) })
	}
	return n, err
}

func (c *reverseCancelReadCloser) Close() error {
	err := c.ReadCloser.Close()
	if c.cancel != nil {
		c.cancel()
	}
	return err
}

func reverseErrorResponse(upstreamErr *reverse.UpstreamError) *http.Response {
	status := upstreamErr.StatusCode
	if status < 400 {
		status = http.StatusBadGateway
	}
	errorType := "upstream_error"
	if upstreamErr.Kind == string(reverse.FailureKindHardCredit) {
		errorType = upstreamErr.Kind
	}
	payload := map[string]any{
		"error": map[string]any{
			"message": upstreamErr.Message,
			"type":    errorType,
			"code":    upstreamErr.Code,
		},
	}
	body, _ := json.Marshal(payload)
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	if upstreamErr.RetryAfter > 0 {
		header.Set("Retry-After", fmt.Sprintf("%d", (upstreamErr.RetryAfter+time.Second-1)/time.Second))
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     header,
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func (g *ReverseGateway) refreshLock(accountID int64) *sync.Mutex {
	value, _ := g.refreshLocks.LoadOrStore(accountID, &sync.Mutex{})
	return value.(*sync.Mutex)
}

func (g *ReverseGateway) refreshAccount(ctx context.Context, account *Account) error {
	if account == nil || g.accountRepo == nil {
		return errors.New("reverse account is unavailable")
	}
	lock := g.refreshLock(account.ID)
	lock.Lock()
	defer lock.Unlock()
	latest, err := g.accountRepo.GetByID(ctx, account.ID)
	if err != nil {
		return err
	}
	if latest != nil {
		oldToken := account.GetCredential("access_token")
		account.Credentials = latest.Credentials
		if token := latest.GetCredential("access_token"); token != "" && token != oldToken {
			return nil
		}
	}

	provider, acc, err := g.providerFor(account)
	if err != nil {
		return err
	}
	updated, err := provider.Refresh(ctx, acc)
	if err != nil {
		return err
	}
	latest, err = g.applyReverseCredentialUpdate(ctx, account, updated, true)
	if err != nil {
		return err
	}
	account.Credentials = latest.Credentials
	return nil
}

type reverseCredentialStore interface {
	CompareAndSwapCredentials(context.Context, int64, map[string]any, map[string]any) (bool, error)
}

func (g *ReverseGateway) applyReverseCredentialUpdate(ctx context.Context, account *Account, updated map[string]any, refresh bool) (*Account, error) {
	store, ok := g.accountRepo.(reverseCredentialStore)
	if !ok {
		return nil, errors.New("account repository cannot conditionally update credentials")
	}
	original := account.Credentials
	for range 3 {
		merged, err := normalizeReverseCredentials(account.Platform, mergeReverseCredentials(account.Credentials, updated))
		if err != nil {
			return nil, err
		}
		written, err := store.CompareAndSwapCredentials(ctx, account.ID, account.Credentials, merged)
		if err != nil {
			return nil, err
		}
		if written {
			account.Credentials = merged
			return account, nil
		}
		latest, err := g.accountRepo.GetByID(ctx, account.ID)
		if err != nil {
			return nil, err
		}
		if latest == nil {
			return nil, ErrAccountNotFound
		}
		if refresh {
			// A refresh is tied to the original authorization. Merge across
			// unrelated settings edits only while the provider's fields match.
			for key := range updated {
				if !reflect.DeepEqual(latest.Credentials[key], original[key]) {
					return latest, nil
				}
			}
			for _, key := range []string{"access_token", "refresh_token", "device_token", "uid"} {
				if !reflect.DeepEqual(latest.Credentials[key], original[key]) {
					return latest, nil
				}
			}
		}
		account = latest
	}
	return nil, errors.New("reverse credentials changed concurrently")
}

// Refresh refreshes reverse credentials and returns the merged credential map.
func (g *ReverseGateway) Refresh(ctx context.Context, account *Account) (map[string]any, error) {
	if err := g.refreshAccount(ctx, account); err != nil {
		return nil, err
	}
	return account.Credentials, nil
}

func mergeReverseCredentials(existing, incoming map[string]any) map[string]any {
	out := make(map[string]any, len(existing)+len(incoming))
	for key, value := range existing {
		out[key] = value
	}
	for key, value := range incoming {
		if value == nil {
			continue
		}
		if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
			continue
		}
		out[key] = value
	}
	return out
}

// checkinWithRetry runs one check-in, retrying the failures that mean "the
// upstream is busy, ask again shortly".
//
// Without this a single 429 on the one check-in call of the day lost that day's
// reward outright: the next attempt only happened at the following scheduled
// slot, if one was still ahead. Upstream check-in is idempotent — an
// already-claimed day answers success — so replaying is safe; what must not be
// retried is a credential problem, which the caller handles by refreshing once.
func (g *ReverseGateway) checkinWithRetry(ctx context.Context, provider reverse.Provider, acc *reverse.Account) (*reverse.CheckinResult, error) {
	var result *reverse.CheckinResult
	var err error
	for attempt := 1; attempt <= reverseCheckinAttempts; attempt++ {
		result, err = provider.Checkin(ctx, acc)
		if !isRetryableCheckinError(err) || attempt == reverseCheckinAttempts {
			return result, err
		}
		wait := reverseCheckinRetryDelay << (attempt - 1)
		var upstream *reverse.UpstreamError
		if errors.As(err, &upstream) && upstream.RetryAfter > 0 {
			wait = upstream.RetryAfter
			if wait > reverseCheckinRetryCap {
				wait = reverseCheckinRetryCap
			}
		}
		if !reverse.SleepContext(ctx, wait) {
			return result, err
		}
	}
	return result, err
}

// isRetryableCheckinError reports whether a check-in failure is worth replaying.
//
// Only upstream-side busy answers qualify: a transport failure or 5xx may have
// been processed before it failed, and retrying a 401/403 just burns attempts
// on something a retry cannot fix.
func isRetryableCheckinError(err error) bool {
	if err == nil {
		return false
	}
	var upstream *reverse.UpstreamError
	if !errors.As(err, &upstream) {
		return false
	}
	switch upstream.StatusCode {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// Checkin performs a daily check-in and records the result in extra.
func (g *ReverseGateway) Checkin(ctx context.Context, account *Account) (*reverse.CheckinResult, map[string]any, error) {
	unlock, err := g.lockOperation(ctx, account.ID)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	provider, acc, err := g.providerFor(account)
	if err != nil {
		return nil, nil, err
	}
	result, checkinErr := g.checkinWithRetry(ctx, provider, acc)
	var upstream *reverse.UpstreamError
	if errors.As(checkinErr, &upstream) && upstream.StatusCode == http.StatusUnauthorized && g.refreshAccount(ctx, account) == nil {
		provider, acc, err = g.providerFor(account)
		if err == nil {
			result, checkinErr = g.checkinWithRetry(ctx, provider, acc)
		}
	}
	state := map[string]any{
		"last_attempt_at": time.Now().UTC().Format(time.RFC3339),
	}
	if old, ok := account.Extra[ReverseCheckinExtraKey].(map[string]any); ok {
		if last, exists := old["last_success_at"]; exists {
			state["last_success_at"] = last
		}
	}
	if result != nil {
		state["status"] = "failed"
		if result.Success && checkinErr == nil {
			state["status"] = "success"
			state["last_success_at"] = time.Now().UTC().Format(time.RFC3339)
		} else if checkinErr == nil && result.Details != nil && result.Details["status"] == "unsupported" {
			// Enterprise accounts have no check-in flow; this is not a failure
			// and must not block AfterCheckin tasks for the whole day.
			state["status"] = "unsupported"
		}
		state["message"] = result.Message
		state["reward"] = result.Reward
		state["date"] = result.Date
		if result.Details != nil {
			state["details"] = result.Details
		}
	} else {
		state["status"] = "failed"
		if checkinErr != nil {
			state["message"] = checkinErr.Error()
		}
	}
	storeCtx, storeCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer storeCancel()
	if storeErr := g.storeReverseExtra(storeCtx, account, ReverseCheckinExtraKey, state); storeErr != nil {
		logger.LegacyPrintf("service.reverse", "reverse checkin state update failed: account=%d err=%v", account.ID, storeErr)
		if checkinErr == nil {
			checkinErr = storeErr
		}
	}
	return result, state, checkinErr
}

// ListModels returns the upstream model catalog and caches it in extra.
func (g *ReverseGateway) ListModels(ctx context.Context, account *Account) ([]reverse.Model, error) {
	catalog, err := g.ModelCatalog(ctx, account)
	if err != nil {
		return nil, err
	}
	return catalog.Models, nil
}

func (g *ReverseGateway) ListLiveModels(ctx context.Context, account *Account) ([]reverse.Model, error) {
	if g == nil {
		return nil, errors.New("reverse gateway is not configured")
	}
	provider, acc, err := g.providerFor(account)
	if err != nil {
		return nil, err
	}
	live, ok := provider.(reverse.LiveModelProvider)
	if !ok {
		return nil, errors.New("reverse provider does not support live model verification")
	}
	return live.ListLiveModels(ctx, acc)
}

// ModelCatalog returns the upstream model catalog together with the parsing
// evidence (which upstream categories existed, which were read, which entries
// were dropped and why).
//
// Providers that cannot produce that evidence fall back to their plain listing,
// so the diagnostics are additive rather than a new requirement.
func (g *ReverseGateway) ModelCatalog(ctx context.Context, account *Account) (*reverse.ModelCatalog, error) {
	provider, acc, err := g.providerFor(account)
	if err != nil {
		return nil, err
	}
	catalog, err := ReverseModelCatalog(ctx, provider, acc)
	if err != nil {
		return nil, err
	}
	g.persistModelCatalog(ctx, account, catalog)
	return catalog, nil
}

// ReverseModelCatalog prefers a provider's diagnostic listing and falls back to
// its plain listing wrapped in a catalog.
func ReverseModelCatalog(ctx context.Context, provider reverse.Provider, acc *reverse.Account) (*reverse.ModelCatalog, error) {
	if diagnostic, ok := provider.(reverse.ModelCatalogProvider); ok {
		return diagnostic.ListModelCatalog(ctx, acc)
	}
	models, err := provider.ListModels(ctx, acc)
	if err != nil {
		return nil, err
	}
	return &reverse.ModelCatalog{Models: models}, nil
}

// persistModelCatalog stores the model snapshot on the account.
//
// The skipped list is part of the snapshot: when a model is missing, the stored
// record answers "was it dropped, and why" without re-running the fetch.
func (g *ReverseGateway) persistModelCatalog(ctx context.Context, account *Account, catalog *reverse.ModelCatalog) {
	if g.accountRepo == nil || account.ID <= 0 || catalog == nil {
		return
	}
	snapshot := map[string]any{
		"updated_at": time.Now().UTC().Format(time.RFC3339),
		"models":     catalog.IDs(),
		"catalog":    catalog.Models,
	}
	if len(catalog.Categories) > 0 {
		snapshot["categories"] = catalog.Categories
	}
	if len(catalog.SelectedCategories) > 0 {
		snapshot["selected_categories"] = catalog.SelectedCategories
	}
	if len(catalog.Skipped) > 0 {
		snapshot["skipped"] = catalog.Skipped
	}
	if err := g.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{ReverseModelCatalogExtraKey: snapshot}); err != nil {
		logger.LegacyPrintf("service.reverse", "reverse model catalog update failed: account=%d err=%v", account.ID, err)
	}
}

// Test performs a short non-stream request.
func (g *ReverseGateway) Test(ctx context.Context, account *Account, model, prompt string) (*reverse.TestResult, error) {
	provider, acc, err := g.providerFor(account)
	if err != nil {
		return nil, err
	}
	return provider.Test(ctx, acc, account.GetMappedModel(model), prompt)
}

// StartLogin begins a browser login session for a platform or account.
// The session is bound to the requesting administrator so another admin
// cannot poll it even if the opaque ID leaks.
func (g *ReverseGateway) StartLogin(ctx context.Context, platform string, accountID, actorUserID int64, options ...*reverse.Account) (*ReverseLoginStart, error) {
	providerName, region, ok := domain.ReverseProviderOf(platform)
	if !ok {
		return nil, fmt.Errorf("platform %s is not a reverse platform", platform)
	}
	if accountID > 0 && g.accountRepo != nil {
		account, err := g.accountRepo.GetByID(ctx, accountID)
		if err != nil {
			return nil, err
		}
		if account.Platform != platform {
			return nil, ErrReverseLoginPlatformMismatch
		}
		acc, _, err := g.reverseAccount(account)
		if err != nil {
			return nil, err
		}
		ctx = reverse.WithLoginAccount(ctx, acc)
	} else if len(options) > 0 && options[0] != nil {
		ctx = reverse.WithLoginAccount(ctx, options[0])
	}
	login, ok := g.registry.Login(providerName)
	if !ok {
		return nil, fmt.Errorf("reverse provider %s does not support browser login", providerName)
	}
	start, err := login.StartLogin(ctx, region)
	if err != nil {
		return nil, err
	}
	// The URL comes from upstream JSON and is opened in the admin browser.
	// Reject anything that is not http(s) (e.g. javascript:) before exposing it.
	if parsed, parseErr := url.Parse(strings.TrimSpace(start.URL)); parseErr != nil ||
		(parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return nil, errors.New("reverse login URL must be an absolute http(s) URL")
	}
	ttl := reverseLoginSessionTTL
	if providerName == "qoder" {
		ttl = reverseLoginQoderTTL
	}
	if !start.ExpiresAt.IsZero() {
		ttl = time.Until(start.ExpiresAt)
		if ttl < time.Minute {
			ttl = time.Minute
		}
	}
	session := &reverseLoginSession{
		ID:          reverseRandomID(),
		Platform:    platform,
		Provider:    providerName,
		Region:      region,
		AccountID:   accountID,
		ActorUserID: actorUserID,
		State:       start.State,
		ExpiresAt:   time.Now().Add(ttl),
	}
	g.mu.Lock()
	g.sessions[session.ID] = session
	g.mu.Unlock()
	return &ReverseLoginStart{SessionID: session.ID, LoginURL: start.URL, ExpiresAt: session.ExpiresAt}, nil
}

// PollLogin advances a browser login session owned by the requesting admin.
func (g *ReverseGateway) PollLogin(ctx context.Context, sessionID string, actorUserID int64) (*ReverseLoginPoll, error) {
	now := time.Now()
	g.mu.Lock()
	session := g.sessions[sessionID]
	if session == nil || now.After(session.ExpiresAt) {
		delete(g.sessions, sessionID)
		g.mu.Unlock()
		return nil, errors.New("login session expired or not found")
	}
	// A mismatched owner must not be able to consume or delete another admin's
	// session, so report the same error without touching the session.
	if session.ActorUserID != actorUserID {
		g.mu.Unlock()
		return nil, errors.New("login session expired or not found")
	}
	if session.Polling || now.Sub(session.LastPoll) < reverseLoginPollInterval {
		g.mu.Unlock()
		return &ReverseLoginPoll{Pending: true}, nil
	}
	session.LastPoll = now
	session.Polling = true
	g.mu.Unlock()
	defer func() { g.mu.Lock(); session.Polling = false; g.mu.Unlock() }()

	login, ok := g.registry.Login(session.Provider)
	if !ok {
		return nil, fmt.Errorf("reverse provider %s does not support browser login", session.Provider)
	}
	result, err := login.PollLogin(ctx, session.State)
	if err != nil {
		return nil, err
	}
	if result == nil || result.Pending {
		return &ReverseLoginPoll{Pending: true}, nil
	}
	credentials := result.Credentials
	if credentials == nil {
		credentials = map[string]any{}
	}
	if result.AccessToken != "" {
		credentials["access_token"] = result.AccessToken
	}
	if result.RefreshToken != "" {
		credentials["refresh_token"] = result.RefreshToken
	}
	if profile := result.Profile; profile.UID != "" || profile.Nickname != "" || profile.Email != "" {
		for key, value := range map[string]string{
			"uid": profile.UID, "nickname": profile.Nickname, "email": profile.Email,
			"domain": profile.Domain, "enterprise_id": profile.EnterpriseID,
			"qoder_user_type": profile.UserType, "plan": profile.Plan,
		} {
			if strings.TrimSpace(value) != "" {
				credentials[key] = value
			}
		}
	}

	if session.AccountID > 0 {
		if g.accountRepo == nil {
			return nil, errors.New("account repository is not configured")
		}
		account, err := g.accountRepo.GetByID(ctx, session.AccountID)
		if err != nil {
			return nil, err
		}
		if account.Platform != session.Platform {
			return nil, errors.New("login platform does not match account platform")
		}
		account, err = g.applyReverseCredentialUpdate(ctx, account, credentials, false)
		if err != nil {
			return nil, err
		}
		g.mu.Lock()
		delete(g.sessions, sessionID)
		g.mu.Unlock()
		return &ReverseLoginPoll{Profile: result.Profile, Account: account}, nil
	}

	ticket := reverseRandomID()
	g.mu.Lock()
	delete(g.sessions, sessionID)
	g.tickets[ticket] = &reverseLoginTicket{
		Platform:    session.Platform,
		Credentials: credentials,
		ActorUserID: session.ActorUserID,
		ExpiresAt:   time.Now().Add(reverseLoginTicketTTL),
	}
	g.mu.Unlock()
	return &ReverseLoginPoll{LoginTicket: ticket, Profile: result.Profile}, nil
}

// PreviewAccount resolves browser-login credentials server-side without
// consuming the ticket or exposing tokens to the create-account page. The
// ticket must belong to the requesting administrator.
func (g *ReverseGateway) PreviewAccount(platform string, credentials map[string]any, ticket string, actorUserID int64) (*Account, error) {
	if !IsReversePlatform(platform) {
		return nil, ErrReverseLoginPlatformMismatch
	}
	merged := make(map[string]any, len(credentials))
	for key, value := range credentials {
		merged[key] = value
	}
	if ticket = strings.TrimSpace(ticket); ticket != "" {
		g.mu.Lock()
		entry := g.tickets[ticket]
		if entry == nil || entry.ActorUserID != actorUserID || time.Now().After(entry.ExpiresAt) {
			g.mu.Unlock()
			return nil, ErrReverseLoginTicketInvalid
		}
		if entry.Platform != platform {
			g.mu.Unlock()
			return nil, ErrReverseLoginPlatformMismatch
		}
		for key, value := range entry.Credentials {
			merged[key] = value
		}
		g.mu.Unlock()
	}
	normalized, err := normalizeReverseCredentials(platform, merged)
	if err != nil {
		return nil, err
	}
	if token, _ := normalized["access_token"].(string); strings.TrimSpace(token) == "" {
		return nil, errors.New("access_token or a valid reverse login ticket is required")
	}
	return &Account{Platform: platform, Type: AccountTypeReverse, Credentials: normalized}, nil
}

// AcquireLoginTicket reserves a one-time ticket while an account is created.
// finish(false) returns an unexpired ticket so validation and database errors
// do not force the administrator to repeat the browser login. Only the admin
// who completed the browser login may redeem the ticket.
func (g *ReverseGateway) AcquireLoginTicket(ticket string, actorUserID int64) (string, map[string]any, func(bool), bool) {
	ticket = strings.TrimSpace(ticket)
	g.mu.Lock()
	defer g.mu.Unlock()
	entry := g.tickets[ticket]
	if entry == nil {
		return "", nil, nil, false
	}
	if time.Now().After(entry.ExpiresAt) {
		delete(g.tickets, ticket)
		return "", nil, nil, false
	}
	// A mismatched owner must not be able to consume or invalidate another
	// administrator's ticket.
	if entry.ActorUserID != actorUserID {
		return "", nil, nil, false
	}
	delete(g.tickets, ticket)
	credentials := make(map[string]any, len(entry.Credentials))
	for key, value := range entry.Credentials {
		credentials[key] = value
	}
	var once sync.Once
	finish := func(created bool) {
		once.Do(func() {
			if created {
				return
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if time.Now().Before(entry.ExpiresAt) {
				g.tickets[ticket] = entry
			}
		})
	}
	return entry.Platform, credentials, finish, true
}

// CleanupLoginSessions drops expired login sessions and tickets, and lets the
// providers evict stale per-account caches.
func (g *ReverseGateway) CleanupLoginSessions(now time.Time) {
	if g == nil {
		return
	}
	g.registry.CleanupCaches(now)
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, session := range g.sessions {
		if now.After(session.ExpiresAt) {
			delete(g.sessions, id)
		}
	}
	for ticket, entry := range g.tickets {
		if now.After(entry.ExpiresAt) {
			delete(g.tickets, ticket)
		}
	}
}
