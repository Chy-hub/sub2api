package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
)

// 账号贡献任务相关错误。
var (
	ErrAccountTaskNotFound       = infraerrors.NotFound("ACCOUNT_TASK_NOT_FOUND", "account task not found")
	ErrAccountTaskDisabled       = infraerrors.BadRequest("ACCOUNT_TASK_DISABLED", "account task is disabled")
	ErrAccountTaskPlatform       = infraerrors.BadRequest("ACCOUNT_TASK_PLATFORM_MISMATCH", "account platform does not match the task")
	ErrAccountTaskType           = infraerrors.BadRequest("ACCOUNT_TASK_TYPE_MISMATCH", "account type is not allowed by the task")
	ErrAccountTaskBaseURL        = infraerrors.BadRequest("ACCOUNT_TASK_BASE_URL_MISMATCH", "base_url does not match the task requirement")
	ErrAccountTaskQuotaExceeded  = infraerrors.BadRequest("ACCOUNT_TASK_QUOTA_EXCEEDED", "submission limit reached for this task")
	ErrAccountSubmissionExists   = infraerrors.Conflict("ACCOUNT_SUBMISSION_EXISTS", "this credential has already been submitted")
	ErrAccountSubmissionNotFound = infraerrors.NotFound("ACCOUNT_SUBMISSION_NOT_FOUND", "account submission not found")
	ErrAccountSubmissionState    = infraerrors.Conflict("ACCOUNT_SUBMISSION_STATE_INVALID", "account submission is not in a reviewable state")
	ErrAccountTaskRewardGroup    = infraerrors.BadRequest("ACCOUNT_TASK_REWARD_GROUP_INVALID", "reward group must be an active subscription group")
	ErrAccountTaskVerifyFailed   = infraerrors.BadRequest("ACCOUNT_TASK_VERIFY_FAILED", "credential verification failed")
	ErrAccountTaskChanged        = infraerrors.Conflict("ACCOUNT_TASK_CHANGED", "account task changed during submission; please retry")
)

// AccountDeliveryStatus 表示提交记录状态。
const (
	AccountSubmissionPending  = "pending"
	AccountSubmissionApproved = "approved"
	AccountSubmissionRejected = "rejected"
)

// 校验状态。
const (
	AccountVerifyNotRun      = "not_run"
	AccountVerifyAuthorized  = "authorized"
	AccountVerifyPassed      = "passed"
	AccountVerifyFailed      = "failed"
	AccountVerifyUnsupported = "unsupported"
)

// AccountTask 是管理员发布的账号贡献任务。
type AccountTask struct {
	ID                 int64
	Name               string
	Description        string
	Enabled            bool
	Platform           string
	AccountTypes       []string
	TargetGroupIDs     []int64
	RewardGroupID      int64
	RewardDays         int
	MaxPerUser         int
	ExpectedBaseURL    string
	VerifyModels       bool
	RejectOnVerifyFail bool
	Priority           int
	Concurrency        int
	RateMultiplier     *float64
	SortOrder          int
	CreatedAt          time.Time
	UpdatedAt          time.Time
	DeletedAt          *time.Time
}

