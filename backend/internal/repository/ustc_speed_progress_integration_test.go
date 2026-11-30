//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestUSTCSpeedProgressPersistenceAndLeaseOwnership(t *testing.T) {
	ctx := context.Background()
	repo := NewUSTCSpeedRepository(integrationDB)
	task := service.DefaultUSTCSpeedTask()
	task.Name = "progress-" + uuid.NewString()
	require.NoError(t, repo.SaveTask(ctx, &task))
	t.Cleanup(func() { require.NoError(t, repo.DeleteTask(context.Background(), task.ID)) })
	claimed, err := repo.ClaimTask(ctx, task.ID, "owner", time.Minute, true, task.Revision)
	require.NoError(t, err)
	require.True(t, claimed)
	got, err := repo.GetTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "preparing", got.Progress.State)
	require.NotNil(t, got.LeaseUntil)
	progress := &service.USTCSpeedTaskProgress{RunID: "owner", State: "running", Total: 3, Completed: 1, Successful: 1, StartedAt: time.Now(), UpdatedAt: time.Now(), Active: []service.USTCSpeedActiveProbe{{AccountID: 7, Model: "model", Phase: "requesting", StartedAt: time.Now()}}}
	require.NoError(t, repo.UpdateTaskProgress(ctx, task.ID, "wrong-owner", progress))
	got, err = repo.GetTask(ctx, task.ID)
	require.NoError(t, err)
	require.Zero(t, got.Progress.Completed)
	require.NoError(t, repo.UpdateTaskProgress(ctx, task.ID, "owner", progress))
	// Editing a configuration must neither erase nor accept forged progress.
	task.Progress = &service.USTCSpeedTaskProgress{RunID: "forged", Completed: 999}
	require.NoError(t, repo.SaveTask(ctx, &task))
	require.Equal(t, 1, task.Progress.Completed)
	require.Equal(t, "owner", task.Progress.RunID)
	require.Len(t, task.Progress.Active, 1)
	require.NoError(t, repo.FinishTask(ctx, task.ID, "owner", time.Now(), "completed", ""))
	got, err = repo.GetTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", got.Progress.State, "ordinary edits preserve the active run snapshot")
	require.Empty(t, got.Progress.Reason)
	require.Empty(t, got.Progress.Active)
	require.NotNil(t, got.Progress.FinishedAt)
	require.Nil(t, got.LeaseUntil)
	require.NoError(t, repo.UpdateTaskProgress(ctx, task.ID, "owner", progress))
	got, err = repo.GetTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", got.Progress.State, "late heartbeats cannot resurrect finished runs")
	claimed, err = repo.ClaimTask(ctx, task.ID, "new-owner", time.Minute, true, task.Revision)
	require.NoError(t, err)
	require.True(t, claimed)
	require.NoError(t, repo.UpdateTaskProgress(ctx, task.ID, "owner", progress))
	got, err = repo.GetTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "new-owner", got.Progress.RunID)
	require.Zero(t, got.Progress.Completed)
}

func TestUSTCSpeedRecoveryReclaimsExpiredLeaseAndKeepsLiveOwner(t *testing.T) {
	ctx := context.Background()
	repo := NewUSTCSpeedRepository(integrationDB)
	active, expired := service.DefaultUSTCSpeedTask(), service.DefaultUSTCSpeedTask()
	for _, task := range []*service.USTCSpeedTask{&active, &expired} {
		task.Name = "recovery-" + uuid.NewString()
		require.NoError(t, repo.SaveTask(ctx, task))
		t.Cleanup(func() { require.NoError(t, repo.DeleteTask(ctx, task.ID)) })
	}
	ok, err := repo.ClaimTask(ctx, active.ID, "live", 5*time.Second, true, active.Revision)
	require.NoError(t, err)
	require.True(t, ok)
	initial, err := repo.GetTask(ctx, active.ID)
	require.NoError(t, err)
	require.NoError(t, repo.UpdateTaskProgress(ctx, active.ID, "live", initial.Progress))

	ok, err = repo.ClaimTask(ctx, expired.ID, "abandoned", -time.Second, true, expired.Revision)
	require.NoError(t, err)
	require.True(t, ok)
	count, err := repo.ReleaseOrphanTasks(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)

	current, err := repo.GetTask(ctx, active.ID)
	require.NoError(t, err)
	require.Equal(t, "live", current.LeaseOwner)
	require.True(t, current.LeaseUntil.After(*initial.LeaseUntil))
	abandoned, err := repo.GetTask(ctx, expired.ID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", abandoned.LastStatus)
	require.Equal(t, "lease_expired", abandoned.Progress.Reason)
	require.Nil(t, abandoned.LeaseUntil)
}
