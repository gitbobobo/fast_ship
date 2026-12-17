package router

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"github.com/godbobo/fast_ship/server/internal/service"
	"github.com/google/uuid"
)

// 评论草稿端点（INT-252）：只有人工 JWT 所有者能读与逐条确认，且只有
// publish 会写 GitHub。MCP / OAuth / API Key 一律进不来（该条测试在
// service 层用 fake GitHub 证明了零远端写）。

func seedCommentDraftForRouter(t *testing.T, env *routerTestEnv, projectID, issueID, userID, body string, status model.IssueCommentDraftStatus, expiresAt time.Time) *model.IssueCommentDraft {
	t.Helper()
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte(body))
	draft := &model.IssueCommentDraft{
		ID:                uuid.NewString(),
		ProjectID:         projectID,
		IssueID:           issueID,
		RequestedByUserID: userID,
		RepoID:            9001,
		RepoOwner:         "owner",
		RepoName:          "repo",
		IssueNumber:       42,
		RemoteIssueID:     1001,
		ActorID:           700,
		ActorLogin:        "fastship-bot",
		Body:              body,
		BodySHA256:        hex.EncodeToString(sum[:]),
		Status:            status,
		CreatedAt:         now,
		ExpiresAt:         expiresAt,
	}
	if err := env.db.Create(draft).Error; err != nil {
		t.Fatalf("seed draft: %v", err)
	}
	return draft
}

// 四个草稿端点都必须过 RequireJWT：API Key 403、OAuth access token 401、
// 无令牌 401；被拒时不改库。
func TestCommentDraftEndpointsRejectNonJWTCredentials(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "draft-owner", "draft-owner@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "draft-project")
	issue := createRouterTestIssue(t, env.db, projectID, func(i *model.Issue) {
		i.ProjectID = projectID
	})
	draft := seedCommentDraftForRouter(t, env, projectID, issue.ID, auth.UserID, "待确认内容",
		model.IssueCommentDraftStatusPending, time.Now().UTC().Add(time.Hour))

	// OAuth access token（fsm_）不是 JWT：RequireJWT 解析失败 → 401。
	oauthToken := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)

	rawAPIKey := "RAWAPIKEYDRAFT0001"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    auth.UserID,
		Name:      "draft-key",
		KeyPrefix: rawAPIKey[:8],
		KeyHash:   service.HashApiKey(rawAPIKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	apiKeyHeader := "Bearer " + service.FormatApiKey(rawAPIKey)

	endpoints := []struct{ method, path string }{
		{http.MethodGet, "/api/issues/" + issue.ID + "/comment-drafts"},
		{http.MethodPost, "/api/issues/" + issue.ID + "/comment-drafts/" + draft.ID + "/reject"},
		{http.MethodPost, "/api/issues/" + issue.ID + "/comment-drafts/" + draft.ID + "/publish"},
		{http.MethodPost, "/api/issues/" + issue.ID + "/comment-drafts/" + draft.ID + "/archive"},
	}

	for _, ep := range endpoints {
		// API Key：403 + 40305。
		code, body := doRouterJSON(t, env, apiKeyHeader, ep.method, ep.path, "")
		if code != http.StatusForbidden {
			t.Fatalf("%s %s API Key 应 403，得到 %d: %v", ep.method, ep.path, code, body)
		}
		if got, _ := body["code"].(float64); int(got) != errs.ErrApiKeyForbidden.Code {
			t.Fatalf("%s %s API Key 应回 40305，得到 %v", ep.method, ep.path, body)
		}
		// OAuth token：401。
		code, body = doRouterJSON(t, env, "Bearer "+oauthToken, ep.method, ep.path, "")
		if code != http.StatusUnauthorized {
			t.Fatalf("%s %s OAuth token 应 401，得到 %d: %v", ep.method, ep.path, code, body)
		}
		// 无令牌：401。
		code, _ = doRouterJSON(t, env, "", ep.method, ep.path, "")
		if code != http.StatusUnauthorized {
			t.Fatalf("%s %s 无令牌应 401，得到 %d", ep.method, ep.path, code)
		}
	}

	var stored model.IssueCommentDraft
	if err := env.db.First(&stored, "id = ?", draft.ID).Error; err != nil {
		t.Fatalf("load draft: %v", err)
	}
	if stored.Status != model.IssueCommentDraftStatusPending {
		t.Fatalf("被拒的请求不应改草稿状态，得到 %q", stored.Status)
	}
}