// AccountSubmission 是一条用户提交记录。
type AccountSubmission struct {
	ID                    int64
	TaskID                int64
	UserID                int64
	AccountID             int64
	Status                string
	VerificationStatus    string
	VerificationError     string
	ModelCount            int
	CredentialFingerprint string
	ReviewedBy            *int64
	ReviewedAt            *time.Time
	ReviewNote            string
	RewardSubscriptionID  *int64
	RewardGrantedAt       *time.Time
	ReviewConfig          AccountContributionReviewConfig
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// AccountContributionReviewConfig preserves the terms shown at submission time.
type AccountContributionReviewConfig struct {
	TargetGroupIDs []int64 `json:"target_group_ids"`
	RewardGroupID  int64   `json:"reward_group_id"`
	RewardDays     int     `json:"reward_days"`
}

// AccountContributionRepository 持久化任务与提交记录。
type AccountContributionRepository interface {
	WithUserTaskLock(ctx context.Context, taskID, userID int64, run func(context.Context) error) error
	CreateTask(ctx context.Context, task *AccountTask) error
	UpdateTask(ctx context.Context, task *AccountTask) error
	GetTaskByID(ctx context.Context, id int64) (*AccountTask, error)
	// GetTaskByIDIncludingDeleted 供审核路径使用：任务软删除后，其待审提交仍要能走完审核。
	GetTaskByIDIncludingDeleted(ctx context.Context, id int64) (*AccountTask, error)
	ListTasks(ctx context.Context, enabledOnly bool) ([]*AccountTask, error)
	DeleteTask(ctx context.Context, id int64) error

	CreateSubmission(ctx context.Context, sub *AccountSubmission) error
	UpdateSubmission(ctx context.Context, sub *AccountSubmission) error
	// UpdateSubmissionIfStatus 只在当前状态等于 fromStatus 时更新，用于原子审核。
	UpdateSubmissionIfStatus(ctx context.Context, sub *AccountSubmission, fromStatus string) (bool, error)
	GetSubmissionByID(ctx context.Context, id int64) (*AccountSubmission, error)
	ListSubmissionsByUser(ctx context.Context, userID int64) ([]*AccountSubmission, error)
	ListPendingSubmissions(ctx context.Context, taskID int64) ([]*AccountSubmission, error)
	CountUserSubmissions(ctx context.Context, taskID, userID int64) (int, error)
	FindActiveByFingerprint(ctx context.Context, fingerprint string) (*AccountSubmission, error)
	HasActiveAPIKey(ctx context.Context, platform, keyDigest string) (bool, error)
	ClearDeletedAccountCredentials(ctx context.Context, accountID int64) error
	HasUserReward(ctx context.Context, taskID, userID int64) (bool, error)
	UnapprovedAccountIDs(ctx context.Context, accountIDs []int64) (map[int64]struct{}, error)
}

// AccountTaskCreateInput 创建任务输入。
type AccountTaskCreateInput struct {
	Name               string
	Description        string
	Platform           string
	AccountTypes       []string
	TargetGroupIDs     []int64
	RewardGroupID      int64
	RewardDays         int
	MaxPerUser         int
	ExpectedBaseURL    string
	VerifyModels       bool
	RejectOnVerifyFail bool
	Priority           int
	Concurrency        int
	RateMultiplier     *float64
	SortOrder          int
	Enabled            bool
}

// AccountTaskUpdateInput 更新任务输入；nil 表示不修改。
type AccountTaskUpdateInput struct {
	Name                *string
	Description         *string
	Platform            *string
	AccountTypes        *[]string
	TargetGroupIDs      *[]int64
	RewardGroupID       *int64
	RewardDays          *int
	MaxPerUser          *int
	ExpectedBaseURL     *string
	VerifyModels        *bool
	RejectOnVerifyFail  *bool
	Priority            *int
	Concurrency         *int
	RateMultiplier      *float64
	ClearRateMultiplier bool
	SortOrder           *int
	Enabled             *bool
}

// AccountSubmissionCreateInput 用户提交输入。
type AccountSubmissionCreateInput struct {
	TaskID      int64
	UserID      int64
	Name        string
	Platform    string
	Type        string
	Credentials map[string]any
}

// AccountContributionService 负责任务的增删改查、提交校验与审核发放。
type AccountContributionService struct {
	repo            AccountContributionRepository
	groupRepo       GroupRepository
	accountRepo     AccountRepository
	adminService    AdminService
	subscriptionSvc *SubscriptionService
	testService     *AccountTestService
	cfg             *config.Config
}

// NewAccountContributionService 构造服务。
func NewAccountContributionService(
	repo AccountContributionRepository,
	groupRepo GroupRepository,
	accountRepo AccountRepository,
	adminService AdminService,
	subscriptionSvc *SubscriptionService,
	testService *AccountTestService,
	cfg *config.Config,
) *AccountContributionService {
	return &AccountContributionService{
		repo:            repo,
		groupRepo:       groupRepo,
		accountRepo:     accountRepo,
		adminService:    adminService,
		subscriptionSvc: subscriptionSvc,
		testService:     testService,
		cfg:             cfg,
	}
}

// ---------- 任务管理 ----------

// AllowedAccountTypesForPlatform 返回该平台允许的账号类型。
// 与 buildAccountForCreate 的硬约束保持一致，供任务配置在下发前就拦截
// 必然创建失败的组合（例如 Qoder CN 只能收 reverse 账号）。
func AllowedAccountTypesForPlatform(platform string) []string {
	trimmed := strings.TrimSpace(platform)
	if trimmed == "" {
		return nil
	}
	// 未知平台返回 nil，让调用方按「不支持」处理；
	// 否则拼错平台名会落到普通分支被静默放行。
	if !domain.IsConcretePlatform(trimmed) {
		return nil
	}
	if IsReversePlatform(trimmed) {
		return []string{AccountTypeReverse}
	}
	if trimmed == PlatformTypeSafe || trimmed == PlatformOllamaCloud {
		return []string{AccountTypeAPIKey}
	}
	// 密钥类账号所有平台都成立。
	types := []string{AccountTypeAPIKey, AccountTypeUpstream}
	// OAuth 只在真正实现了授权流程的平台开放。把 oauth 发给没有对应流程的
	// 平台，用户会看到一个永远走不通的「开始授权」按钮。
	switch trimmed {
	case PlatformOpenAI, PlatformGemini, PlatformAntigravity, PlatformGrok, PlatformAnthropic:
		types = append(types, AccountTypeOAuth)
	}
	// setup-token 是 Anthropic 的推理专用长令牌；Bedrock 也只在 Anthropic 成立。
	if trimmed == PlatformAnthropic {
		types = append(types, AccountTypeSetupToken, AccountTypeBedrock)
	}
	// Vertex 服务账号：Gemini 与 Anthropic 都支持。
	if trimmed == PlatformGemini || trimmed == PlatformAnthropic {
		types = append(types, AccountTypeServiceAccount)
	}
	return types
}

// accountTypeUsesBaseURL 报告账号类型是否真的会读取 credentials.base_url。
// OAuth / 反代 / 服务账号 / Bedrock 的上游地址由适配器决定，任务限定地址对它们没有意义。
func accountTypeUsesBaseURL(accountType string) bool {
	return accountType == AccountTypeAPIKey || accountType == AccountTypeUpstream
}

// validatePlatformAccountTypes 校验任务声明的账号类型都能在该平台成立。
func validatePlatformAccountTypes(platform string, types []string) error {
	allowed := AllowedAccountTypesForPlatform(platform)
	if len(allowed) == 0 {
		return infraerrors.BadRequest("ACCOUNT_TASK_PLATFORM_INVALID", "unknown platform")
	}
	for _, accountType := range types {
		if !slices.Contains(allowed, accountType) {
			return infraerrors.BadRequest("ACCOUNT_TASK_TYPE_UNSUPPORTED",
				fmt.Sprintf("account type %q is not supported on platform %q", accountType, platform))
		}
	}
	return nil
}

const accountTaskMaxNameRunes = 100

// accountContributionProbeTimeout 限制提交时的凭证探测耗时。
// 这是同步请求，超时过长会拖住用户提交接口。
const accountContributionProbeTimeout = 15 * time.Second

func validateAccountTaskInput(in *AccountTaskCreateInput) error {
	if strings.TrimSpace(in.Name) == "" {
		return infraerrors.BadRequest("ACCOUNT_TASK_NAME_REQUIRED", "task name is required")
	}
	if len([]rune(in.Name)) > accountTaskMaxNameRunes {
		return infraerrors.BadRequest("ACCOUNT_TASK_NAME_TOO_LONG", "task name is too long")
	}
	if strings.TrimSpace(in.Platform) == "" {
		return infraerrors.BadRequest("ACCOUNT_TASK_PLATFORM_REQUIRED", "task platform is required")
	}
	if len(in.AccountTypes) == 0 {
		return infraerrors.BadRequest("ACCOUNT_TASK_TYPES_REQUIRED", "at least one account type is required")
	}
	if in.RewardGroupID <= 0 {
		return infraerrors.BadRequest("ACCOUNT_TASK_REWARD_GROUP_REQUIRED", "reward group is required")
	}
	if err := validateContributionRewardDays(in.RewardDays); err != nil {
		return err
	}
	if err := validateContributionRateMultiplier(in.RateMultiplier); err != nil {
		return err
	}
	if in.MaxPerUser <= 0 {
		in.MaxPerUser = 1
	}
	if in.Concurrency <= 0 {
		in.Concurrency = 3
	}
	if in.Priority <= 0 {
		in.Priority = 50
	}
	if err := validatePlatformAccountTypes(in.Platform, in.AccountTypes); err != nil {
		return err
	}
	if err := validateExpectedBaseURLConfig(in.ExpectedBaseURL, in.AccountTypes); err != nil {
		return err
	}
	return nil
}

func validateContributionRewardDays(days int) error {
	if days < 1 || days > MaxValidityDays {
		return infraerrors.BadRequest("ACCOUNT_TASK_REWARD_DAYS_INVALID",
			fmt.Sprintf("reward days must be between 1 and %d", MaxValidityDays))
	}
	return nil
}

func validateContributionRateMultiplier(value *float64) error {
	if value != nil && (*value < 0 || math.IsNaN(*value) || math.IsInf(*value, 0) || *value > 999999.9999) {
		return infraerrors.BadRequest("ACCOUNT_TASK_RATE_MULTIPLIER_INVALID", "rate multiplier must be between 0 and 999999.9999")
	}
	return nil
}

// validateExpectedBaseURLConfig 校验任务限定上游的配置。
// 只有 apikey / upstream 会读取 base_url，给 OAuth / 服务账号 / Bedrock 配置
// 限定地址既不会生效，又会在提交时把用户挡在门外。
func validateExpectedBaseURLConfig(expectedBaseURL string, accountTypes []string) error {
	if strings.TrimSpace(expectedBaseURL) == "" {
		return nil
	}
	if _, err := ValidateExpectedBaseURL(expectedBaseURL); err != nil {
		return infraerrors.BadRequest("ACCOUNT_TASK_BASE_URL_INVALID", "expected_base_url is not a valid URL host")
	}
	for _, accountType := range accountTypes {
		if !accountTypeUsesBaseURL(accountType) {
			return infraerrors.BadRequest("ACCOUNT_TASK_BASE_URL_TYPE_CONFLICT",
				fmt.Sprintf("expected_base_url only applies to apikey/upstream accounts, got %q", accountType))
		}
	}
	return nil
}

// validateRewardGroup 奖励分组必须是活跃的订阅型分组，否则发放订阅会直接失败。
func (s *AccountContributionService) validateRewardGroup(ctx context.Context, groupID int64) error {
	group, err := s.groupRepo.GetByID(ctx, groupID)
	if err != nil {
		return ErrAccountTaskRewardGroup
	}
	if group == nil || !group.IsActive() || !group.IsSubscriptionType() {
		return ErrAccountTaskRewardGroup
	}
	return nil
}

// validateTargetGroups 校验账号入组分组与任务平台一致。
// ValidateAccountGroupBindings 只处理 simple mode 的 composite 约束，不校验平台；
// 任务与分组平台不一致时，审核通过会把账号绑进一个永远调度不到的分组。
func (s *AccountContributionService) validateTargetGroups(ctx context.Context, platform string, groupIDs []int64) error {
	for _, groupID := range groupIDs {
		group, err := s.groupRepo.GetByID(ctx, groupID)
		if err != nil || group == nil {
			return infraerrors.BadRequest("ACCOUNT_TASK_TARGET_GROUP_INVALID",
				fmt.Sprintf("target group %d not found", groupID))
		}
		if group.Platform != platform && group.Platform != domain.PlatformComposite {
			return infraerrors.BadRequest("ACCOUNT_TASK_TARGET_GROUP_PLATFORM",
				fmt.Sprintf("target group %d belongs to platform %q, not %q", groupID, group.Platform, platform))
		}
	}
	return nil
}

// CreateTask 创建任务。
func (s *AccountContributionService) CreateTask(ctx context.Context, in *AccountTaskCreateInput) (*AccountTask, error) {
	if err := validateAccountTaskInput(in); err != nil {
		return nil, err
	}
	if err := s.validateRewardGroup(ctx, in.RewardGroupID); err != nil {
		return nil, err
	}
	if len(in.TargetGroupIDs) > 0 {
		if err := s.adminService.ValidateAccountGroupBindings(ctx, in.TargetGroupIDs); err != nil {
			return nil, err
		}
		if err := s.validateTargetGroups(ctx, strings.TrimSpace(in.Platform), in.TargetGroupIDs); err != nil {
			return nil, err
		}
	}
	expectedBaseURL, err := ValidateExpectedBaseURL(in.ExpectedBaseURL)
	if err != nil {
		return nil, infraerrors.BadRequest("ACCOUNT_TASK_BASE_URL_INVALID", "expected_base_url is not a valid URL host")
	}
	task := &AccountTask{
		Name:               strings.TrimSpace(in.Name),
		Description:        in.Description,
		Enabled:            in.Enabled,
		Platform:           strings.TrimSpace(in.Platform),
		AccountTypes:       normalizeStringList(in.AccountTypes),
		TargetGroupIDs:     normalizeInt64List(in.TargetGroupIDs),
		RewardGroupID:      in.RewardGroupID,
		RewardDays:         in.RewardDays,
		MaxPerUser:         in.MaxPerUser,
		ExpectedBaseURL:    expectedBaseURL,
		VerifyModels:       in.VerifyModels,
		RejectOnVerifyFail: in.RejectOnVerifyFail,
		Priority:           in.Priority,
		Concurrency:        in.Concurrency,
		RateMultiplier:     in.RateMultiplier,
		SortOrder:          in.SortOrder,
	}
	if err := s.repo.CreateTask(ctx, task); err != nil {
		return nil, err
	}
	return task, nil
}

// UpdateTask 更新任务。
func (s *AccountContributionService) UpdateTask(ctx context.Context, id int64, in *AccountTaskUpdateInput) (*AccountTask, error) {
	task, err := s.repo.GetTaskByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, ErrAccountTaskNotFound
	}
	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" {
			return nil, infraerrors.BadRequest("ACCOUNT_TASK_NAME_REQUIRED", "task name is required")
		}
		if len([]rune(trimmed)) > accountTaskMaxNameRunes {
			return nil, infraerrors.BadRequest("ACCOUNT_TASK_NAME_TOO_LONG", "task name is too long")
		}
		task.Name = trimmed
	}
	if in.Description != nil {
		task.Description = *in.Description
	}
	if in.Platform != nil {
		if strings.TrimSpace(*in.Platform) == "" {
			return nil, infraerrors.BadRequest("ACCOUNT_TASK_PLATFORM_REQUIRED", "task platform is required")
		}
		task.Platform = strings.TrimSpace(*in.Platform)
	}
	if in.AccountTypes != nil {
		if len(*in.AccountTypes) == 0 {
			return nil, infraerrors.BadRequest("ACCOUNT_TASK_TYPES_REQUIRED", "at least one account type is required")
		}
		task.AccountTypes = normalizeStringList(*in.AccountTypes)
	}
	if in.TargetGroupIDs != nil {
		if len(*in.TargetGroupIDs) > 0 {
			if err := s.adminService.ValidateAccountGroupBindings(ctx, *in.TargetGroupIDs); err != nil {
				return nil, err
			}
		}
		task.TargetGroupIDs = normalizeInt64List(*in.TargetGroupIDs)
	}
	if in.RewardGroupID != nil {
		if err := s.validateRewardGroup(ctx, *in.RewardGroupID); err != nil {
			return nil, err
		}
		task.RewardGroupID = *in.RewardGroupID
	}
	if in.RewardDays != nil {
		if err := validateContributionRewardDays(*in.RewardDays); err != nil {
			return nil, err
		}
		task.RewardDays = *in.RewardDays
	}
	if in.MaxPerUser != nil {
		if *in.MaxPerUser <= 0 {
			return nil, infraerrors.BadRequest("ACCOUNT_TASK_MAX_PER_USER_INVALID", "max submissions per user must be positive")
		}
		task.MaxPerUser = *in.MaxPerUser
	}
	if in.ExpectedBaseURL != nil {
		normalized, err := ValidateExpectedBaseURL(*in.ExpectedBaseURL)
		if err != nil {
			return nil, infraerrors.BadRequest("ACCOUNT_TASK_BASE_URL_INVALID", "expected_base_url is not a valid URL host")
		}
		task.ExpectedBaseURL = normalized
	}
	if in.VerifyModels != nil {
		task.VerifyModels = *in.VerifyModels
	}
	if in.RejectOnVerifyFail != nil {
		task.RejectOnVerifyFail = *in.RejectOnVerifyFail
	}
	if in.Priority != nil {
		if *in.Priority <= 0 {
			return nil, infraerrors.BadRequest("ACCOUNT_TASK_PRIORITY_INVALID", "priority must be positive")
		}
		task.Priority = *in.Priority
	}
	if in.Concurrency != nil {
		if *in.Concurrency <= 0 {
			return nil, infraerrors.BadRequest("ACCOUNT_TASK_CONCURRENCY_INVALID", "concurrency must be positive")
		}
		task.Concurrency = *in.Concurrency
	}
	if in.ClearRateMultiplier {
		task.RateMultiplier = nil
	} else if in.RateMultiplier != nil {
		if err := validateContributionRateMultiplier(in.RateMultiplier); err != nil {
			return nil, err
		}
		task.RateMultiplier = in.RateMultiplier
	}
	if in.SortOrder != nil {
		task.SortOrder = *in.SortOrder
	}
	if in.Enabled != nil {
		task.Enabled = *in.Enabled
	}
	// 平台和账号类型可以分开更新，所以必须按最终组合再校验一次：
	// 只改平台不改类型时，原类型可能在新平台上不成立。
	if err := validatePlatformAccountTypes(task.Platform, task.AccountTypes); err != nil {
		return nil, err
	}
	if err := validateExpectedBaseURLConfig(task.ExpectedBaseURL, task.AccountTypes); err != nil {
		return nil, err
	}
	// 同理：只改平台不改分组时，原分组可能已经不属于新平台。
	if err := s.validateTargetGroups(ctx, task.Platform, task.TargetGroupIDs); err != nil {
		return nil, err
	}
	if err := s.repo.UpdateTask(ctx, task); err != nil {
		return nil, err
	}
	return task, nil
}

