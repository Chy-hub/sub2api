package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// ---- AdminService 测试替身 ----

type contributionAdminStub struct {
	AdminService

	created      []*CreateAccountInput
	updates      []adminUpdateCall
	schedulables []adminSchedulableCall
	deleted      []int64
}

type adminUpdateCall struct {
	id    int64
	input *UpdateAccountInput
}

type adminSchedulableCall struct {
	id          int64
	schedulable bool
}

func (s *contributionAdminStub) CreateAccount(_ context.Context, input *CreateAccountInput) (*Account, error) {
	s.created = append(s.created, input)
	status := StatusActive
	schedulable := true
	if input.PendingReview {
		status = "inactive"
		schedulable = false
	}
	return &Account{
		ID:          int64(len(s.created)),
		Name:        input.Name,
		Platform:    input.Platform,
		Type:        input.Type,
		Status:      status,
		Schedulable: schedulable,
	}, nil
}

func (s *contributionAdminStub) UpdateAccount(_ context.Context, id int64, input *UpdateAccountInput) (*Account, error) {
	s.updates = append(s.updates, adminUpdateCall{id: id, input: input})
	return &Account{ID: id}, nil
}

func (s *contributionAdminStub) SetAccountSchedulable(_ context.Context, id int64, schedulable bool) (*Account, error) {
	s.schedulables = append(s.schedulables, adminSchedulableCall{id: id, schedulable: schedulable})
	return &Account{ID: id}, nil
}

func (s *contributionAdminStub) DeleteAccount(_ context.Context, id int64) error {
	s.deleted = append(s.deleted, id)
	return nil
}

func (s *contributionAdminStub) ValidateAccountGroupBindings(context.Context, []int64) error {
	return nil
}

type contributionAccountStub struct {
	AccountRepository
	admin *contributionAdminStub
}

func (s contributionAccountStub) GetByID(_ context.Context, id int64) (*Account, error) {
	if id <= 0 || id > int64(len(s.admin.created)) {
		return nil, ErrAccountNotFound
	}
	input := s.admin.created[id-1]
	return &Account{ID: id, Platform: input.Platform, Type: input.Type, Credentials: input.Credentials}, nil
}

func (s contributionAccountStub) UpdateCredentials(_ context.Context, id int64, credentials map[string]any) error {
	if id <= 0 || id > int64(len(s.admin.created)) {
		return ErrAccountNotFound
	}
	s.admin.created[id-1].Credentials = credentials
	return nil
}

func newContributionServiceForTest(admin *contributionAdminStub) (*AccountContributionService, *contributionRepoStub) {
	repo := newContributionRepoStub()
	return &AccountContributionService{
		repo:         repo,
		groupRepo:    newRewardGroupRepo(),
		accountRepo:  contributionAccountStub{admin: admin},
		adminService: admin,
	}, repo
}

func seedTask(t *testing.T, svc *AccountContributionService, mutate func(*AccountTaskCreateInput)) *AccountTask {
	t.Helper()
	in := &AccountTaskCreateInput{
		Name:               "贡献 OpenAI Key",
		Platform:           PlatformOpenAI,
		AccountTypes:       []string{AccountTypeAPIKey},
		RewardGroupID:      9,
		RewardDays:         30,
		MaxPerUser:         1,
		VerifyModels:       false,
		RejectOnVerifyFail: true,
		Enabled:            true,
	}
	if mutate != nil {
		mutate(in)
	}
	task, err := svc.CreateTask(context.Background(), in)
	require.NoError(t, err)
	return task
}