// 所有者 JWT 的读写流：列表 / 拒绝 / 归档 / 过期发布；跨用户按不存在处理。
func TestCommentDraftEndpointsJWTOwnerFlow(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "draft-flow", "draft-flow@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "draft-flow-project")
	issue := createRouterTestIssue(t, env.db, projectID, func(i *model.Issue) {
		i.ProjectID = projectID
	})
	pending := seedCommentDraftForRouter(t, env, projectID, issue.ID, auth.UserID, "待确认内容",
		model.IssueCommentDraftStatusPending, time.Now().UTC().Add(time.Hour))
	expired := seedCommentDraftForRouter(t, env, projectID, issue.ID, auth.UserID, "过期内容",
		model.IssueCommentDraftStatusPending, time.Now().UTC().Add(-time.Minute))

	// 列表：未决项与过期项都在，形状含 issue_url / 状态 / 剩余秒数。
	req := httptest.NewRequest(http.MethodGet, "/api/issues/"+issue.ID+"/comment-drafts", nil)
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Items []struct {
			ID               string `json:"id"`
			Status           string `json:"status"`
			Expired          bool   `json:"expired"`
			RemainingSeconds int64  `json:"remaining_seconds"`
			IssueURL         string `json:"issue_url"`
			ActorLogin       string `json:"actor_login"`
			Body             string `json:"body"`
		} `json:"items"`
	}
	decodeRouterEnvelope(t, rec, &list)
	if len(list.Items) != 2 {
		t.Fatalf("expected 2 drafts, got %d", len(list.Items))
	}
	for _, item := range list.Items {
		if item.Status != string(model.IssueCommentDraftStatusPending) {
			t.Fatalf("unexpected status %q", item.Status)
		}
		if item.IssueURL != "https://github.com/owner/repo/issues/42" || item.ActorLogin != "fastship-bot" {
			t.Fatalf("unexpected draft shape: %+v", item)
		}
		if item.ID == expired.ID && (!item.Expired || item.RemainingSeconds != 0) {
			t.Fatalf("过期草稿应标出 expired 且剩余 0: %+v", item)
		}
	}

	// 过期草稿不能确认（40938），也不能拒绝（40938）。
	code, body := doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodPost,
		"/api/issues/"+issue.ID+"/comment-drafts/"+expired.ID+"/publish", "")
	if code != http.StatusConflict {
		t.Fatalf("过期发布应 409，得到 %d: %v", code, body)
	}
	if got, _ := body["code"].(float64); int(got) != errs.ErrCommentDraftExpired.Code {
		t.Fatalf("过期发布应回 40938，得到 %v", body)
	}

	// pending 不能直接归档（40936）。
	code, body = doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodPost,
		"/api/issues/"+issue.ID+"/comment-drafts/"+pending.ID+"/archive", "")
	if code != http.StatusConflict {
		t.Fatalf("pending 归档应 409，得到 %d: %v", code, body)
	}
	if got, _ := body["code"].(float64); int(got) != errs.ErrCommentDraftConflict.Code {
		t.Fatalf("pending 归档应回 40936，得到 %v", body)
	}

	// 拒绝成功：状态 rejected + handled_at。
	code, body = doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodPost,
		"/api/issues/"+issue.ID+"/comment-drafts/"+pending.ID+"/reject", "")
	if code != http.StatusOK {
		t.Fatalf("拒绝应 200，得到 %d: %v", code, body)
	}
	data, _ := body["data"].(map[string]interface{})
	if status, _ := data["status"].(string); status != string(model.IssueCommentDraftStatusRejected) {
		t.Fatalf("拒绝后应为 rejected，得到 %v", data)
	}
	if handledAt, _ := data["handled_at"].(string); handledAt == "" {
		t.Fatalf("拒绝后应带 handled_at: %v", data)
	}

	// 跨用户：另一个 JWT 用户（他人项目里的 Issue）看不到也动不了这条草稿（按不存在处理）。
	otherUser := createRouterTestUser(t, env.db, uuid.NewString(), "draft-other", "draft-other@example.com")
	otherProject := createRouterTestProject(t, env.db, otherUser.ID)
	otherIssue := createRouterTestIssue(t, env.db, otherProject.ID, func(i *model.Issue) {
		i.ProjectID = otherProject.ID
	})
	code, body = doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodGet,
		"/api/issues/"+otherIssue.ID+"/comment-drafts", "")
	if code != http.StatusNotFound {
		t.Fatalf("跨用户读取草稿应 404，得到 %d: %v", code, body)
	}
	code, _ = doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodPost,
		"/api/issues/"+otherIssue.ID+"/comment-drafts/"+pending.ID+"/reject", "")
	if code != http.StatusNotFound {
		t.Fatalf("跨用户操作草稿应 404，得到 %d", code)
	}
}