// ListTasks 列出任务。
func (s *AccountContributionService) ListTasks(ctx context.Context, enabledOnly bool) ([]*AccountTask, error) {
	return s.repo.ListTasks(ctx, enabledOnly)
}

// GetTask 读取单个任务。
func (s *AccountContributionService) GetTask(ctx context.Context, id int64) (*AccountTask, error) {
	task, err := s.repo.GetTaskByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, ErrAccountTaskNotFound
	}
	return task, nil
}

// GetTaskForSubmission checks eligibility before starting or completing authorization.
func (s *AccountContributionService) GetTaskForSubmission(ctx context.Context, id, userID int64) (*AccountTask, error) {
	task, err := s.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if !task.Enabled {
		return nil, ErrAccountTaskDisabled
	}
	if err := s.checkSubmissionLimit(ctx, task, userID); err != nil {
		return nil, err
	}
	return task, nil
}

func (s *AccountContributionService) checkSubmissionLimit(ctx context.Context, task *AccountTask, userID int64) error {
	count, err := s.repo.CountUserSubmissions(ctx, task.ID, userID)
	if err != nil {
		return err
	}
	if count >= task.MaxPerUser {
		return ErrAccountTaskQuotaExceeded
	}
	return nil
}

// DeleteTask 软删除任务。
func (s *AccountContributionService) DeleteTask(ctx context.Context, id int64) error {
	if _, err := s.GetTask(ctx, id); err != nil {
		return err
	}
	return s.repo.DeleteTask(ctx, id)
}

