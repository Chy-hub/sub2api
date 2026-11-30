package service

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

type ustcCapacityReadsKey struct{}
type ustcCapacityRead struct {
	limits   USTCLimits
	capacity USTCCapacity
}
type ustcCapacityReads map[string]ustcCapacityRead
type ustcPoolDemandKey struct{}
type ustcAccountReadsKey struct{}
type ustcAccountRead struct {
	account *Account
	err     error
}
type ustcAccountReads map[int64]ustcAccountRead

type ustcPoolJob struct {
	ctx                    context.Context
	groupID                *int64
	accounts               []Account
	sessionHash, model     string
	excluded               map[int64]struct{}
	compact, preferLowRate bool
	capability             OpenAIEndpointCapability
	transport              OpenAIUpstreamTransport
	deadline               time.Time
	lastError              error
	done                   atomic.Bool
	result                 chan ustcPoolResult
}
type ustcPoolResult struct {
	selection *AccountSelectionResult
	err       error
}
type ustcPoolCoordinator struct {
	service *OpenAIGatewayService
	state   *ustcAccountPoolState
	scope   string
	wake    chan struct{}
	jobs    []*ustcPoolJob // protected by state.mu; dispatched in admission order
}

func (s *OpenAIGatewayService) notifyUSTCCapacity() {
	state := s.defaultUSTCPoolState()
	state.mu.Lock()
	defer state.mu.Unlock()
	for _, coordinator := range state.coordinators {
		select {
		case coordinator.wake <- struct{}{}:
		default:
		}
	}
}

func (s *OpenAIGatewayService) selectBalancedDefaultUSTCAccountWithWait(ctx context.Context, groupID *int64, accounts []Account, sessionHash, model string, excluded map[int64]struct{}, compact bool, capability OpenAIEndpointCapability, preferLowRate bool, requiredTransport OpenAIUpstreamTransport) (*AccountSelectionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg := s.schedulingConfig()
	maximum := cfg.FallbackMaxWaiting
	if maximum <= 0 {
		maximum = 1
	}
	allowed, release := s.acquireDefaultUSTCPoolWait(ctx, groupID, maximum, max(time.Second, cfg.FallbackWaitTimeout)+2*time.Second)
	if !allowed {
		return nil, &ustcPoolCapacityError{cause: noAvailableOpenAISelectionError(model, false, "ustc_pool_wait_full"), retryAfter: time.Second}
	}
	if release != nil {
		defer release()
	}
	job := &ustcPoolJob{ctx: ctx, groupID: groupID, accounts: cloneUSTCPool(accounts), sessionHash: sessionHash, model: model, excluded: cloneExcludedAccountIDs(excluded), compact: compact, capability: capability, preferLowRate: preferLowRate, transport: requiredTransport, result: make(chan ustcPoolResult, 1)}
	state := s.defaultUSTCPoolState()
	scope, _, _ := s.defaultUSTCPoolScope(groupID)
	state.mu.Lock()
	coordinator := state.coordinators[scope]
	if coordinator == nil {
		coordinator = &ustcPoolCoordinator{service: s, state: state, scope: scope, wake: make(chan struct{}, 1)}
		state.coordinators[scope] = coordinator
		go coordinator.run()
	}
	coordinator.jobs = append(coordinator.jobs, job)
	state.mu.Unlock()
	select {
	case coordinator.wake <- struct{}{}:
	default:
	}
	select {
	case result := <-job.result:
		return result.selection, result.err
	case <-ctx.Done():
		// The coordinator owns any concurrent dispatch and releases an unclaimed slot.
		select {
		case coordinator.wake <- struct{}{}:
		default:
		}
		go func() {
			result := <-job.result
			if result.selection != nil && result.selection.ReleaseFunc != nil {
				result.selection.ReleaseFunc()
			}
		}()
		return nil, ctx.Err()
	}
}