func TestSubmitCreatesInactiveAccountOutsideGroups(t *testing.T) {
	admin := &contributionAdminStub{}
	svc, repo := newContributionServiceForTest(admin)
	task := seedTask(t, svc, nil)

	sub, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID:      task.ID,
		UserID:      7,
		Name:        "我的 key",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "sk-test"},
	})
	require.NoError(t, err)
	require.Equal(t, AccountSubmissionPending, sub.Status)

	// 账号必须以不绑分组、跳过默认分组、待审状态的方式创建，
	// 否则待审账号会立刻进入公共池或被调度器看到。
	require.Len(t, admin.created, 1)
	created := admin.created[0]
	require.Empty(t, created.GroupIDs)
	require.True(t, created.SkipDefaultGroupBind)
	require.True(t, created.PendingReview, "提交的账号必须从创建起就处于待审状态")

	// 创建阶段不应再额外写状态或调度开关。
	require.Empty(t, admin.schedulables)
	require.Empty(t, admin.updates)

	require.Len(t, repo.submissions, 1)
}

func TestSubmitRejectsDisabledTask(t *testing.T) {
	svc, _ := newContributionServiceForTest(&contributionAdminStub{})
	task := seedTask(t, svc, func(in *AccountTaskCreateInput) { in.Enabled = false })

	_, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID:      task.ID,
		UserID:      7,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "sk-test"},
	})
	require.ErrorIs(t, err, ErrAccountTaskDisabled)
}

func TestSubmitRejectsPlatformMismatch(t *testing.T) {
	svc, _ := newContributionServiceForTest(&contributionAdminStub{})
	task := seedTask(t, svc, nil)

	_, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID:      task.ID,
		UserID:      7,
		Platform:    PlatformAnthropic,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "sk-test"},
	})
	require.ErrorIs(t, err, ErrAccountTaskPlatform)
}

func TestSubmitRejectsDisallowedType(t *testing.T) {
	svc, _ := newContributionServiceForTest(&contributionAdminStub{})
	task := seedTask(t, svc, nil)

	_, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID:      task.ID,
		UserID:      7,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "tok"},
	})
	require.ErrorIs(t, err, ErrAccountTaskType)
}

func TestSubmitEnforcesMaxPerUser(t *testing.T) {
	svc, _ := newContributionServiceForTest(&contributionAdminStub{})
	task := seedTask(t, svc, nil)

	creds := map[string]any{"api_key": "sk-first"}
	_, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: creds,
	})
	require.NoError(t, err)

	// 第二次提交超过上限，即使凭证不同也要拒绝。
	_, err = svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-second"},
	})
	require.ErrorIs(t, err, ErrAccountTaskQuotaExceeded)
}

func TestSubmitRejectsDuplicateCredential(t *testing.T) {
	svc, _ := newContributionServiceForTest(&contributionAdminStub{})
	task := seedTask(t, svc, func(in *AccountTaskCreateInput) { in.MaxPerUser = 5 })

	creds := map[string]any{"api_key": "sk-same"}
	_, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: creds,
	})
	require.NoError(t, err)

	// 同一个 Key 即使提交时附带不同的连接配置，也只对应一个凭证。
	_, err = svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 8, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-same", "base_url": "https://api.example.com"},
	})
	require.ErrorIs(t, err, ErrAccountSubmissionExists)
}

func TestSubmitEnforcesExpectedBaseURL(t *testing.T) {
	svc, _ := newContributionServiceForTest(&contributionAdminStub{})
	task := seedTask(t, svc, func(in *AccountTaskCreateInput) {
		in.ExpectedBaseURL = "api.llm.ustc.edu.cn"
	})

	_, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "sk-1", "base_url": "https://evil.example.com"},
	})
	require.ErrorIs(t, err, ErrAccountTaskBaseURL)

	sub, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "sk-2", "base_url": "https://api.llm.ustc.edu.cn/v1"},
	})
	require.NoError(t, err)
	require.Equal(t, AccountSubmissionPending, sub.Status)
}