// ---------- 用户提交 ----------

// Submit 校验并落库一条提交。账号以 inactive 创建，审核通过后才激活。
func (s *AccountContributionService) Submit(ctx context.Context, in *AccountSubmissionCreateInput) (*AccountSubmission, error) {
	task, err := s.repo.GetTaskByID(ctx, in.TaskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, ErrAccountTaskNotFound
	}
	if !task.Enabled {
		return nil, ErrAccountTaskDisabled
	}
	if strings.TrimSpace(in.Platform) != task.Platform {
		return nil, ErrAccountTaskPlatform
	}
	if !slices.Contains(task.AccountTypes, in.Type) {
		return nil, ErrAccountTaskType
	}
	// 纵深防御：任务配置可能来自历史数据，提交时按平台规则再确认一次，
	// 避免把平台根本不支持的账号类型建出来。
	if err := validatePlatformAccountTypes(in.Platform, []string{in.Type}); err != nil {
		return nil, ErrAccountTaskType
	}
	// 凭证完整性是硬约束，不受任务校验开关影响：没有密钥的提交没有任何意义。
	if err := validateSubmissionCredentials(task.Platform, in.Type, in.Credentials); err != nil {
		return nil, infraerrors.BadRequest("ACCOUNT_SUBMISSION_CREDENTIALS_INVALID", err.Error())
	}
	// 任务锁定了上游时，用户不需要（也不应该）自己填 base_url：
	// 由服务端补全，用户只提供凭证本身。这既省掉一个必然填错的输入，
	// 也保证地址一定落在任务限定的主机上。
	// 只有 apikey / upstream 会读取 base_url，其余类型跳过地址约束。
	credentials := in.Credentials
	if accountTypeUsesBaseURL(in.Type) {
		credentials = s.applyExpectedBaseURL(task, credentials)
		if err := s.checkExpectedBaseURL(task, credentials); err != nil {
			return nil, err
		}
	}

	if err := s.checkSubmissionLimit(ctx, task, in.UserID); err != nil {
		return nil, err
	}

	fingerprint, err := s.checkDuplicateCredential(ctx, task.Platform, in.Type, credentials)
	if err != nil {
		return nil, err
	}

	createInput := &CreateAccountInput{
		Name:                  buildSubmittedAccountName(task, in),
		Platform:              task.Platform,
		Type:                  in.Type,
		Credentials:           credentials,
		Extra:                 map[string]any{},
		Concurrency:           task.Concurrency,
		Priority:              task.Priority,
		RateMultiplier:        task.RateMultiplier,
		GroupIDs:              nil,
		SkipDefaultGroupBind:  true,
		SkipMixedChannelCheck: true,
		// 待审账号必须从创建起就不可调度：先建活跃账号再冻结之间存在窗口。
		PendingReview: true,
	}
	verifyStatus, verifyErr, modelCount := s.verifyCredential(ctx, task, createInput)
	if verifyStatus == AccountVerifyFailed && task.RejectOnVerifyFail {
		return nil, fmt.Errorf("%w: %s", ErrAccountTaskVerifyFailed, verifyErr)
	}
	return s.createPendingSubmission(ctx, task, createInput, &AccountSubmission{
		TaskID:                task.ID,
		UserID:                in.UserID,
		Status:                AccountSubmissionPending,
		VerificationStatus:    verifyStatus,
		VerificationError:     verifyErr,
		ModelCount:            modelCount,
		CredentialFingerprint: fingerprint,
	})
}

