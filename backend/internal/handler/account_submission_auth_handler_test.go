//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type submissionAuthRepoStub struct {
	service.AccountContributionRepository
	tasks map[int64]*service.AccountTask
}

func (s submissionAuthRepoStub) GetTaskByID(_ context.Context, id int64) (*service.AccountTask, error) {
	return s.tasks[id], nil
}

func (submissionAuthRepoStub) CountUserSubmissions(context.Context, int64, int64) (int, error) {
	return 0, nil
}

func (submissionAuthRepoStub) FindActiveByFingerprint(context.Context, string) (*service.AccountSubmission, error) {
	return nil, nil
}

func (submissionAuthRepoStub) WithUserTaskLock(ctx context.Context, _, _ int64, write func(context.Context) error) error {
	return write(ctx)
}

func (submissionAuthRepoStub) CreateSubmission(_ context.Context, submission *service.AccountSubmission) error {
	submission.ID = 37
	submission.CreatedAt = time.Now()
	return nil
}

type submissionAuthAdminStub struct {
	service.AdminService
}

func (submissionAuthAdminStub) CreateAccount(context.Context, *service.CreateAccountInput) (*service.Account, error) {
	return &service.Account{ID: 19}, nil
}

type submissionOAuthClientStub struct {
	service.OpenAIOAuthClient
	exchanges int
}

func (s *submissionOAuthClientStub) ExchangeCode(context.Context, string, string, string, string, string) (*openai.TokenResponse, error) {
	s.exchanges++
	return &openai.TokenResponse{AccessToken: "fixture-token", ExpiresIn: 3600}, nil
}

func callSubmissionAuth(t *testing.T, handler gin.HandlerFunc, userID int64, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw)))
	handler(ctx)
	return recorder
}

func TestAccountSubmissionAuthBindsOwnerAndTask(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cache := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: cache.Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })
	client := &submissionOAuthClientStub{}
	oauth := service.NewOpenAIOAuthService(nil, client)
	t.Cleanup(oauth.Stop)
	repo := submissionAuthRepoStub{tasks: map[int64]*service.AccountTask{
		1: {ID: 1, Enabled: true, Platform: service.PlatformOpenAI, MaxPerUser: 1, AccountTypes: []string{service.AccountTypeOAuth}},
		2: {ID: 2, Enabled: true, Platform: service.PlatformOpenAI, MaxPerUser: 1, AccountTypes: []string{service.AccountTypeOAuth}},
		3: {ID: 3, Enabled: true, Platform: service.PlatformOpenAI, MaxPerUser: 1, AccountTypes: []string{service.AccountTypeAPIKey}},
	}}
	contribution := service.NewAccountContributionService(repo, nil, nil, submissionAuthAdminStub{}, nil, nil, nil)
	handler := NewAccountSubmissionOAuthHandler(contribution, oauth, nil, nil, nil, nil, nil, redisClient)

	keyOnly := callSubmissionAuth(t, handler.StartAuth, 7, AuthStartRequest{TaskID: 3})
	require.Equal(t, http.StatusBadRequest, keyOnly.Code, keyOnly.Body.String())
	started := callSubmissionAuth(t, handler.StartAuth, 7, AuthStartRequest{TaskID: 1})
	require.Equal(t, http.StatusOK, started.Code, started.Body.String())
	reply := gjson.Parse(started.Body.String())
	request := AuthCompleteRequest{TaskID: 1, SessionID: reply.Get("data.session_id").String(), State: reply.Get("data.state").String(), Code: "fixture-code"}
	require.NotEmpty(t, request.SessionID)

	wrongTask := request
	wrongTask.TaskID = 2
	wrongTarget := callSubmissionAuth(t, handler.CompleteAuth, 7, wrongTask)
	require.Equal(t, http.StatusBadRequest, wrongTarget.Code, wrongTarget.Body.String())
	wrongOwner := callSubmissionAuth(t, handler.CompleteAuth, 8, request)
	require.Equal(t, http.StatusBadRequest, wrongOwner.Code, wrongOwner.Body.String())
	require.Zero(t, client.exchanges)

	complete := callSubmissionAuth(t, handler.CompleteAuth, 7, request)
	require.Equal(t, http.StatusOK, complete.Code, complete.Body.String())
	data := gjson.Get(complete.Body.String(), "data")
	require.EqualValues(t, 37, data.Get("id").Int())
	require.Equal(t, service.AccountVerifyAuthorized, data.Get("verification_status").String())
	require.False(t, data.Get("CredentialFingerprint").Exists())
	require.False(t, data.Get("ReviewConfig").Exists())
	require.Equal(t, 1, client.exchanges)
}