func TestApproveActivatesAccountAndBindsGroups(t *testing.T) {
	admin := &contributionAdminStub{}
	svc, _ := newContributionServiceForTest(admin)
	task := seedTask(t, svc, func(in *AccountTaskCreateInput) {
		in.TargetGroupIDs = []int64{4, 5}
	})

	sub, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-1"},
	})
	require.NoError(t, err)

	admin.updates = nil
	admin.schedulables = nil
	approved, err := svc.Approve(context.Background(), &ApproveInput{
		SubmissionID: sub.ID,
		ReviewerID:   1,
		GrantReward:  false,
	})
	require.NoError(t, err)
	require.Equal(t, AccountSubmissionApproved, approved.Status)

	require.Len(t, admin.schedulables, 1)
	require.True(t, admin.schedulables[0].schedulable)

	var groupUpdate *UpdateAccountInput
	for _, call := range admin.updates {
		if call.input.GroupIDs != nil {
			groupUpdate = call.input
		}
	}
	require.NotNil(t, groupUpdate)
	require.Equal(t, []int64{4, 5}, *groupUpdate.GroupIDs)
}

func TestApproveWithoutTargetGroupsLeavesAccountUngrouped(t *testing.T) {
	admin := &contributionAdminStub{}
	svc, _ := newContributionServiceForTest(admin)
	task := seedTask(t, svc, nil)

	sub, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-1"},
	})
	require.NoError(t, err)

	admin.updates = nil
	_, err = svc.Approve(context.Background(), &ApproveInput{
		SubmissionID: sub.ID, ReviewerID: 1, GrantReward: false,
	})
	require.NoError(t, err)

	for _, call := range admin.updates {
		require.NotNil(t, call.input.GroupIDs)
		require.Empty(t, *call.input.GroupIDs, "未配置目标分组时清空账号的分组")
	}
	require.Len(t, admin.schedulables, 1)
	require.False(t, admin.schedulables[0].schedulable)
}

func TestApproveRejectsNonPendingSubmission(t *testing.T) {
	admin := &contributionAdminStub{}
	svc, repo := newContributionServiceForTest(admin)
	task := seedTask(t, svc, nil)

	sub, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-1"},
	})
	require.NoError(t, err)
	stored := repo.submissions[sub.ID]
	stored.Status = AccountSubmissionApproved

	_, err = svc.Approve(context.Background(), &ApproveInput{SubmissionID: sub.ID, ReviewerID: 1})
	require.ErrorIs(t, err, ErrAccountSubmissionState)
}

func TestRejectClearsCredentialsAndDeletesAccount(t *testing.T) {
	admin := &contributionAdminStub{}
	svc, repo := newContributionServiceForTest(admin)
	task := seedTask(t, svc, nil)

	sub, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-1"},
	})
	require.NoError(t, err)

	rejected, err := svc.Reject(context.Background(), sub.ID, 1, "凭证无效")
	require.NoError(t, err)
	require.Equal(t, AccountSubmissionRejected, rejected.Status)
	require.Equal(t, "凭证无效", rejected.ReviewNote)
	require.Equal(t, []int64{sub.AccountID}, admin.deleted)
	require.Empty(t, admin.created[0].Credentials)

	// 拒绝后该用户可再次提交（不计入配额）。
	stored := repo.submissions[sub.ID]
	require.Equal(t, AccountSubmissionRejected, stored.Status)
}

func TestRejectRejectsNonPendingSubmission(t *testing.T) {
	svc, repo := newContributionServiceForTest(&contributionAdminStub{})
	task := seedTask(t, svc, nil)

	sub, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-1"},
	})
	require.NoError(t, err)
	repo.submissions[sub.ID].Status = AccountSubmissionRejected

	_, err = svc.Reject(context.Background(), sub.ID, 1, "")
	require.ErrorIs(t, err, ErrAccountSubmissionState)
}

func TestSubmitRecordsVerificationNotRunWhenDisabled(t *testing.T) {
	svc, _ := newContributionServiceForTest(&contributionAdminStub{})
	task := seedTask(t, svc, func(in *AccountTaskCreateInput) { in.VerifyModels = false })

	sub, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-1"},
	})
	require.NoError(t, err)
	require.Equal(t, AccountVerifyNotRun, sub.VerificationStatus)
}