// AuthorizedSubmissionInput 是走完授权流程后的提交输入。
// 凭证已经由 OAuth 兑换或设备授权拿到，不再需要用户填写。
type AuthorizedSubmissionInput struct {
	TaskID        int64
	TaskUpdatedAt time.Time
	UserID        int64
	Name          string
	Platform      string
	Type          string
	Credentials   map[string]any
	// Extra 是管理端创建账号时同样会写入的账号元数据（邮箱、计划、org 等）。
	Extra map[string]any
}

// SubmitAuthorized 登记一次授权完成的提交。
//
// 授权成功和实时模型列表校验是两个不同的结果。
func (s *AccountContributionService) SubmitAuthorized(ctx context.Context, in *AuthorizedSubmissionInput) (*AccountSubmission, error) {
	task, err := s.repo.GetTaskByID(ctx, in.TaskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, ErrAccountTaskNotFound
	}
	if !task.Enabled {
		return nil, ErrAccountTaskDisabled
	}
	if !in.TaskUpdatedAt.IsZero() && !task.UpdatedAt.Equal(in.TaskUpdatedAt) {
		return nil, ErrAccountTaskChanged
	}
	if strings.TrimSpace(in.Platform) != task.Platform {
		return nil, ErrAccountTaskPlatform
	}
	if !slices.Contains(task.AccountTypes, in.Type) {
		return nil, ErrAccountTaskType
	}
	if err := validatePlatformAccountTypes(task.Platform, []string{in.Type}); err != nil {
		return nil, ErrAccountTaskType
	}
	if err := validateSubmissionCredentials(task.Platform, in.Type, in.Credentials); err != nil {
		return nil, infraerrors.BadRequest("ACCOUNT_SUBMISSION_CREDENTIALS_INVALID", err.Error())
	}

	if err := s.checkSubmissionLimit(ctx, task, in.UserID); err != nil {
		return nil, err
	}

	fingerprint, err := s.checkDuplicateCredential(ctx, task.Platform, in.Type, in.Credentials)
	if err != nil {
		return nil, err
	}

	extra := in.Extra
	if extra == nil {
		extra = map[string]any{}
	}
	createInput := &CreateAccountInput{
		Name:                  buildSubmittedAccountNameFor(task, in.Name),
		Platform:              task.Platform,
		Type:                  in.Type,
		Credentials:           in.Credentials,
		Extra:                 extra,
		Concurrency:           task.Concurrency,
		Priority:              task.Priority,
		RateMultiplier:        task.RateMultiplier,
		SkipDefaultGroupBind:  true,
		SkipMixedChannelCheck: true,
		PendingReview:         true,
	}
	verificationStatus, verifyErr, modelCount := s.verifyCredential(ctx, task, createInput)
	if verificationStatus == AccountVerifyFailed && task.RejectOnVerifyFail {
		return nil, fmt.Errorf("%w: %s", ErrAccountTaskVerifyFailed, verifyErr)
	}
	if verificationStatus == AccountVerifyNotRun {
		verificationStatus = AccountVerifyAuthorized
	}
	return s.createPendingSubmission(ctx, task, createInput, &AccountSubmission{
		TaskID:                task.ID,
		UserID:                in.UserID,
		Status:                AccountSubmissionPending,
		VerificationStatus:    verificationStatus,
		VerificationError:     verifyErr,
		ModelCount:            modelCount,
		CredentialFingerprint: fingerprint,
	})
}

