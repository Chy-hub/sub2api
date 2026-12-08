//go:build integration

package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type contributionWriteFailure struct {
	service.AccountContributionRepository
	err error
}

func (r contributionWriteFailure) CreateSubmission(context.Context, *service.AccountSubmission) error {
	return r.err
}

func TestAccountContributionTransactions(t *testing.T) {
	ctx := context.Background()
	name := "contribution-" + uuid.NewString()
	client := integrationEntClient
	db := integrationDB
	groups := newGroupRepositoryWithSQL(client, db)
	accounts := newAccountRepositoryWithSQL(client, db, nil)
	subscriptions := NewUserSubscriptionRepository(client)
	subscriptionService := service.NewSubscriptionService(groups, subscriptions, nil, client, nil)
	cfg := &config.Config{}
	admin := service.NewAdminService(
		cfg, nil, groups, accounts, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		client, nil, nil, subscriptions, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	repo := NewAccountContributionRepository(client, db)
	contribution := service.NewAccountContributionService(repo, groups, accounts, admin, subscriptionService, nil, cfg)

	user := mustCreateUser(t, client, &service.User{Email: name + "@example.com"})
	group := mustCreateGroup(t, client, &service.Group{
		Name: name, Platform: service.PlatformOpenAI, SubscriptionType: service.SubscriptionTypeSubscription,
	})
	task, err := contribution.CreateTask(ctx, &service.AccountTaskCreateInput{
		Name: name, Enabled: true, Platform: service.PlatformOpenAI, AccountTypes: []string{service.AccountTypeAPIKey},
		TargetGroupIDs: []int64{group.ID}, RewardGroupID: group.ID, RewardDays: 5, MaxPerUser: 1,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, item := range []struct {
			query string
			arg   any
		}{
			{"DELETE FROM account_submissions WHERE task_id=$1", task.ID},
			{"DELETE FROM account_tasks WHERE id=$1", task.ID},
			{"DELETE FROM account_groups WHERE group_id=$1", group.ID},
			{"DELETE FROM accounts WHERE name LIKE $1", name + "%"},
			{"DELETE FROM user_subscriptions WHERE user_id=$1", user.ID},
			{"DELETE FROM groups WHERE id=$1", group.ID},
			{"DELETE FROM users WHERE id=$1", user.ID},
		} {
			_, err := db.ExecContext(ctx, item.query, item.arg)
			require.NoError(t, err)
		}
	})

	writeErr := errors.New("submission write failed")
	submitFailure := service.NewAccountContributionService(
		contributionWriteFailure{AccountContributionRepository: repo, err: writeErr},
		groups, accounts, admin, subscriptionService, nil, cfg,
	)
	_, err = submitFailure.Submit(ctx, &service.AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: user.ID, Name: name + "-rollback",
		Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "fixture-rollback"},
	})
	require.ErrorIs(t, err, writeErr)

	type submitResult struct {
		sub *service.AccountSubmission
		err error
	}
	start := make(chan struct{})
	results := make(chan submitResult, 2)
	for i := range 2 {
		go func() {
			<-start
			sub, err := contribution.Submit(ctx, &service.AccountSubmissionCreateInput{
				TaskID: task.ID, UserID: user.ID, Name: fmt.Sprintf("%s-%d", name, i),
				Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": fmt.Sprintf("fixture-%d", i)},
			})
			results <- submitResult{sub, err}
		}()
	}
	close(start)
	var pending *service.AccountSubmission
	for range 2 {
		result := <-results
		if result.err != nil {
			require.ErrorIs(t, result.err, service.ErrAccountTaskQuotaExceeded)
		} else {
			require.Nil(t, pending)
			pending = result.sub
		}
	}
	require.NotNil(t, pending)
	var accountCount int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM accounts WHERE name LIKE $1", name+"%").Scan(&accountCount))
	require.Equal(t, 1, accountCount)

	// The approved reward must use the saved terms even after the task is edited.
	days := 20
	_, err = contribution.UpdateTask(ctx, task.ID, &service.AccountTaskUpdateInput{RewardDays: &days})
	require.NoError(t, err)
	prior, err := subscriptionService.AssignSubscription(ctx, &service.AssignSubscriptionInput{
		UserID: user.ID, GroupID: group.ID, ValidityDays: 7, Notes: "existing subscription",
	})
	require.NoError(t, err)
	input := &service.ApproveInput{SubmissionID: pending.ID, ReviewerID: user.ID, GrantReward: true}

	failing := service.NewAccountContributionService(repo, groups, accounts, admin, nil, nil, cfg)
	_, err = failing.Approve(ctx, input)
	require.ErrorContains(t, err, "grant contribution reward")
	unchanged, err := accounts.GetByID(ctx, pending.AccountID)
	require.NoError(t, err)
	require.Equal(t, "inactive", unchanged.Status)
	require.False(t, unchanged.Schedulable)
	require.Empty(t, unchanged.GroupIDs)

	approved, err := contribution.Approve(ctx, input)
	require.NoError(t, err)
	require.Equal(t, service.AccountSubmissionApproved, approved.Status)
	require.NotNil(t, approved.RewardGrantedAt)
	reward, err := subscriptions.GetByID(ctx, prior.ID)
	require.NoError(t, err)
	require.True(t, reward.ExpiresAt.Equal(prior.ExpiresAt.AddDate(0, 0, 5)))
	_, err = contribution.Reject(ctx, approved.ID, user.ID, "")
	require.ErrorIs(t, err, service.ErrAccountSubmissionState)
	account, err := accounts.GetByID(ctx, approved.AccountID)
	require.NoError(t, err)
	require.True(t, account.Schedulable)
	require.Equal(t, []int64{group.ID}, account.GroupIDs)

	_, err = contribution.Approve(ctx, input)
	require.ErrorIs(t, err, service.ErrAccountSubmissionState)

	quota := 2
	_, err = contribution.UpdateTask(ctx, task.ID, &service.AccountTaskUpdateInput{MaxPerUser: &quota})
	require.NoError(t, err)
	sameKey := &service.AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: user.ID, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": account.Credentials["api_key"], "base_url": "https://api.example.com"},
	}
	_, err = contribution.Submit(ctx, sameKey)
	require.ErrorIs(t, err, service.ErrAccountSubmissionExists)
	// Legacy records have a digest of the whole credential object.
	_, err = db.ExecContext(ctx, "UPDATE account_submissions SET credential_fingerprint=$1 WHERE id=$2", strings.Repeat("f", 64), approved.ID)
	require.NoError(t, err)
	_, err = contribution.Submit(ctx, sameKey)
	require.ErrorIs(t, err, service.ErrAccountSubmissionExists)

	second, err := contribution.Submit(ctx, &service.AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: user.ID, Name: name + "-review-race",
		Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "fixture-other-account"},
	})
	require.NoError(t, err)
	reviews := make(chan error, 2)
	go func() {
		_, err := contribution.Approve(ctx, &service.ApproveInput{SubmissionID: second.ID, ReviewerID: user.ID, GrantReward: true})
		reviews <- err
	}()
	go func() {
		_, err := contribution.Reject(ctx, second.ID, user.ID, "test review")
		reviews <- err
	}()
	successes := 0
	for range 2 {
		if err := <-reviews; err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, service.ErrAccountSubmissionState)
		}
	}
	require.Equal(t, 1, successes)
	reviewed, err := repo.GetSubmissionByID(ctx, second.ID)
	require.NoError(t, err)
	require.Nil(t, reviewed.RewardGrantedAt, "a task grants one reward per user")
	var deleted, cleared bool
	err = db.QueryRowContext(ctx, "SELECT deleted_at IS NOT NULL, credentials='{}'::jsonb FROM accounts WHERE id=$1", second.AccountID).
		Scan(&deleted, &cleared)
	require.NoError(t, err)
	require.Equal(t, reviewed.Status == service.AccountSubmissionRejected, deleted)
	require.Equal(t, reviewed.Status == service.AccountSubmissionRejected, cleared)

	quota = 3
	_, err = contribution.UpdateTask(ctx, task.ID, &service.AccountTaskUpdateInput{MaxPerUser: &quota})
	require.NoError(t, err)
	removed, err := contribution.Submit(ctx, &service.AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: user.ID, Name: name + "-deleted-before-review",
		Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "fixture-deleted-account"},
	})
	require.NoError(t, err)
	require.NoError(t, admin.DeleteAccount(ctx, removed.AccountID))
	rejected, err := contribution.Reject(ctx, removed.ID, user.ID, "account was removed")
	require.NoError(t, err)
	require.Equal(t, service.AccountSubmissionRejected, rejected.Status)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT credentials='{}'::jsonb FROM accounts WHERE id=$1", removed.AccountID).Scan(&cleared))
	require.True(t, cleared)
}