func TestSubmitRecordsUnsupportedModelVerification(t *testing.T) {
	svc, _ := newContributionServiceForTest(&contributionAdminStub{})
	svc.testService = &AccountTestService{httpUpstream: &httpUpstreamRecorder{}}
	task := seedTask(t, svc, func(in *AccountTaskCreateInput) {
		in.Platform = PlatformAnthropic
		in.AccountTypes = []string{AccountTypeBedrock}
		in.VerifyModels = true
	})

	sub, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: task.Platform, Type: AccountTypeBedrock,
		Credentials: map[string]any{"auth_mode": "apikey", "api_key": "fixture-key"},
	})
	require.NoError(t, err)
	require.Equal(t, AccountSubmissionPending, sub.Status)
	require.Equal(t, AccountVerifyUnsupported, sub.VerificationStatus)
}

func TestSubmitRejectsCredentialWithoutSecret(t *testing.T) {
	svc, _ := newContributionServiceForTest(&contributionAdminStub{})
	task := seedTask(t, svc, func(in *AccountTaskCreateInput) { in.VerifyModels = true })

	_, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://api.openai.com"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "api_key")
}

// 校验开关只控制是否探测上游，不能放过没有凭证的提交。
func TestSubmitRejectsEmptyCredentialsWhenVerificationDisabled(t *testing.T) {
	svc, _ := newContributionServiceForTest(&contributionAdminStub{})
	task := seedTask(t, svc, func(in *AccountTaskCreateInput) { in.VerifyModels = false })

	_, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "api_key")
}

func TestSubmitReturnsTransactionErrorWhenSubmissionRecordFails(t *testing.T) {
	admin := &contributionAdminStub{}
	svc, repo := newContributionServiceForTest(admin)
	task := seedTask(t, svc, nil)
	repo.createSubmissionErr = errors.New("duplicate key value violates unique constraint")

	_, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-1"},
	})
	require.ErrorIs(t, err, repo.createSubmissionErr)

	require.Len(t, admin.created, 1)
	require.Empty(t, admin.deleted, "the repository transaction rolls back account creation")
	require.Empty(t, repo.submissions)
}

// 授权流程提交时，账号要继承任务的调度配置；校验关闭时不能谎报 passed。
func TestSubmitAuthorizedAppliesTaskAccountConfig(t *testing.T) {
	admin := &contributionAdminStub{}
	svc, _ := newContributionServiceForTest(admin)
	rate := 0.5
	task := seedTask(t, svc, func(in *AccountTaskCreateInput) {
		in.AccountTypes = []string{AccountTypeOAuth}
		in.VerifyModels = false
		in.RateMultiplier = &rate
		in.Priority = 77
		in.Concurrency = 9
	})

	sub, err := svc.SubmitAuthorized(context.Background(), &AuthorizedSubmissionInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "at"},
		Extra: map[string]any{"email": "user@example.com"},
	})
	require.NoError(t, err)
	require.Equal(t, AccountVerifyAuthorized, sub.VerificationStatus)
	require.Len(t, admin.created, 1)
	require.NotNil(t, admin.created[0].RateMultiplier)
	require.Equal(t, rate, *admin.created[0].RateMultiplier)
	require.Equal(t, 77, admin.created[0].Priority)
	require.Equal(t, 9, admin.created[0].Concurrency)
	require.Equal(t, "user@example.com", admin.created[0].Extra["email"])
}