func (s *AccountContributionService) checkDuplicateCredential(ctx context.Context, platform, accountType string, credentials map[string]any) (string, error) {
	fingerprint := credentialFingerprint(platform, accountType, credentials)
	for _, candidate := range normalizeStringList([]string{fingerprint, legacyCredentialFingerprint(platform, accountType, credentials)}) {
		existing, err := s.repo.FindActiveByFingerprint(ctx, candidate)
		if err != nil {
			return "", err
		}
		if existing != nil {
			return "", ErrAccountSubmissionExists
		}
	}
	// Older submissions hashed the entire credential object. Match their stored
	// API keys as well so the fingerprint change preserves deduplication.
	if digest := contributionAPIKeyDigest(accountType, credentials); digest != "" {
		exists, err := s.repo.HasActiveAPIKey(ctx, platform, digest)
		if err != nil {
			return "", err
		}
		if exists {
			return "", ErrAccountSubmissionExists
		}
	}
	return fingerprint, nil
}

func (s *AccountContributionService) createPendingSubmission(
	ctx context.Context,
	task *AccountTask,
	createInput *CreateAccountInput,
	sub *AccountSubmission,
) (*AccountSubmission, error) {
	err := s.repo.WithUserTaskLock(ctx, sub.TaskID, sub.UserID, func(txCtx context.Context) error {
		current, err := s.repo.GetTaskByID(txCtx, sub.TaskID)
		if err != nil {
			return err
		}
		if current == nil || !current.Enabled {
			return ErrAccountTaskDisabled
		}
		if !current.UpdatedAt.Equal(task.UpdatedAt) {
			return ErrAccountTaskChanged
		}
		if err := s.checkSubmissionLimit(txCtx, current, sub.UserID); err != nil {
			return err
		}
		account, err := s.adminService.CreateAccount(txCtx, createInput)
		if err != nil {
			return err
		}
		sub.AccountID = account.ID
		sub.ReviewConfig = AccountContributionReviewConfig{
			TargetGroupIDs: slices.Clone(current.TargetGroupIDs),
			RewardGroupID:  current.RewardGroupID,
			RewardDays:     current.RewardDays,
		}
		if err := s.repo.CreateSubmission(txCtx, sub); err != nil {
			return err
		}
		s.publishContributionAccountAfterCommit(txCtx, account.ID, false)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sub, nil
}

// buildSubmittedAccountNameFor 用于授权流程：用户没给名字时用任务名兜底。
func buildSubmittedAccountNameFor(task *AccountTask, name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		trimmed = fmt.Sprintf("%s - submission", task.Name)
	}
	if runes := []rune(trimmed); len(runes) > accountTaskMaxNameRunes {
		trimmed = string(runes[:accountTaskMaxNameRunes])
	}
	return trimmed
}

func buildSubmittedAccountName(task *AccountTask, in *AccountSubmissionCreateInput) string {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = fmt.Sprintf("%s - submission", task.Name)
	}
	if runes := []rune(name); len(runes) > accountTaskMaxNameRunes {
		name = string(runes[:accountTaskMaxNameRunes])
	}
	return name
}

// applyExpectedBaseURL 在任务锁定上游、且用户未提供 base_url 时补全地址。
// 返回新的凭证 map，不修改调用方的入参。
func (s *AccountContributionService) applyExpectedBaseURL(task *AccountTask, credentials map[string]any) map[string]any {
	if task.ExpectedBaseURL == "" {
		return credentials
	}
	if raw, ok := credentials["base_url"].(string); ok && strings.TrimSpace(raw) != "" {
		return credentials
	}
	out := make(map[string]any, len(credentials)+1)
	for key, value := range credentials {
		out[key] = value
	}
	out["base_url"] = "https://" + task.ExpectedBaseURL
	return out
}

// checkExpectedBaseURL 在任务限定上游主机时校验提交的 base_url。
//
// 注意 base_url 不是唯一能改变上游地址的凭证字段：OpenAI 系列的多协议账号
// （kimi/zhipu/deepseek/minimax 等 adaptive 模式）会优先使用 api_base_urls 中
// 的分协议地址（见 Account.GetOpenAIBaseURL）。只校验 base_url 会留下绕过路径，
// 所以这里把所有可能生效的地址字段统一检查。
func (s *AccountContributionService) checkExpectedBaseURL(task *AccountTask, credentials map[string]any) error {
	if task.ExpectedBaseURL == "" {
		return nil
	}
	hosts, err := collectCredentialBaseURLHosts(credentials)
	if err != nil || len(hosts) == 0 {
		// 任务限定了上游时必须能确认地址；缺失视为不匹配，避免绕过约束。
		return ErrAccountTaskBaseURL
	}
	for _, host := range hosts {
		if !strings.EqualFold(host, task.ExpectedBaseURL) {
			return ErrAccountTaskBaseURL
		}
	}
	return nil
}

// collectCredentialBaseURLHosts 汇总凭证中所有可能生效的上游主机。
func collectCredentialBaseURLHosts(credentials map[string]any) ([]string, error) {
	hosts := make([]string, 0, 4)
	collect := func(value any) error {
		raw, ok := value.(string)
		if !ok {
			return ErrAccountTaskBaseURL
		}
		if strings.TrimSpace(raw) == "" {
			return nil
		}
		normalized, err := urlvalidator.ValidateURLFormat(raw, true)
		if err != nil {
			return ErrAccountTaskBaseURL
		}
		host := extractBaseURLHost(normalized)
		if host == "" {
			return ErrAccountTaskBaseURL
		}
		hosts = append(hosts, host)
		return nil
	}
	if raw, exists := credentials["base_url"]; exists {
		if err := collect(raw); err != nil {
			return nil, err
		}
	}
	switch nested := credentials["api_base_urls"].(type) {
	case nil:
	case map[string]any:
		for _, raw := range nested {
			if err := collect(raw); err != nil {
				return nil, err
			}
		}
	case map[string]string:
		for _, raw := range nested {
			if err := collect(raw); err != nil {
				return nil, err
			}
		}
	default:
		return nil, ErrAccountTaskBaseURL
	}
	return hosts, nil
}