func (c *ustcPoolCoordinator) run() {
	for {
		c.state.mu.Lock()
		jobs := append([]*ustcPoolJob(nil), c.jobs...)
		c.state.mu.Unlock()
		if len(jobs) == 0 {
			timer := time.NewTimer(5 * time.Second)
			select {
			case <-c.wake:
				timer.Stop()
				continue
			case <-timer.C:
			}
			c.state.mu.Lock()
			if len(c.jobs) == 0 {
				delete(c.state.coordinators, c.scope)
				c.state.mu.Unlock()
				return
			}
			c.state.mu.Unlock()
			continue
		}
		// One set of shared reads for a dispatch pass, regardless of waiter count.
		reads := make(ustcCapacityReads)
		accountReads := make(ustcAccountReads)
		pause := time.Hour
		snapshot := len(jobs)
		// Retire waiters that are already gone before counting demand, so a cancelled
		// or timed-out request sitting behind a live one cannot push it into the
		// high-concurrency order.
		dispatchable := jobs[:0]
		for _, job := range jobs {
			if err := job.ctx.Err(); err != nil {
				job.done.Store(true)
				job.result <- ustcPoolResult{err: err}
				continue
			}
			if !job.deadline.IsZero() && !time.Now().Before(job.deadline) {
				job.done.Store(true)
				job.result <- ustcPoolResult{err: job.lastError}
				continue
			}
			dispatchable = append(dispatchable, job)
		}
		jobs = dispatchable
		// Count requests still waiting for a slot. A dispatched request leaves this
		// bucket as it takes its lease: reserveUSTC publishes that lease into the
		// shared reads, so later jobs in the same pass already see it in flight and
		// counting it here too would reach the high-concurrency threshold early.
		queued := len(jobs)
		for _, job := range jobs {
			finish := func(selection *AccountSelectionResult, err error) {
				// Every exit either gives up (cancelled, timed out, no capacity
				// within the wait budget) or now holds capacity of its own.
				queued--
				job.done.Store(true)
				job.result <- ustcPoolResult{selection: selection, err: err}
			}
			// A pass is not instantaneous: a waiter that was live above can expire
			// while earlier jobs are being dispatched.
			if err := job.ctx.Err(); err != nil {
				finish(nil, err)
				continue
			}
			if !job.deadline.IsZero() && !time.Now().Before(job.deadline) {
				finish(nil, job.lastError)
				continue
			}
			ctx := context.WithValue(job.ctx, ustcCapacityReadsKey{}, reads)
			ctx = context.WithValue(ctx, ustcAccountReadsKey{}, accountReads)
			ctx = context.WithValue(ctx, ustcPoolDemandKey{}, max(0, queued))
			job.accounts = c.service.supplementDefaultUSTCPool(ctx, job.groupID, job.accounts)
			selection, err := c.service.selectBalancedDefaultUSTCAccount(ctx, job.groupID, job.accounts, job.sessionHash, job.model, job.excluded, job.compact, job.capability, job.preferLowRate, job.transport)
			var capacity *ustcPoolCapacityError
			if !errors.As(err, &capacity) {
				finish(selection, err)
				continue
			}
			job.lastError = err
			cfg := c.service.schedulingConfig()
			if job.deadline.IsZero() {
				job.deadline = time.Now().Add(cfg.FallbackWaitTimeout)
				if deadline, ok := job.ctx.Deadline(); ok && deadline.Before(job.deadline) {
					job.deadline = deadline
				}
			}
			remaining := time.Until(job.deadline)
			if cfg.FallbackWaitTimeout <= 0 || cfg.FallbackMaxWaiting <= 0 || remaining <= 0 || (!capacity.mutable && capacity.retryAfter > remaining) {
				finish(nil, err)
				continue
			}
			delay := capacity.retryAfter
			// Remote instance releases/metadata have no local event; one pool-level
			// fallback check covers all waiters. Known immutable RPM waits use a timer.
			if capacity.mutable {
				delay = min(delay, time.Second)
			}
			pause = min(pause, max(time.Millisecond, min(delay, remaining)))
		}
		c.state.mu.Lock()
		pending := c.jobs[:0]
		for _, job := range c.jobs {
			if !job.done.Load() {
				pending = append(pending, job)
			}
		}
		c.jobs = pending
		if len(c.jobs) > snapshot {
			pause = time.Millisecond
		}
		c.state.mu.Unlock()
		if pause == time.Hour {
			continue
		}
		timer := time.NewTimer(pause)
		select {
		case <-c.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Share only raw rows during one serial pool dispatch. Every waiter still runs
// its own group/model/privacy/profit checks on a separate account copy.
func (s *OpenAIGatewayService) readOpenAIAccountForRecheck(ctx context.Context, accountID int64) (*Account, error) {
	reads, _ := ctx.Value(ustcAccountReadsKey{}).(ustcAccountReads)
	if reads == nil {
		return s.accountRepo.GetByID(ctx, accountID)
	}
	if value, ok := reads[accountID]; ok {
		return copyAccountForUserInfoQuotaRefresh(value.account), value.err
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	reads[accountID] = ustcAccountRead{account: copyAccountForUserInfoQuotaRefresh(account), err: err}
	return copyAccountForUserInfoQuotaRefresh(account), err
}

func readUSTCCapacity(ctx context.Context, cache USTCCapacityCache, scope string, limits USTCLimits) (USTCCapacity, error) {
	reads, _ := ctx.Value(ustcCapacityReadsKey{}).(ustcCapacityReads)
	if value, ok := reads[scope]; ok && (value.limits == limits || value.limits.ObservedAtMS > limits.ObservedAtMS) {
		return value.capacity, nil
	}
	value, err := cache.USTCRead(ctx, scope, limits)
	if err == nil && reads != nil {
		reads[scope] = ustcCapacityRead{limits: limits, capacity: value}
	}
	return value, err
}