// 删除任务不能把它的待审提交永久卡在 pending。
func TestApproveWorksAfterTaskDeleted(t *testing.T) {
	admin := &contributionAdminStub{}
	svc, _ := newContributionServiceForTest(admin)
	task := seedTask(t, svc, nil)
	sub, err := svc.Submit(context.Background(), &AccountSubmissionCreateInput{
		TaskID: task.ID, UserID: 7, Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-1"},
	})
	require.NoError(t, err)
	require.NoError(t, svc.DeleteTask(context.Background(), task.ID))

	approved, err := svc.Approve(context.Background(), &ApproveInput{
		SubmissionID: sub.ID,
		ReviewerID:   1,
		GrantReward:  false,
	})
	require.NoError(t, err)
	require.Equal(t, AccountSubmissionApproved, approved.Status)
}

// 入组分组必须与任务平台一致，否则审核通过后账号永远调度不到。
func TestCreateTaskRejectsTargetGroupFromOtherPlatform(t *testing.T) {
	groups := newRewardGroupRepo()
	groups.groups[11] = &Group{ID: 11, Platform: PlatformGemini, Status: StatusActive}
	svc := &AccountContributionService{
		repo:         newContributionRepoStub(),
		groupRepo:    groups,
		adminService: &contributionAdminStub{},
	}

	_, err := svc.CreateTask(context.Background(), &AccountTaskCreateInput{
		Name:           "任务",
		Platform:       PlatformOpenAI,
		AccountTypes:   []string{AccountTypeAPIKey},
		TargetGroupIDs: []int64{11},
		RewardGroupID:  9,
		RewardDays:     30,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "platform")
}

// 只有 apikey / upstream 读取 base_url，给 OAuth 任务限定上游地址是无效配置。
func TestCreateTaskRejectsBaseURLForOAuthAccount(t *testing.T) {
	svc := &AccountContributionService{
		repo:      newContributionRepoStub(),
		groupRepo: newRewardGroupRepo(),
	}
	_, err := svc.CreateTask(context.Background(), &AccountTaskCreateInput{
		Name:            "任务",
		Platform:        PlatformOpenAI,
		AccountTypes:    []string{AccountTypeOAuth},
		ExpectedBaseURL: "api.example.com",
		RewardGroupID:   9,
		RewardDays:      30,
	})
	require.Error(t, err)
}

func TestValidateSubmissionCredentials(t *testing.T) {
	require.NoError(t, validateSubmissionCredentials(PlatformOpenAI, AccountTypeAPIKey, map[string]any{"api_key": "sk"}))
	require.Error(t, validateSubmissionCredentials(PlatformOpenAI, AccountTypeAPIKey, map[string]any{"access_token": "at"}))
	require.NoError(t, validateSubmissionCredentials(PlatformQoderCN, AccountTypeReverse, map[string]any{"access_token": "at"}))
	require.Error(t, validateSubmissionCredentials(PlatformQoderCN, AccountTypeReverse, map[string]any{}))
	require.NoError(t, validateSubmissionCredentials(PlatformGemini, AccountTypeServiceAccount, map[string]any{
		"service_account_json": `{"project_id":"test","client_email":"test@example.com","private_key":"fixture"}`,
	}))
	require.Error(t, validateSubmissionCredentials(PlatformGemini, AccountTypeServiceAccount, map[string]any{"service_account_json": "{}"}))
	require.NoError(t, validateSubmissionCredentials(PlatformGemini, AccountTypeServiceAccount, map[string]any{"auth_mode": "apikey", "api_key": "test"}))
	require.Error(t, validateSubmissionCredentials(PlatformAnthropic, AccountTypeServiceAccount, map[string]any{"auth_mode": "apikey", "api_key": "test"}))
	require.NoError(t, validateSubmissionCredentials(PlatformAnthropic, AccountTypeBedrock, map[string]any{
		"aws_access_key_id": "id", "aws_secret_access_key": "secret",
	}))
	require.Error(t, validateSubmissionCredentials(PlatformAnthropic, AccountTypeBedrock, map[string]any{
		"auth_mode": "apikey", "aws_access_key_id": "id", "aws_secret_access_key": "secret",
	}))
}