// verifyCredential 用临时账号拉取一次上游模型列表，验证凭证可用。
// 账号未入库时不走 token 刷新路径，因此 OAuth 凭证必须自带未过期的 access_token。
func (s *AccountContributionService) verifyCredential(ctx context.Context, task *AccountTask, in *CreateAccountInput) (string, string, int) {
	if !task.VerifyModels {
		return AccountVerifyNotRun, "", 0
	}
	probe := &Account{
		Platform:    in.Platform,
		Type:        in.Type,
		Credentials: in.Credentials,
		Extra:       shallowCopyMap(in.Extra),
		Status:      StatusActive,
	}
	if s.testService == nil {
		return AccountVerifyFailed, "Credential verification is unavailable", 0
	}

	// 用户提交的 base_url 由外部控制，探测时强制公共主机校验，
	// 防止把本服务当作内网探测通道。
	probeCtx := WithHTTPUpstreamPublicHostsOnly(ctx)
	probeCtx, cancel := context.WithTimeout(probeCtx, accountContributionProbeTimeout)
	defer cancel()

	var count int
	var err error
	if probe.IsReverse() {
		models, probeErr := s.testService.reverseGateway.ListLiveModels(probeCtx, probe)
		count, err = len(models), probeErr
	} else {
		models, probeErr := s.testService.FetchUpstreamSupportedModels(probeCtx, probe)
		count, err = len(models), probeErr
	}
	if err != nil {
		var syncErr *UpstreamModelSyncError
		if errors.As(err, &syncErr) && syncErr.Kind == UpstreamModelSyncErrorUnsupported {
			return AccountVerifyUnsupported, syncErr.SafeMessage(), 0
		}
		msg := "Failed to verify upstream credentials"
		var safe interface{ SafeMessage() string }
		if errors.As(err, &safe) {
			msg = safe.SafeMessage()
		}
		return AccountVerifyFailed, msg, 0
	}
	if count == 0 {
		return AccountVerifyFailed, "upstream returned no models", 0
	}
	return AccountVerifyPassed, "", count
}

// validateSubmissionCredentials 按账号类型检查必需凭证字段。
// 不同账号类型的凭证结构完全不同：service_account 要私钥，bedrock 要 AWS
// 密钥对或 API Key，反代要 access_token。只检查 api_key/access_token 会
// 把前两类误判成无效凭证。
func validateSubmissionCredentials(platform, accountType string, credentials map[string]any) error {
	value := func(key string) string {
		raw, ok := credentials[key].(string)
		if !ok {
			return ""
		}
		return strings.TrimSpace(raw)
	}
	switch accountType {
	case AccountTypeAPIKey, AccountTypeUpstream:
		if value("api_key") == "" {
			return errors.New("account requires api_key")
		}
	case AccountTypeOAuth, AccountTypeSetupToken, AccountTypeReverse:
		if value("access_token") == "" {
			return errors.New("account requires access_token")
		}
	case AccountTypeServiceAccount:
		account := &Account{Platform: platform, Type: accountType, Credentials: credentials}
		if account.IsVertexAPIKey() {
			if value("api_key") == "" {
				return errors.New("Vertex API key account requires api_key")
			}
		} else if _, err := parseVertexServiceAccountKey(account); err != nil {
			return errors.New("service account requires JSON with project_id, client_email and private_key")
		}
	case AccountTypeBedrock:
		switch credentials["auth_mode"] {
		case "apikey":
			if value("api_key") == "" {
				return errors.New("Bedrock API key account requires api_key")
			}
		case nil, "", "sigv4":
			if value("aws_access_key_id") == "" || value("aws_secret_access_key") == "" {
				return errors.New("Bedrock SigV4 account requires an AWS access key pair")
			}
		default:
			return errors.New("invalid Bedrock authentication mode")
		}
	default:
		return errors.New("unsupported account type")
	}
	return nil
}

// ---------- 审核 ----------

// ListPendingSubmissions 列出待审提交。
func (s *AccountContributionService) ListPendingSubmissions(ctx context.Context, taskID int64) ([]*AccountSubmission, error) {
	return s.repo.ListPendingSubmissions(ctx, taskID)
}

// ListUserSubmissions 列出某用户的提交。
func (s *AccountContributionService) ListUserSubmissions(ctx context.Context, userID int64) ([]*AccountSubmission, error) {
	return s.repo.ListSubmissionsByUser(ctx, userID)
}

// ApproveInput 审核通过输入。
type ApproveInput struct {
	SubmissionID int64
	ReviewerID   int64
	Note         string
	GrantReward  bool
}

// Approve activates the account and records any reward in the review transaction.
func (s *AccountContributionService) Approve(ctx context.Context, in *ApproveInput) (*AccountSubmission, error) {
	return s.reviewSubmission(ctx, in.SubmissionID, func(txCtx context.Context, sub *AccountSubmission) error {
		account, err := s.accountRepo.GetByID(txCtx, sub.AccountID)
		if err != nil {
			return err
		}
		if account == nil {
			return ErrAccountNotFound
		}
		groups := sub.ReviewConfig.TargetGroupIDs
		accountUpdate := &UpdateAccountInput{Status: StatusActive, GroupIDs: &groups, SkipMixedChannelCheck: true}
		if len(groups) > 0 {
			if err := s.validateTargetGroups(txCtx, account.Platform, groups); err != nil {
				return err
			}
		}
		if _, err := s.adminService.UpdateAccount(txCtx, sub.AccountID, accountUpdate); err != nil {
			return err
		}
		if _, err := s.adminService.SetAccountSchedulable(txCtx, sub.AccountID, len(groups) > 0); err != nil {
			return err
		}

		now := time.Now().UTC()
		if in.GrantReward && sub.RewardGrantedAt == nil {
			granted, err := s.grantReward(txCtx, sub, in.ReviewerID)
			if err != nil {
				return fmt.Errorf("grant contribution reward: %w", err)
			}
			if granted != nil {
				sub.RewardSubscriptionID = &granted.ID
				sub.RewardGrantedAt = &now
			}
		}
		sub.Status = AccountSubmissionApproved
		sub.ReviewedBy = &in.ReviewerID
		sub.ReviewedAt = &now
		sub.ReviewNote = in.Note
		return nil
	})
}

// grantReward issues at most one reward per task and user under the same lock
// as the review. A rollback leaves both the subscription and reward record unchanged.
func (s *AccountContributionService) grantReward(ctx context.Context, sub *AccountSubmission, reviewerID int64) (*UserSubscription, error) {
	if s.subscriptionSvc == nil {
		return nil, errors.New("subscription service is not configured")
	}
	has, err := s.repo.HasUserReward(ctx, sub.TaskID, sub.UserID)
	if err != nil || has {
		return nil, err
	}
	reward := sub.ReviewConfig
	if err := s.validateRewardGroup(ctx, reward.RewardGroupID); err != nil {
		return nil, err
	}
	granted, _, err := s.subscriptionSvc.assignOrExtendSubscriptionTerm(ctx, &AssignSubscriptionInput{
		UserID:       sub.UserID,
		GroupID:      reward.RewardGroupID,
		ValidityDays: reward.RewardDays,
		AssignedBy:   reviewerID,
		Notes:        fmt.Sprintf("account contribution reward (task %d, submission %d)", sub.TaskID, sub.ID),
	}, true, subscriptionTermContribution)
	if err != nil {
		return nil, err
	}
	AfterAccountCommit(ctx, func(context.Context) {
		s.subscriptionSvc.maybeInvalidateAssignmentCaches(sub.UserID, reward.RewardGroupID, false)
	})
	return granted, nil
}

// Reject clears the credentials and soft-deletes the account in the review transaction.
func (s *AccountContributionService) Reject(ctx context.Context, submissionID, reviewerID int64, note string) (*AccountSubmission, error) {
	return s.reviewSubmission(ctx, submissionID, func(txCtx context.Context, sub *AccountSubmission) error {
		updater, ok := s.accountRepo.(accountCredentialsUpdater)
		if !ok {
			return errors.New("account repository cannot clear credentials")
		}
		err := updater.UpdateCredentials(txCtx, sub.AccountID, map[string]any{})
		switch {
		case errors.Is(err, ErrAccountNotFound):
			if err := s.repo.ClearDeletedAccountCredentials(txCtx, sub.AccountID); err != nil {
				return fmt.Errorf("clear rejected credentials from deleted account: %w", err)
			}
		case err != nil:
			return fmt.Errorf("clear rejected credentials: %w", err)
		default:
			if err := s.adminService.DeleteAccount(txCtx, sub.AccountID); err != nil {
				return fmt.Errorf("delete rejected account: %w", err)
			}
		}
		now := time.Now().UTC()
		sub.Status = AccountSubmissionRejected
		sub.ReviewedBy = &reviewerID
		sub.ReviewedAt = &now
		sub.ReviewNote = note
		return nil
	})
}

func (s *AccountContributionService) reviewSubmission(ctx context.Context, id int64, review func(context.Context, *AccountSubmission) error) (*AccountSubmission, error) {
	sub, err := s.repo.GetSubmissionByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, ErrAccountSubmissionNotFound
	}
	if sub.Status != AccountSubmissionPending {
		return nil, ErrAccountSubmissionState
	}
	err = s.repo.WithUserTaskLock(ctx, sub.TaskID, sub.UserID, func(txCtx context.Context) error {
		current, err := s.repo.GetSubmissionByID(txCtx, id)
		if err != nil {
			return err
		}
		if current == nil || current.Status != AccountSubmissionPending {
			return ErrAccountSubmissionState
		}
		// An older instance in a rolling upgrade can still create submissions
		// without a snapshot after the migration has backfilled existing rows.
		if current.ReviewConfig.RewardGroupID == 0 {
			task, err := s.repo.GetTaskByIDIncludingDeleted(txCtx, current.TaskID)
			if err != nil {
				return err
			}
			if task == nil {
				return ErrAccountTaskNotFound
			}
			current.ReviewConfig = AccountContributionReviewConfig{
				TargetGroupIDs: task.TargetGroupIDs, RewardGroupID: task.RewardGroupID, RewardDays: task.RewardDays,
			}
		}
		if err := review(txCtx, current); err != nil {
			return err
		}
		updated, err := s.repo.UpdateSubmissionIfStatus(txCtx, current, AccountSubmissionPending)
		if err != nil {
			return err
		}
		if !updated {
			return ErrAccountSubmissionState
		}
		s.publishContributionAccountAfterCommit(txCtx, current.AccountID, current.Status == AccountSubmissionRejected)
		sub = current
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sub, nil
}

func (s *AccountContributionService) publishContributionAccountAfterCommit(ctx context.Context, id int64, deleted bool) {
	if publisher, ok := s.accountRepo.(interface {
		ScopedAdminCommitted(context.Context, int64, bool)
	}); ok {
		AfterAccountCommit(ctx, func(commitCtx context.Context) {
			publisher.ScopedAdminCommitted(commitCtx, id, deleted)
		})
	}
}

// ---------- 工具函数 ----------

func credentialFingerprint(platform, accountType string, credentials map[string]any) string {
	if digest := contributionAPIKeyDigest(accountType, credentials); digest != "" {
		sum := sha256.Sum256([]byte(platform + "\x00contribution-api-key\x00" + digest))
		return hex.EncodeToString(sum[:])
	}
	return legacyCredentialFingerprint(platform, accountType, credentials)
}

func contributionAPIKeyDigest(accountType string, credentials map[string]any) string {
	key, _ := credentials["api_key"].(string)
	key = strings.TrimSpace(key)
	if !accountTypeUsesBaseURL(accountType) || key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func legacyCredentialFingerprint(platform, accountType string, credentials map[string]any) string {
	keys := make([]string, 0, len(credentials))
	for key := range credentials {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	payload := map[string]any{}
	for _, key := range keys {
		lower := strings.ToLower(key)
		if strings.HasSuffix(lower, "_at") || strings.HasSuffix(lower, "_time") || lower == "expires_at" || lower == "created_at" {
			continue
		}
		payload[key] = credentials[key]
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(append([]byte(platform+"\x00"+accountType+"\x00"), encoded...))
	return hex.EncodeToString(sum[:])
}

func normalizeStringList(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func normalizeInt64List(values []int64) []int64 {
	out := make([]int64, 0, len(values))
	seen := make(map[int64]struct{}, len(values))
	for _, value := range values {
		if value <= 0 {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func extractBaseURLHost(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if parsed, err := url.Parse(trimmed); err == nil && parsed.Hostname() != "" {
		return strings.ToLower(parsed.Hostname())
	}
	return ""
}

// ValidateExpectedBaseURL 把任务配置的上游地址归一成小写主机名。
// 管理端填写的是主机名（如 api.llm.ustc.edu.cn），也允许完整 URL；
// 端口与路径会被丢弃，因为提交校验只比较主机。
func ValidateExpectedBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	normalized, err := urlvalidator.ValidateURLFormat(candidate, true)
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(normalized)
	if err != nil || parsed.Hostname() == "" {
		return "", errors.New("invalid host")
	}
	return strings.ToLower(parsed.Hostname()), nil
}
