package router

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/godbobo/fast_ship/server/internal/config"
	"github.com/godbobo/fast_ship/server/internal/handler"
	"github.com/godbobo/fast_ship/server/internal/middleware"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/crypto"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"github.com/godbobo/fast_ship/server/internal/pkg/githubmedia"
	"github.com/godbobo/fast_ship/server/internal/pkg/selflog"
	"github.com/godbobo/fast_ship/server/internal/pkg/storage"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"github.com/godbobo/fast_ship/server/internal/service"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type routerTestEnv struct {
	router          *gin.Engine
	db              *gorm.DB
	apiKeyRepo      *repository.ApiKeyRepository
	selfLogStore    *selflog.Store
	selfLogPipeline *selflog.Pipeline
	// botService 供机器人 E2E 在同一 SQLite 上模拟重启恢复（INT-101）。
	botService *service.BotService
	// oauthService 供 OAuth 路由测试直接调 ValidateAccessToken（INT-222）。
	oauthService *service.OAuthService
}

type routerEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type routerConfigOption func(*config.Config)

var routerTestPNGBytes = []byte{
	0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
	0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
}

func TestRouterAuthRegisterLoginAndMe(t *testing.T) {
	env := setupRouterTestEnv(t)

	registerBody := []byte(`{"username":"tester","email":"tester@example.com","password":"Password123"}`)
	registerReq := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader(registerBody))
	registerReq.Header.Set("Content-Type", "application/json")

	registerRec := httptest.NewRecorder()
	env.router.ServeHTTP(registerRec, registerReq)

	if registerRec.Code != http.StatusOK {
		t.Fatalf("expected register 200, got %d: %s", registerRec.Code, registerRec.Body.String())
	}

	var registerResp struct {
		Token string `json:"token"`
		User  struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			Email    string `json:"email"`
		} `json:"user"`
	}
	decodeRouterEnvelope(t, registerRec, &registerResp)
	if registerResp.Token == "" {
		t.Fatalf("expected token in register response")
	}

	loginBody := []byte(`{"login":"tester@example.com","password":"Password123"}`)
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(loginBody))
	loginReq.Header.Set("Content-Type", "application/json")

	loginRec := httptest.NewRecorder()
	env.router.ServeHTTP(loginRec, loginReq)

	if loginRec.Code != http.StatusOK {
		t.Fatalf("expected login 200, got %d: %s", loginRec.Code, loginRec.Body.String())
	}

	var loginResp struct {
		Token string `json:"token"`
		User  struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"user"`
	}
	decodeRouterEnvelope(t, loginRec, &loginResp)
	if loginResp.Token == "" {
		t.Fatalf("expected token in login response")
	}

	meReq := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+loginResp.Token)
	meRec := httptest.NewRecorder()
	env.router.ServeHTTP(meRec, meReq)

	if meRec.Code != http.StatusOK {
		t.Fatalf("expected me 200, got %d: %s", meRec.Code, meRec.Body.String())
	}

	var meResp struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Email    string `json:"email"`
	}
	decodeRouterEnvelope(t, meRec, &meResp)
	if meResp.ID != registerResp.User.ID || meResp.Username != "tester" {
		t.Fatalf("unexpected /me response: %+v", meResp)
	}
}

// 改密后旧 refresh token 与改密前签发的 access token 全部失效；
// 响应里的新 token 对让当前会话继续可用（INT-95 验收）。
func TestRouterAuthUpdatePasswordRevokesOtherSessions(t *testing.T) {
	env := setupRouterTestEnv(t)

	registerBody := []byte(`{"username":"pwrotate","email":"pwrotate@example.com","password":"Password123"}`)
	registerReq := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader(registerBody))
	registerReq.Header.Set("Content-Type", "application/json")
	registerRec := httptest.NewRecorder()
	env.router.ServeHTTP(registerRec, registerReq)
	if registerRec.Code != http.StatusOK {
		t.Fatalf("register failed: %d %s", registerRec.Code, registerRec.Body.String())
	}

	var registerResp struct {
		Token        string `json:"token"`
		RefreshToken string `json:"refresh_token"`
	}
	decodeRouterEnvelope(t, registerRec, &registerResp)

	updateBody := []byte(`{"old_password":"Password123","new_password":"NewPass456"}`)
	updateReq := httptest.NewRequest(http.MethodPut, "/api/auth/password", bytes.NewReader(updateBody))
	updateReq.Header.Set("Content-Type", "application/json")
	updateReq.Header.Set("Authorization", "Bearer "+registerResp.Token)
	updateRec := httptest.NewRecorder()
	env.router.ServeHTTP(updateRec, updateReq)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("update password failed: %d %s", updateRec.Code, updateRec.Body.String())
	}

	var updateResp struct {
		Token        string `json:"token"`
		RefreshToken string `json:"refresh_token"`
	}
	decodeRouterEnvelope(t, updateRec, &updateResp)
	if updateResp.Token == "" || updateResp.RefreshToken == "" {
		t.Fatalf("expected new token pair in update password response: %s", updateRec.Body.String())
	}

	meWithOld := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	meWithOld.Header.Set("Authorization", "Bearer "+registerResp.Token)
	meOldRec := httptest.NewRecorder()
	env.router.ServeHTTP(meOldRec, meWithOld)
	if meOldRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected old access token rejected, got %d: %s", meOldRec.Code, meOldRec.Body.String())
	}

	refreshOldBody := []byte(`{"refresh_token":"` + registerResp.RefreshToken + `"}`)
	refreshOldReq := httptest.NewRequest(http.MethodPost, "/api/auth/refresh", bytes.NewReader(refreshOldBody))
	refreshOldReq.Header.Set("Content-Type", "application/json")
	refreshOldRec := httptest.NewRecorder()
	env.router.ServeHTTP(refreshOldRec, refreshOldReq)
	if refreshOldRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected old refresh token rejected, got %d: %s", refreshOldRec.Code, refreshOldRec.Body.String())
	}

	meWithNew := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	meWithNew.Header.Set("Authorization", "Bearer "+updateResp.Token)
	meNewRec := httptest.NewRecorder()
	env.router.ServeHTTP(meNewRec, meWithNew)
	if meNewRec.Code != http.StatusOK {
		t.Fatalf("expected new access token accepted, got %d: %s", meNewRec.Code, meNewRec.Body.String())
	}

	refreshNewBody := []byte(`{"refresh_token":"` + updateResp.RefreshToken + `"}`)
	refreshNewReq := httptest.NewRequest(http.MethodPost, "/api/auth/refresh", bytes.NewReader(refreshNewBody))
	refreshNewReq.Header.Set("Content-Type", "application/json")
	refreshNewRec := httptest.NewRecorder()
	env.router.ServeHTTP(refreshNewRec, refreshNewReq)
	if refreshNewRec.Code != http.StatusOK {
		t.Fatalf("expected new refresh token accepted, got %d: %s", refreshNewRec.Code, refreshNewRec.Body.String())
	}
}

func TestRouterShipCheckRequiresJWT(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "shiptester", "shiptester@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID, func(p *model.Project) {
		p.GithubOwner = ""
		p.GithubRepo = ""
		p.PublicGitHubTokenID = ""
		p.CodeGitHubTokenID = ""
	})
	version := createRouterTestVersion(t, env.db, project.ID, func(v *model.Version) {
		v.ReleaseNotes = ""
		v.TargetCommitish = ""
	})

	rawKey := "RAWAPIKEY1234567890"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    auth.UserID,
		Name:      "CI-Android",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}

	apiKeyReq := httptest.NewRequest(http.MethodGet, "/api/versions/"+version.ID+"/ship-check", nil)
	apiKeyReq.Header.Set("Authorization", "Bearer "+service.FormatApiKey(rawKey))
	apiKeyRec := httptest.NewRecorder()
	env.router.ServeHTTP(apiKeyRec, apiKeyReq)

	if apiKeyRec.Code != http.StatusForbidden {
		t.Fatalf("expected API key request 403, got %d: %s", apiKeyRec.Code, apiKeyRec.Body.String())
	}

	jwtReq := httptest.NewRequest(http.MethodGet, "/api/versions/"+version.ID+"/ship-check", nil)
	jwtReq.Header.Set("Authorization", "Bearer "+auth.Token)
	jwtRec := httptest.NewRecorder()
	env.router.ServeHTTP(jwtRec, jwtReq)

	if jwtRec.Code != http.StatusOK {
		t.Fatalf("expected JWT request 200, got %d: %s", jwtRec.Code, jwtRec.Body.String())
	}

	var resp struct {
		CanShip bool `json:"can_ship"`
		Items   []struct {
			Key string `json:"key"`
			OK  bool   `json:"ok"`
		} `json:"items"`
	}
	decodeRouterEnvelope(t, jwtRec, &resp)
	if resp.CanShip {
		t.Fatalf("expected can_ship=false")
	}
	if len(resp.Items) != 4 {
		t.Fatalf("expected 4 check items, got %d", len(resp.Items))
	}
}

func TestRouterArtifactUploadAndDownloadWithAPIKey(t *testing.T) {
	env := setupRouterTestEnv(t)
	user := createRouterTestUser(t, env.db, "user-2", "builder", "builder@example.com")
	project := createRouterTestProject(t, env.db, user.ID)
	version := createRouterTestVersion(t, env.db, project.ID)

	rawKey := "RAWAPIKEY0987654321"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    user.ID,
		Name:      "CI-Upload",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}

	uploadReq := newRouterMultipartRequest(t, "/api/versions/"+version.ID+"/artifacts", "file", "app.apk", []byte("artifact-binary"), map[string]string{
		"platform": "android",
	})
	uploadReq.Header.Set("Authorization", "Bearer "+service.FormatApiKey(rawKey))

	uploadRec := httptest.NewRecorder()
	env.router.ServeHTTP(uploadRec, uploadReq)

	if uploadRec.Code != http.StatusOK {
		t.Fatalf("expected upload 200, got %d: %s", uploadRec.Code, uploadRec.Body.String())
	}

	var artifact struct {
		ID         string `json:"id"`
		UploadedBy string `json:"uploaded_by"`
		Platform   string `json:"platform"`
	}
	decodeRouterEnvelope(t, uploadRec, &artifact)
	if artifact.UploadedBy != "API Key: CI-Upload" {
		t.Fatalf("expected uploaded_by from API key, got %q", artifact.UploadedBy)
	}

	downloadReq := httptest.NewRequest(http.MethodGet, "/api/artifacts/"+artifact.ID+"/download", nil)
	downloadReq.Header.Set("Authorization", "Bearer "+service.FormatApiKey(rawKey))
	downloadRec := httptest.NewRecorder()
	env.router.ServeHTTP(downloadRec, downloadReq)

	if downloadRec.Code != http.StatusOK {
		t.Fatalf("expected download 200, got %d: %s", downloadRec.Code, downloadRec.Body.String())
	}
	if downloadRec.Body.String() != "artifact-binary" {
		t.Fatalf("unexpected download body %q", downloadRec.Body.String())
	}
	if disposition := downloadRec.Header().Get("Content-Disposition"); !strings.Contains(disposition, "app.apk") {
		t.Fatalf("expected filename in content disposition, got %q", disposition)
	}
}

func TestRouterArtifactDownloadWithQueryToken(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "artifactquery", "artifactquery@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID)
	version := createRouterTestVersion(t, env.db, project.ID)

	uploadReq := newRouterMultipartRequest(t, "/api/versions/"+version.ID+"/artifacts", "file", "app.apk", []byte("artifact-query-token"), map[string]string{
		"platform": "android",
	})
	uploadReq.Header.Set("Authorization", "Bearer "+auth.Token)

	uploadRec := httptest.NewRecorder()
	env.router.ServeHTTP(uploadRec, uploadReq)

	if uploadRec.Code != http.StatusOK {
		t.Fatalf("expected upload 200, got %d: %s", uploadRec.Code, uploadRec.Body.String())
	}

	var artifact struct {
		ID string `json:"id"`
	}
	decodeRouterEnvelope(t, uploadRec, &artifact)

	downloadReq := httptest.NewRequest(http.MethodGet, "/api/artifacts/"+artifact.ID+"/download?token="+auth.Token, nil)
	downloadRec := httptest.NewRecorder()
	env.router.ServeHTTP(downloadRec, downloadReq)

	if downloadRec.Code != http.StatusOK {
		t.Fatalf("expected download 200, got %d: %s", downloadRec.Code, downloadRec.Body.String())
	}
	if downloadRec.Body.String() != "artifact-query-token" {
		t.Fatalf("unexpected download body %q", downloadRec.Body.String())
	}
}

func TestRouterIssueAttachmentLifecycleWithAPIKey(t *testing.T) {
	env := setupRouterTestEnv(t)
	user := createRouterTestUser(t, env.db, "user-att", "attuser", "attuser@example.com")
	project := createRouterTestProject(t, env.db, user.ID)
	issue := createRouterTestIssue(t, env.db, project.ID, func(i *model.Issue) {
		i.Source = model.IssueSourceInternal
	})

	rawKey := "ATTACHKEY0987654321"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    user.ID,
		Name:      "CI-Attach",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	authHeader := "Bearer " + service.FormatApiKey(rawKey)

	uploadReq := newRouterMultipartRequest(t, "/api/issues/"+issue.ID+"/attachments", "file", "spec.txt", []byte("attachment-binary"), nil)
	uploadReq.Header.Set("Authorization", authHeader)
	uploadRec := httptest.NewRecorder()
	env.router.ServeHTTP(uploadRec, uploadReq)
	if uploadRec.Code != http.StatusOK {
		t.Fatalf("expected upload 200, got %d: %s", uploadRec.Code, uploadRec.Body.String())
	}

	var attachment struct {
		ID          string `json:"id"`
		FileName    string `json:"file_name"`
		FileSize    int64  `json:"file_size"`
		MimeType    string `json:"mime_type"`
		Uploader    string `json:"uploader"`
		DownloadURL string `json:"download_url"`
	}
	decodeRouterEnvelope(t, uploadRec, &attachment)
	if attachment.Uploader != "API Key: CI-Attach" {
		t.Fatalf("expected uploader from API key, got %q", attachment.Uploader)
	}
	if attachment.DownloadURL != "/api/attachments/"+attachment.ID+"/download" {
		t.Fatalf("unexpected download_url %q", attachment.DownloadURL)
	}

	// Issue 详情内嵌 attachments 列表
	detailReq := httptest.NewRequest(http.MethodGet, "/api/issues/"+issue.ID, nil)
	detailReq.Header.Set("Authorization", authHeader)
	detailRec := httptest.NewRecorder()
	env.router.ServeHTTP(detailRec, detailReq)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("expected detail 200, got %d: %s", detailRec.Code, detailRec.Body.String())
	}
	var detail struct {
		Attachments []struct {
			ID          string `json:"id"`
			FileName    string `json:"file_name"`
			DownloadURL string `json:"download_url"`
		} `json:"attachments"`
	}
	decodeRouterEnvelope(t, detailRec, &detail)
	if len(detail.Attachments) != 1 || detail.Attachments[0].ID != attachment.ID {
		t.Fatalf("expected detail attachments to contain %q, got %+v", attachment.ID, detail.Attachments)
	}

	downloadReq := httptest.NewRequest(http.MethodGet, attachment.DownloadURL, nil)
	downloadReq.Header.Set("Authorization", authHeader)
	downloadRec := httptest.NewRecorder()
	env.router.ServeHTTP(downloadRec, downloadReq)
	if downloadRec.Code != http.StatusOK {
		t.Fatalf("expected download 200, got %d: %s", downloadRec.Code, downloadRec.Body.String())
	}
	if downloadRec.Body.String() != "attachment-binary" {
		t.Fatalf("unexpected download body %q", downloadRec.Body.String())
	}
	if disposition := downloadRec.Header().Get("Content-Disposition"); !strings.Contains(disposition, "spec.txt") {
		t.Fatalf("expected filename in content disposition, got %q", disposition)
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "/api/attachments/"+attachment.ID, nil)
	deleteReq.Header.Set("Authorization", authHeader)
	deleteRec := httptest.NewRecorder()
	env.router.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusOK {
		t.Fatalf("expected delete 200, got %d: %s", deleteRec.Code, deleteRec.Body.String())
	}

	goneReq := httptest.NewRequest(http.MethodGet, attachment.DownloadURL, nil)
	goneReq.Header.Set("Authorization", authHeader)
	goneRec := httptest.NewRecorder()
	env.router.ServeHTTP(goneRec, goneReq)
	if goneRec.Code != http.StatusNotFound {
		t.Fatalf("expected download 404 after delete, got %d: %s", goneRec.Code, goneRec.Body.String())
	}
}

func TestRouterIssueAttachmentDownloadWithQueryToken(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "attachquery", "attachquery@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID)
	issue := createRouterTestIssue(t, env.db, project.ID, func(i *model.Issue) {
		i.Source = model.IssueSourceInternal
	})

	uploadReq := newRouterMultipartRequest(t, "/api/issues/"+issue.ID+"/attachments", "file", "spec.txt", []byte("attachment-query-token"), nil)
	uploadReq.Header.Set("Authorization", "Bearer "+auth.Token)
	uploadRec := httptest.NewRecorder()
	env.router.ServeHTTP(uploadRec, uploadReq)
	if uploadRec.Code != http.StatusOK {
		t.Fatalf("expected upload 200, got %d: %s", uploadRec.Code, uploadRec.Body.String())
	}

	var attachment struct {
		ID string `json:"id"`
	}
	decodeRouterEnvelope(t, uploadRec, &attachment)

	downloadReq := httptest.NewRequest(http.MethodGet, "/api/attachments/"+attachment.ID+"/download?token="+auth.Token, nil)
	downloadRec := httptest.NewRecorder()
	env.router.ServeHTTP(downloadRec, downloadReq)
	if downloadRec.Code != http.StatusOK {
		t.Fatalf("expected download 200, got %d: %s", downloadRec.Code, downloadRec.Body.String())
	}
	if downloadRec.Body.String() != "attachment-query-token" {
		t.Fatalf("unexpected download body %q", downloadRec.Body.String())
	}
}

func TestRouterIssueAttachmentUploadRejectsGitHubIssue(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "attachgh", "attachgh@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID)
	issue := createRouterTestIssue(t, env.db, project.ID)

	uploadReq := newRouterMultipartRequest(t, "/api/issues/"+issue.ID+"/attachments", "file", "spec.txt", []byte("x"), nil)
	uploadReq.Header.Set("Authorization", "Bearer "+auth.Token)
	uploadRec := httptest.NewRecorder()
	env.router.ServeHTTP(uploadRec, uploadReq)
	if uploadRec.Code != http.StatusConflict {
		t.Fatalf("expected upload 409, got %d: %s", uploadRec.Code, uploadRec.Body.String())
	}
	var envResp routerEnvelope
	if err := json.Unmarshal(uploadRec.Body.Bytes(), &envResp); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if envResp.Code != errs.ErrIssueReadOnly.Code {
		t.Fatalf("expected code %d, got %d", errs.ErrIssueReadOnly.Code, envResp.Code)
	}
}

func TestRouterIssueAttachmentRequiresAuth(t *testing.T) {
	env := setupRouterTestEnv(t)
	user := createRouterTestUser(t, env.db, "user-att-anon", "attanon", "attanon@example.com")
	project := createRouterTestProject(t, env.db, user.ID)
	issue := createRouterTestIssue(t, env.db, project.ID, func(i *model.Issue) {
		i.Source = model.IssueSourceInternal
	})

	uploadReq := newRouterMultipartRequest(t, "/api/issues/"+issue.ID+"/attachments", "file", "spec.txt", []byte("x"), nil)
	uploadRec := httptest.NewRecorder()
	env.router.ServeHTTP(uploadRec, uploadReq)
	if uploadRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected upload 401, got %d: %s", uploadRec.Code, uploadRec.Body.String())
	}

	downloadReq := httptest.NewRequest(http.MethodGet, "/api/attachments/"+uuid.NewString()+"/download", nil)
	downloadRec := httptest.NewRecorder()
	env.router.ServeHTTP(downloadRec, downloadReq)
	if downloadRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected download 401, got %d: %s", downloadRec.Code, downloadRec.Body.String())
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "/api/attachments/"+uuid.NewString(), nil)
	deleteRec := httptest.NewRecorder()
	env.router.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected delete 401, got %d: %s", deleteRec.Code, deleteRec.Body.String())
	}
}

func TestRouterIssueAssetUploadAndContentWithQueryToken(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "issueasset", "issueasset@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID)

	createReq := httptest.NewRequest(
		http.MethodPost,
		"/api/projects/"+project.ID+"/issues",
		bytes.NewReader([]byte(`{"title":"补充发布检查","body":"old body"}`)),
	)
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("Authorization", "Bearer "+auth.Token)
	createRec := httptest.NewRecorder()
	env.router.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("expected create issue 200, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var issue struct {
		ID string `json:"id"`
	}
	decodeRouterEnvelope(t, createRec, &issue)

	uploadReq := newRouterMultipartRequest(
		t,
		"/api/issues/"+issue.ID+"/assets",
		"file",
		"clip.png",
		routerTestPNGBytes,
		nil,
	)
	uploadReq.Header.Set("Authorization", "Bearer "+auth.Token)
	uploadRec := httptest.NewRecorder()
	env.router.ServeHTTP(uploadRec, uploadReq)
	if uploadRec.Code != http.StatusOK {
		t.Fatalf("expected upload 200, got %d: %s", uploadRec.Code, uploadRec.Body.String())
	}

	var asset struct {
		ID         string `json:"id"`
		ContentURL string `json:"content_url"`
	}
	decodeRouterEnvelope(t, uploadRec, &asset)
	if asset.ID == "" || asset.ContentURL == "" {
		t.Fatalf("unexpected issue asset payload: %+v", asset)
	}

	contentReq := httptest.NewRequest(http.MethodGet, asset.ContentURL+"?token="+auth.Token, nil)
	contentRec := httptest.NewRecorder()
	env.router.ServeHTTP(contentRec, contentReq)
	if contentRec.Code != http.StatusOK {
		t.Fatalf("expected issue asset content 200, got %d: %s", contentRec.Code, contentRec.Body.String())
	}
	if string(contentRec.Body.Bytes()) != string(routerTestPNGBytes) {
		t.Fatalf("unexpected issue asset content length: %d", contentRec.Body.Len())
	}
}

func TestRouterDashboardOverview_ReturnsOpenIssueCountsByProject(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "dashboard-user", "dashboard@example.com", "Password123")

	projectA := createRouterTestProject(t, env.db, auth.UserID, func(project *model.Project) {
		project.Name = "iOS App"
	})
	projectB := createRouterTestProject(t, env.db, auth.UserID, func(project *model.Project) {
		project.Name = "Android App"
	})
	otherUser := createRouterTestUser(t, env.db, "other-user", "other-user", "other@example.com")
	otherProject := createRouterTestProject(t, env.db, otherUser.ID, func(project *model.Project) {
		project.Name = "Hidden Project"
	})

	createRouterTestIssue(t, env.db, projectA.ID, func(issue *model.Issue) {
		issue.SequenceNumber = 1
		issue.State = model.IssueStateOpen
	})
	issueA2 := createRouterTestIssue(t, env.db, projectA.ID, func(issue *model.Issue) {
		issue.SequenceNumber = 2
		issue.State = model.IssueStateOpen
	})
	createRouterTestInternalMeta(t, env.db, issueA2.ID, func(meta *model.IssueInternalMeta) {
		meta.WorkflowStatus = model.IssueWorkflowStatusInProgress
	})
	issueA3 := createRouterTestIssue(t, env.db, projectA.ID, func(issue *model.Issue) {
		issue.SequenceNumber = 3
		issue.State = model.IssueStateOpen
	})
	createRouterTestInternalMeta(t, env.db, issueA3.ID, func(meta *model.IssueInternalMeta) {
		completedAt := time.Now().UTC().Add(-24 * time.Hour)
		meta.WorkflowStatus = model.IssueWorkflowStatusDone
		meta.CompletedAt = &completedAt
	})
	createRouterTestIssue(t, env.db, projectA.ID, func(issue *model.Issue) {
		issue.SequenceNumber = 4
		issue.State = model.IssueStateClosed
	})

	createRouterTestIssue(t, env.db, projectB.ID, func(issue *model.Issue) {
		issue.SequenceNumber = 1
		issue.State = model.IssueStateOpen
	})

	createRouterTestIssue(t, env.db, otherProject.ID, func(issue *model.Issue) {
		issue.SequenceNumber = 1
		issue.State = model.IssueStateOpen
	})

	req := httptest.NewRequest(http.MethodGet, "/api/dashboard/overview", nil)
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected dashboard overview 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp dashboardOverviewResponse
	decodeRouterEnvelope(t, rec, &resp)

	got := make(map[string]int, len(resp.OpenIssuesByProject))
	for _, item := range resp.OpenIssuesByProject {
		got[item.ProjectID] = item.OpenIssueCount
	}

	if len(got) != 2 {
		t.Fatalf("expected two visible projects in dashboard overview, got %+v", resp.OpenIssuesByProject)
	}
	if got[projectA.ID] != 2 {
		t.Fatalf("expected project %q to have 2 open issues, got %+v", projectA.Name, resp.OpenIssuesByProject)
	}
	if got[projectB.ID] != 1 {
		t.Fatalf("expected project %q to have 1 open issue, got %+v", projectB.Name, resp.OpenIssuesByProject)
	}
	if _, ok := got[otherProject.ID]; ok {
		t.Fatalf("expected dashboard overview to exclude other users' projects, got %+v", resp.OpenIssuesByProject)
	}
}

func TestRouterDashboardOverview_ReturnsDailyResolvedSeriesWithZeroFilledDates(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "dashboard-series", "dashboard-series@example.com", "Password123")

	projectA := createRouterTestProject(t, env.db, auth.UserID, func(project *model.Project) {
		project.Name = "iOS App"
	})
	projectB := createRouterTestProject(t, env.db, auth.UserID, func(project *model.Project) {
		project.Name = "Android App"
	})
	otherUser := createRouterTestUser(t, env.db, "series-other-user", "series-other-user", "series-other@example.com")
	otherProject := createRouterTestProject(t, env.db, otherUser.ID)

	dayStart := time.Now().UTC().Truncate(24 * time.Hour)
	twoDaysAgo := dayStart.AddDate(0, 0, -2).Add(12 * time.Hour)
	fiveDaysAgo := dayStart.AddDate(0, 0, -5).Add(9 * time.Hour)
	oldCompleted := dayStart.AddDate(0, 0, -35).Add(8 * time.Hour)

	issueA1 := createRouterTestIssue(t, env.db, projectA.ID, func(issue *model.Issue) {
		issue.SequenceNumber = 1
		issue.State = model.IssueStateClosed
	})
	createRouterTestInternalMeta(t, env.db, issueA1.ID, func(meta *model.IssueInternalMeta) {
		meta.WorkflowStatus = model.IssueWorkflowStatusDone
		meta.CompletedAt = &twoDaysAgo
	})

	issueA2 := createRouterTestIssue(t, env.db, projectA.ID, func(issue *model.Issue) {
		issue.SequenceNumber = 2
		issue.State = model.IssueStateClosed
	})
	createRouterTestInternalMeta(t, env.db, issueA2.ID, func(meta *model.IssueInternalMeta) {
		meta.WorkflowStatus = model.IssueWorkflowStatusDone
		meta.CompletedAt = &fiveDaysAgo
	})

	issueB1 := createRouterTestIssue(t, env.db, projectB.ID, func(issue *model.Issue) {
		issue.SequenceNumber = 1
		issue.State = model.IssueStateClosed
	})
	createRouterTestInternalMeta(t, env.db, issueB1.ID, func(meta *model.IssueInternalMeta) {
		meta.WorkflowStatus = model.IssueWorkflowStatusDone
		meta.CompletedAt = &twoDaysAgo
	})

	issueOld := createRouterTestIssue(t, env.db, projectA.ID, func(issue *model.Issue) {
		issue.SequenceNumber = 3
		issue.State = model.IssueStateClosed
	})
	createRouterTestInternalMeta(t, env.db, issueOld.ID, func(meta *model.IssueInternalMeta) {
		meta.WorkflowStatus = model.IssueWorkflowStatusDone
		meta.CompletedAt = &oldCompleted
	})

	issueHidden := createRouterTestIssue(t, env.db, otherProject.ID, func(issue *model.Issue) {
		issue.SequenceNumber = 1
		issue.State = model.IssueStateClosed
	})
	createRouterTestInternalMeta(t, env.db, issueHidden.ID, func(meta *model.IssueInternalMeta) {
		meta.WorkflowStatus = model.IssueWorkflowStatusDone
		meta.CompletedAt = &twoDaysAgo
	})

	req := httptest.NewRequest(http.MethodGet, "/api/dashboard/overview", nil)
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected dashboard overview 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp dashboardOverviewResponse
	decodeRouterEnvelope(t, rec, &resp)

	if len(resp.DailyResolved) != 30 {
		t.Fatalf("expected 30 daily resolved points, got %d", len(resp.DailyResolved))
	}

	wantCounts := map[string]int{
		dayStart.AddDate(0, 0, -5).Format("2006-01-02"): 1,
		dayStart.AddDate(0, 0, -2).Format("2006-01-02"): 2,
	}
	for index, point := range resp.DailyResolved {
		wantDate := dayStart.AddDate(0, 0, -(29 - index)).Format("2006-01-02")
		if point.Date != wantDate {
			t.Fatalf("expected daily resolved date %q at index %d, got %+v", wantDate, index, point)
		}
		wantCount := wantCounts[wantDate]
		if point.ResolvedCount != wantCount {
			t.Fatalf("expected resolved count %d for %s, got %+v", wantCount, wantDate, point)
		}
	}
}

func TestRouterDashboardOverview_ReturnsEmptyStateWhenUserHasNoProjects(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "dashboard-empty", "dashboard-empty@example.com", "Password123")

	req := httptest.NewRequest(http.MethodGet, "/api/dashboard/overview", nil)
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected dashboard overview 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp dashboardOverviewResponse
	decodeRouterEnvelope(t, rec, &resp)

	if len(resp.OpenIssuesByProject) != 0 {
		t.Fatalf("expected empty project aggregation, got %+v", resp.OpenIssuesByProject)
	}
	if len(resp.DailyResolved) != 30 {
		t.Fatalf("expected empty state to still return 30 daily resolved points, got %d", len(resp.DailyResolved))
	}

	dayStart := time.Now().UTC().Truncate(24 * time.Hour)
	for index, point := range resp.DailyResolved {
		wantDate := dayStart.AddDate(0, 0, -(29 - index)).Format("2006-01-02")
		if point.Date != wantDate || point.ResolvedCount != 0 {
			t.Fatalf("expected zero-filled empty state point %q=0 at index %d, got %+v", wantDate, index, point)
		}
	}
}

func TestRouterServesSPAFromWebDist(t *testing.T) {
	webDistDir := t.TempDir()
	indexHTML := []byte("<!doctype html><html><body><div id=\"root\"></div></body></html>")
	assetJS := []byte("console.log('fast_ship')")

	if err := os.MkdirAll(filepath.Join(webDistDir, "assets"), 0o755); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(webDistDir, "index.html"), indexHTML, 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(webDistDir, "assets", "app.js"), assetJS, 0o644); err != nil {
		t.Fatalf("write asset: %v", err)
	}

	env := setupRouterTestEnv(t, func(cfg *config.Config) {
		cfg.Server.WebDistDir = webDistDir
	})

	rootReq := httptest.NewRequest(http.MethodGet, "/", nil)
	rootRec := httptest.NewRecorder()
	env.router.ServeHTTP(rootRec, rootReq)
	if rootRec.Code != http.StatusOK {
		t.Fatalf("expected root 200, got %d: %s", rootRec.Code, rootRec.Body.String())
	}
	if rootRec.Body.String() != string(indexHTML) {
		t.Fatalf("expected index html, got %q", rootRec.Body.String())
	}

	spaReq := httptest.NewRequest(http.MethodGet, "/projects/123", nil)
	spaRec := httptest.NewRecorder()
	env.router.ServeHTTP(spaRec, spaReq)
	if spaRec.Code != http.StatusOK {
		t.Fatalf("expected SPA route 200, got %d: %s", spaRec.Code, spaRec.Body.String())
	}
	if spaRec.Body.String() != string(indexHTML) {
		t.Fatalf("expected SPA fallback html, got %q", spaRec.Body.String())
	}

	assetReq := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	assetRec := httptest.NewRecorder()
	env.router.ServeHTTP(assetRec, assetReq)
	if assetRec.Code != http.StatusOK {
		t.Fatalf("expected asset 200, got %d: %s", assetRec.Code, assetRec.Body.String())
	}
	if assetRec.Body.String() != string(assetJS) {
		t.Fatalf("expected asset body, got %q", assetRec.Body.String())
	}

	missingAssetReq := httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil)
	missingAssetRec := httptest.NewRecorder()
	env.router.ServeHTTP(missingAssetRec, missingAssetReq)
	if missingAssetRec.Code != http.StatusNotFound {
		t.Fatalf("expected missing asset 404, got %d", missingAssetRec.Code)
	}

	apiReq := httptest.NewRequest(http.MethodGet, "/api/unknown", nil)
	apiRec := httptest.NewRecorder()
	env.router.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusNotFound {
		t.Fatalf("expected API 404, got %d", apiRec.Code)
	}
}

func setupRouterTestEnv(t *testing.T, opts ...routerConfigOption) *routerTestEnv {
	return setupRouterTestEnvMaybeLogs(t, false, opts...)
}

func setupLoggedRouterTestEnv(t *testing.T, opts ...routerConfigOption) *routerTestEnv {
	return setupRouterTestEnvMaybeLogs(t, true, opts...)
}

func setupRouterTestEnvMaybeLogs(t *testing.T, captureLogs bool, opts ...routerConfigOption) *routerTestEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	// 与生产 DSN 一致携带 busy_timeout；并发纪律也同生产：单连接池
	// （docs/internal/database.md）。共享缓存内存库在多连接下，两个并发短事务
	// 各自持读锁再升写锁会直接返回 SQLITE_DEADLOCK（extended 6），busy_timeout
	// 等不到持锁方提交，机器人主线/worker/决定并发就会随机 500。
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)

	if err := db.AutoMigrate(
		&model.User{},
		&model.UserGitHubToken{},
		&model.UserAISetting{},
		&model.UserIssuePromptSetting{},
		&model.ApiKey{},
		&model.Project{},
		&model.Version{},
		&model.Issue{},
		&model.IssueGitHubMeta{},
		&model.IssueComment{},
		&model.IssueTimelineEvent{},
		&model.IssueInternalMeta{},
		&model.IssueShipHook{},
		&model.IssueChecklistItem{},
		&model.IssueSyncState{},
		&model.IssueReadState{},
		&model.IssueAsset{},
		&model.IssueDraftAsset{},
		&model.IssueAttachment{},
		&model.Artifact{},
		&model.JWTBlacklist{},
		&model.RefreshToken{},
		&model.IssueCollabDocument{},
		&model.IssuePullRequest{},
		&model.IssueRecommendation{},
		// List 聚合查 github_repo_labels：旧代码吞错掩盖了本环境缺表，
		// INT-187 起标签读库失败按存储故障上报，生产恒有此表。
		&model.GitHubRepoLabel{},
		&model.RecommendationDependency{},
		&model.LogRun{},
		&model.LogRunChunk{},
		&model.LogEntry{},
		&model.Document{},
		&model.ScreenshotScreen{},
		&model.ScreenshotAnnotation{},
		&model.T3Environment{},
		&model.ProjectT3Binding{},
		&model.Notification{},
		&model.GitHubWebhookDelivery{},
		&model.ProjectReviewSettings{},
		&model.ReviewRun{},
		&model.ReviewRunToken{},
		&model.ReviewPullRequest{},
		&model.ReviewAsset{},
		&model.ReviewDebounce{},
		&model.ReviewSeenSHA{},
		&model.QuotaAccount{},
		// 成员与邀请（INT-129）：router 测试的邀请注册通道需要 invites 表。
		&model.Invite{},
		&model.DeploymentSettings{},
		// 代码仓集成（INT-166）。
		&model.ForgeIntegration{},
		// OAuth 2.1 授权服务（INT-222）。
		&model.OAuthClient{},
		&model.OAuthAuthorization{},
		&model.OAuthAuthorizationCode{},
		&model.OAuthAccessToken{},
		&model.OAuthRefreshToken{},
	); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}
	if err := db.AutoMigrate(repository.BotModels()...); err != nil {
		t.Fatalf("migrate bot test db: %v", err)
	}
	if err := repository.EnsureBotSchema(db); err != nil {
		t.Fatalf("ensure bot schema: %v", err)
	}
	if err := repository.EnsureIssueSortNumberSchema(db); err != nil {
		t.Fatalf("ensure issue sort number schema: %v", err)
	}

	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_projects_user_name ON projects(user_id, name)")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_versions_project_version ON versions(project_id, version_number)")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_issues_project_sequence ON issues(project_id, sequence_number)")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_issue_github_meta_project_github_issue ON issue_github_meta(project_id, github_issue_id)")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_issue_github_meta_issue_id ON issue_github_meta(issue_id)")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_issue_comments_issue_github_comment ON issue_comments(issue_id, github_comment_id)")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_issue_timeline_issue_event_key ON issue_timeline_events(issue_id, event_key)")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_issue_pull_requests_issue_pr_v2 ON issue_pull_requests(issue_id, provider, host_key, repo_full_name, number)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_log_entries_run_timestamp ON log_entries(log_run_id, timestamp ASC)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_documents_project_parent ON documents(project_id, parent_id)")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_screenshot_screens_variant ON screenshot_screens(project_id, screen_key, COALESCE(platform,''),COALESCE(locale,''),COALESCE(theme,''))")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_review_runs_combination ON review_runs(project_id, repo_full_name, pr_number, head_sha, kind, instance_id, model, model_options_json)")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_notifications_user_dedup ON notifications(user_id, dedup_key)")

	cfg := &config.Config{
		Server: config.ServerConfig{},
		JWT: config.JWTConfig{
			Secret:      "test-secret",
			ExpireHours: 24,
		},
		Encryption: config.EncryptionConfig{
			Key: "12345678901234567890123456789012",
		},
	}
	for _, opt := range opts {
		opt(cfg)
	}

	fileStorage := storage.NewLocalStorage(filepath.Join(t.TempDir(), "uploads"))

	userRepo := repository.NewUserRepository(db)
	userAISettingRepo := repository.NewUserAISettingRepository(db)
	userIssuePromptRepo := repository.NewUserIssuePromptSettingRepository(db)
	apiKeyRepo := repository.NewApiKeyRepository(db)
	dashboardRepo := repository.NewDashboardRepository(db)
	projectRepo := repository.NewProjectRepository(db)
	githubTokenRepo := repository.NewUserGitHubTokenRepository(db)
	versionRepo := repository.NewVersionRepository(db)
	issueRepo := repository.NewIssueRepository(db)
	issueGitHubMetaRepo := repository.NewIssueGitHubMetaRepository(db)
	issueCommentRepo := repository.NewIssueCommentRepository(db)
	issueTimelineRepo := repository.NewIssueTimelineRepository(db)
	issueInternalMetaRepo := repository.NewIssueInternalMetaRepository(db)
	issueShipHookRepo := repository.NewIssueShipHookRepository(db)
	issueShipHookService := service.NewIssueShipHookService(issueRepo, projectRepo, issueShipHookRepo)
	issueChecklistRepo := repository.NewIssueChecklistRepository(db)
	issueSyncStateRepo := repository.NewIssueSyncStateRepository(db)
	issueAssetRepo := repository.NewIssueAssetRepository(db)
	issueDraftAssetRepo := repository.NewIssueDraftAssetRepository(db)
	issueAttachmentRepo := repository.NewIssueAttachmentRepository(db)
	artifactRepo := repository.NewArtifactRepository(db)
	screenshotRepo := repository.NewScreenshotRepository(db)
	screenshotAnnotationRepo := repository.NewScreenshotAnnotationRepository(db)
	t3EnvironmentRepo := repository.NewT3EnvironmentRepository(db)
	jwtBlacklistRepo := repository.NewJWTBlacklistRepository(db)
	refreshTokenRepo := repository.NewRefreshTokenRepository(db)

	selfLogStore, err := selflog.OpenStore(filepath.Join(t.TempDir(), "self_logs.db"))
	if err != nil {
		t.Fatalf("open self log store: %v", err)
	}
	t.Cleanup(func() { _ = selfLogStore.Close() })
	var selfLogPipeline *selflog.Pipeline
	var appLogger *slog.Logger
	if captureLogs {
		selfLogPipeline, err = selflog.Start(selflog.Options{
			Sink:          selfLogStore,
			Stdout:        slog.NewTextHandler(io.Discard, nil),
			FlushInterval: 5 * time.Millisecond,
			MinLevel:      slog.LevelDebug,
		})
		if err != nil {
			t.Fatalf("start self log pipeline: %v", err)
		}
		t.Cleanup(selfLogPipeline.Close)
		selfLogPipeline.SetOwnerResolver(service.NewSelfLogOwnerResolver(db))
		appLogger = slog.New(selfLogPipeline.Handler())
	}

	authService := service.NewAuthService(userRepo, jwtBlacklistRepo, refreshTokenRepo, cfg, loggerOrNil(appLogger, "auth"))
	// 邀请注册（INT-129）：router 测试覆盖「第二个用户凭邀请注册」通道。
	authService.SetInviteRepository(repository.NewInviteRepository(db))
	aiService := service.NewAIService(userAISettingRepo, issueRepo, issueCommentRepo, projectRepo, cfg, zap.NewNop())
	issuePromptService := service.NewIssuePromptService(userIssuePromptRepo, t3EnvironmentRepo)
	apiKeyService := service.NewApiKeyService(apiKeyRepo, loggerOrNil(appLogger, "api_key"))
	githubTokenService := service.NewGitHubTokenService(githubTokenRepo, cfg, zap.NewNop())
	projectService := service.NewProjectService(projectRepo, versionRepo, issueSyncStateRepo, githubTokenRepo, fileStorage, cfg, zap.NewNop(), nil)
	versionService := service.NewVersionService(versionRepo, projectRepo, githubTokenRepo, fileStorage, cfg, zap.NewNop())
	githubRepoLabelRepo := repository.NewGitHubRepoLabelRepository(db)
	recommendationRepo := repository.NewIssueRecommendationRepository(db)
	issueService := service.NewIssueService(issueRepo, issueGitHubMetaRepo, issueCommentRepo, issueTimelineRepo, issueInternalMetaRepo, issueShipHookService, issueChecklistRepo, issueSyncStateRepo, issueAssetRepo, issueDraftAssetRepo, projectRepo, githubTokenRepo, userRepo, githubRepoLabelRepo, repository.NewIssueReadStateRepository(db), recommendationRepo, repository.NewIssuePullRequestRepository(db), issueAttachmentRepo, fileStorage, cfg, zap.NewNop(), screenshotAnnotationRepo, repository.NewForgeIntegrationRepository(db), nil)
	issueCollabRepo := repository.NewIssueCollabRepository(db)
	logRepo := repository.NewLogRepository(db)
	documentRepo := repository.NewDocumentRepository(db)
	issueCollabService := service.NewIssueCollabService(issueCollabRepo, issueRepo, projectRepo, userRepo)
	recommendationService := service.NewIssueRecommendationService(recommendationRepo, issueRepo, issueInternalMetaRepo, projectRepo)
	logService := service.NewLogService(logRepo, projectRepo)
	documentService := service.NewDocumentService(documentRepo, projectRepo)
	artifactService := service.NewArtifactService(artifactRepo, versionRepo, projectRepo, fileStorage)
	issueAttachmentService := service.NewIssueAttachmentService(issueAttachmentRepo, issueRepo, projectRepo, fileStorage, cfg, zap.NewNop())
	screenshotService := service.NewScreenshotService(screenshotRepo, projectRepo, fileStorage, cfg)
	screenshotAnnotationService := service.NewScreenshotAnnotationService(screenshotAnnotationRepo, screenshotRepo, issueRepo, projectRepo, fileStorage)
	shipService := service.NewShipService(versionRepo, projectRepo, githubTokenRepo, artifactRepo, issueRepo, issueShipHookRepo, issueService, fileStorage, cfg, zap.NewNop())
	mediaProxyService := githubmedia.NewProxyService(filepath.Join(t.TempDir(), "media-cache"))
	t3ShellHub := service.NewT3ShellHub(zap.NewNop())
	t.Cleanup(t3ShellHub.Close)
	t3EnvironmentService := service.NewT3EnvironmentService(t3EnvironmentRepo, cfg, zap.NewNop(), t3ShellHub)
	t3ThreadsService := service.NewT3ThreadsService(t3EnvironmentRepo, cfg, zap.NewNop(), t3ShellHub)
	t3BindingService := service.NewT3BindingService(t3ThreadsService, projectRepo, repository.NewProjectT3BindingRepository(db))
	notificationSink := service.NewNotificationSink(db)
	notificationService := service.NewNotificationService(repository.NewNotificationRepository(db))
	botService := service.NewBotService(db, cfg, zap.NewNop(), projectService, issueService, t3ThreadsService, t3BindingService)
	quotaService := service.NewQuotaService(repository.NewQuotaAccountRepository(db), cfg, zap.NewNop(), nil)
	dashboardService := service.NewDashboardService(dashboardRepo, notificationService, t3ThreadsService, quotaService, botService)
	reviewService := service.NewReviewService(db, projectRepo, repository.NewGitHubWebhookDeliveryRepository(db), notificationSink, nil, nil, nil, nil, nil, nil, cfg, zap.NewNop())
	aiProviderHandler := handler.NewAIProviderHandler(service.NewAIProviderService(db, cfg, zap.NewNop()))

	authHandler := handler.NewAuthHandler(authService, fileStorage, cfg)
	aiHandler := handler.NewAIHandler(aiService)
	issuePromptHandler := handler.NewIssuePromptHandler(issuePromptService)
	apiKeyHandler := handler.NewApiKeyHandler(apiKeyService)
	githubTokenHandler := handler.NewGitHubTokenHandler(githubTokenService)
	dashboardHandler := handler.NewDashboardHandler(dashboardService)
	projectHandler := handler.NewProjectHandler(projectService)
	versionHandler := handler.NewVersionHandler(versionService, shipService)
	issueHandler := handler.NewIssueHandler(issueService, issueShipHookService, issueCollabService)
	issueCollabHandler := handler.NewIssueCollabHandler(issueCollabService)
	recommendationHandler := handler.NewIssueRecommendationHandler(recommendationService)
	logHandler := handler.NewLogHandler(logService)
	documentHandler := handler.NewDocumentHandler(documentService)
	artifactHandler := handler.NewArtifactHandler(artifactService)
	issueAttachmentHandler := handler.NewIssueAttachmentHandler(issueAttachmentService, cfg)
	screenshotHandler := handler.NewScreenshotHandler(screenshotService, cfg)
	screenshotAnnotationHandler := handler.NewScreenshotAnnotationHandler(screenshotAnnotationService)
	mediaProxyHandler := handler.NewGitHubMediaProxyHandler(mediaProxyService)
	t3EnvironmentHandler := handler.NewT3EnvironmentHandler(t3EnvironmentService, t3ThreadsService)
	t3BindingHandler := handler.NewT3BindingHandler(t3BindingService)
	notificationHandler := handler.NewNotificationHandler(notificationService)
	reviewHandler := handler.NewReviewHandler(reviewService)
	reviewAgentHandler := handler.NewReviewAgentHandler(reviewService)
	botHandler := handler.NewBotHandler(botService)
	githubWebhookHandler := handler.NewGitHubWebhookHandler(reviewService, handler.StaticWebhookSecret(""), nil)
	forgeWebhookHandler := handler.NewForgeWebhookHandler(reviewService,
		service.NewForgeClientSource(repository.NewForgeIntegrationRepository(db), cfg, zap.NewNop()))
	quotaHandler := handler.NewQuotaHandler(service.NewQuotaService(repository.NewQuotaAccountRepository(db), cfg, zap.NewNop(), nil))
	deploymentSettingsRepo := repository.NewDeploymentSettingsRepository(db)
	deploymentSettingsService := service.NewDeploymentSettingsService(deploymentSettingsRepo, cfg)
	integrationService := service.NewIntegrationService(deploymentSettingsRepo, cfg, zap.NewNop())
	manifestService := service.NewGitHubAppManifestService(deploymentSettingsRepo, deploymentSettingsService, cfg, zap.NewNop())
	deploymentGitHubAppHandler := handler.NewDeploymentGitHubAppHandler(integrationService, manifestService)
	memberHandler := handler.NewMemberHandler(service.NewMemberService(userRepo, repository.NewInviteRepository(db), nil))
	deploymentSettingsHandler := handler.NewDeploymentSettingsHandler(deploymentSettingsService)
	forgeIntegrationHandler := handler.NewForgeIntegrationHandler(service.NewForgeIntegrationService(repository.NewForgeIntegrationRepository(db), integrationService, cfg, zap.NewNop()))
	oauthService := service.NewOAuthService(repository.NewOAuthRepository(db), userRepo, projectRepo, authService, service.OAuthServiceOptions{
		PublicURL: deploymentSettingsService,
	})
	authService.SetOAuthService(oauthService)
	oauthHandler := handler.NewOAuthHandler(oauthService)
	mcpHandler := handler.NewMCPHandler(service.NewMCPService(issueService, issueCollabService), oauthService)

	selfLogHandler := handler.NewSelfLogHandler(service.NewSelfLogService(selfLogStore))

	r := gin.New()
	// 与生产同序：全局 CORS 先于路由安装，协议路径靠 IsMCPCORSPath 跳过它。
	// 不装这一层，router 层的「协议路径不得回退到通配来源」断言就是空的。
	r.Use(middleware.CORS())
	if captureLogs && appLogger != nil {
		r.Use(middleware.RequestLog(appLogger))
	}
	Setup(r, cfg, authHandler, aiHandler, issuePromptHandler, apiKeyHandler, githubTokenHandler, dashboardHandler, projectHandler, versionHandler, issueHandler, issueCollabHandler, recommendationHandler, logHandler, documentHandler, artifactHandler, issueAttachmentHandler, screenshotHandler, screenshotAnnotationHandler, mediaProxyHandler, t3EnvironmentHandler, t3BindingHandler, notificationHandler, reviewHandler, reviewAgentHandler, reviewService, botHandler, aiProviderHandler, selfLogHandler, githubWebhookHandler, forgeWebhookHandler, quotaHandler, deploymentGitHubAppHandler, memberHandler, deploymentSettingsHandler, forgeIntegrationHandler, mcpHandler, oauthHandler, oauthService, authService, apiKeyRepo)

	return &routerTestEnv{
		router:          r,
		db:              db,
		apiKeyRepo:      apiKeyRepo,
		selfLogStore:    selfLogStore,
		selfLogPipeline: selfLogPipeline,
		botService:      botService,
		oauthService:    oauthService,
	}
}

func loggerOrNil(base *slog.Logger, module string) *slog.Logger {
	if base == nil {
		return nil
	}
	return base.With(slog.String("module", module))
}

func createRouterTestUser(t *testing.T, db *gorm.DB, id, username, email string) *model.User {
	t.Helper()
	user := &model.User{
		ID:           id,
		Username:     username,
		Email:        email,
		PasswordHash: "hashed",
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}
	if err := db.Create(user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	return user
}

func createRouterTestProject(t *testing.T, db *gorm.DB, userID string, opts ...func(*model.Project)) *model.Project {
	t.Helper()
	project := &model.Project{
		ID:                  uuid.NewString(),
		UserID:              userID,
		Name:                "proj-" + uuid.NewString(),
		Description:         "test project",
		GithubOwner:         "owner",
		GithubRepo:          "repo",
		PublicGitHubTokenID: "auto-token",
		CodeGitHubTokenID:   "auto-token",
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	for _, opt := range opts {
		opt(project)
	}
	if project.PublicGitHubTokenID == "auto-token" || project.CodeGitHubTokenID == "auto-token" {
		token := &model.UserGitHubToken{
			ID:               uuid.NewString(),
			UserID:           userID,
			Title:            "auto-token",
			TokenEncrypted:   encryptRouterTestToken(t, "12345678901234567890123456789012", "gh-token"),
			TokenFingerprint: uuid.NewString(),
			TokenPrefix:      "gh-token",
			DetectionStatus:  model.TokenDetectionUnchecked,
			DetectionType:    model.TokenTypeUnknown,
			DetectionScopes:  "[]",
		}
		if err := db.Create(token).Error; err != nil {
			t.Fatalf("create auto token: %v", err)
		}
		if project.PublicGitHubTokenID == "auto-token" {
			project.PublicGitHubTokenID = token.ID
		}
		if project.CodeGitHubTokenID == "auto-token" {
			project.CodeGitHubTokenID = token.ID
		}
	}
	if err := db.Create(project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	return project
}

func encryptRouterTestToken(t *testing.T, key, plaintext string) []byte {
	t.Helper()
	encrypted, err := crypto.Encrypt([]byte(plaintext), []byte(key))
	if err != nil {
		t.Fatalf("encrypt token: %v", err)
	}
	return encrypted
}

func createRouterTestVersion(t *testing.T, db *gorm.DB, projectID string, opts ...func(*model.Version)) *model.Version {
	t.Helper()
	version := &model.Version{
		ID:              uuid.NewString(),
		ProjectID:       projectID,
		VersionNumber:   "v1.0.0",
		Status:          model.VersionStatusPending,
		ReleaseNotes:    "notes",
		TargetCommitish: "main",
		CreatedAt:       time.Now(),
	}
	for _, opt := range opts {
		opt(version)
	}
	if err := db.Create(version).Error; err != nil {
		t.Fatalf("create version: %v", err)
	}
	return version
}

func decodeRouterEnvelope(t *testing.T, rec *httptest.ResponseRecorder, target any) {
	t.Helper()
	var env routerEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if env.Code != 0 {
		t.Fatalf("expected success envelope, got code=%d body=%s", env.Code, rec.Body.String())
	}
	if target != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, target); err != nil {
			t.Fatalf("decode envelope data: %v", err)
		}
	}
}

func TestMediaProxyRequiresAuth(t *testing.T) {
	env := setupRouterTestEnv(t)

	req := httptest.NewRequest(http.MethodGet, "/api/github/media-proxy?url=bad", nil)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMediaProxyAllowsQueryToken(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "media-user", "media@example.com", "Password123")

	req := httptest.NewRequest(http.MethodGet, "/api/github/media-proxy?url=bad&token="+auth.Token, nil)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 after passing auth, got %d: %s", rec.Code, rec.Body.String())
	}
}

type routerAuthResult struct {
	UserID string
	Token  string
}

type dashboardOverviewResponse struct {
	OpenIssuesByProject []dashboardProjectOpenIssuePoint `json:"open_issues_by_project"`
	DailyResolved       []dashboardDailyResolvedPoint    `json:"daily_resolved"`
}

type dashboardProjectOpenIssuePoint struct {
	ProjectID      string `json:"project_id"`
	ProjectName    string `json:"project_name"`
	OpenIssueCount int    `json:"open_issue_count"`
}

type dashboardDailyResolvedPoint struct {
	Date          string `json:"date"`
	ResolvedCount int    `json:"resolved_count"`
}

func registerAndLoginRouterUser(t *testing.T, r *gin.Engine, username, email, password string) routerAuthResult {
	t.Helper()

	registerBody := []byte(`{"username":"` + username + `","email":"` + email + `","password":"` + password + `"}`)
	registerReq := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader(registerBody))
	registerReq.Header.Set("Content-Type", "application/json")
	registerRec := httptest.NewRecorder()
	r.ServeHTTP(registerRec, registerReq)
	if registerRec.Code != http.StatusOK {
		t.Fatalf("register failed: %d %s", registerRec.Code, registerRec.Body.String())
	}

	var registerResp struct {
		Token string `json:"token"`
		User  struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	decodeRouterEnvelope(t, registerRec, &registerResp)

	loginBody := []byte(`{"login":"` + email + `","password":"` + password + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(loginBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	decodeRouterEnvelope(t, rec, &resp)
	return routerAuthResult{
		UserID: registerResp.User.ID,
		Token:  resp.Token,
	}
}

// registerAndLoginInvitedRouterUser 公开注册关闭后（INT-129）的第二个用户注册
// 通道：先以 admin JWT 建邀请，再凭邀请 token 注册并登录。
func registerAndLoginInvitedRouterUser(t *testing.T, r *gin.Engine, adminToken, username, email, password string) routerAuthResult {
	t.Helper()

	inviteReq := httptest.NewRequest(http.MethodPost, "/api/invites", bytes.NewReader([]byte(`{}`)))
	inviteReq.Header.Set("Content-Type", "application/json")
	inviteReq.Header.Set("Authorization", "Bearer "+adminToken)
	inviteRec := httptest.NewRecorder()
	r.ServeHTTP(inviteRec, inviteReq)
	if inviteRec.Code != http.StatusOK {
		t.Fatalf("create invite failed: %d %s", inviteRec.Code, inviteRec.Body.String())
	}
	var inviteResp struct {
		Token string `json:"token"`
	}
	decodeRouterEnvelope(t, inviteRec, &inviteResp)

	registerBody := []byte(`{"username":"` + username + `","email":"` + email + `","password":"` + password + `","invite_token":"` + inviteResp.Token + `"}`)
	registerReq := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader(registerBody))
	registerReq.Header.Set("Content-Type", "application/json")
	registerRec := httptest.NewRecorder()
	r.ServeHTTP(registerRec, registerReq)
	if registerRec.Code != http.StatusOK {
		t.Fatalf("invited register failed: %d %s", registerRec.Code, registerRec.Body.String())
	}
	var registerResp struct {
		User struct {
			ID   string `json:"id"`
			Role string `json:"role"`
		} `json:"user"`
	}
	decodeRouterEnvelope(t, registerRec, &registerResp)
	if registerResp.User.Role != "member" {
		t.Fatalf("expected invited user role=member, got %q", registerResp.User.Role)
	}

	loginBody := []byte(`{"login":"` + email + `","password":"` + password + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(loginBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	decodeRouterEnvelope(t, rec, &resp)
	return routerAuthResult{
		UserID: registerResp.User.ID,
		Token:  resp.Token,
	}
}

// TestRouterValidateInviteEndpoint 邀请校验走 POST /api/auth/invites/validate
// （token 进请求体，不落 URL 路径，避免被请求日志记下明文）：有效回过期时间；
// 无效与请求体缺 token 统一 40432。
func TestRouterValidateInviteEndpoint(t *testing.T) {
	env := setupRouterTestEnv(t)

	// 首个用户即管理员，用它的 JWT 建一枚邀请。
	registerBody := []byte(`{"username":"inv-admin","email":"inv-admin@example.com","password":"Password123"}`)
	registerReq := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader(registerBody))
	registerReq.Header.Set("Content-Type", "application/json")
	registerRec := httptest.NewRecorder()
	env.router.ServeHTTP(registerRec, registerReq)
	if registerRec.Code != http.StatusOK {
		t.Fatalf("register failed: %d %s", registerRec.Code, registerRec.Body.String())
	}
	var registerResp struct {
		Token string `json:"token"`
	}
	decodeRouterEnvelope(t, registerRec, &registerResp)

	inviteReq := httptest.NewRequest(http.MethodPost, "/api/invites", bytes.NewReader([]byte(`{}`)))
	inviteReq.Header.Set("Content-Type", "application/json")
	inviteReq.Header.Set("Authorization", "Bearer "+registerResp.Token)
	inviteRec := httptest.NewRecorder()
	env.router.ServeHTTP(inviteRec, inviteReq)
	if inviteRec.Code != http.StatusOK {
		t.Fatalf("create invite failed: %d %s", inviteRec.Code, inviteRec.Body.String())
	}
	var inviteResp struct {
		Token string `json:"token"`
	}
	decodeRouterEnvelope(t, inviteRec, &inviteResp)

	// 有效 token：200 + expires_at。
	validateBody := []byte(`{"token":"` + inviteResp.Token + `"}`)
	validateReq := httptest.NewRequest(http.MethodPost, "/api/auth/invites/validate", bytes.NewReader(validateBody))
	validateReq.Header.Set("Content-Type", "application/json")
	validateRec := httptest.NewRecorder()
	env.router.ServeHTTP(validateRec, validateReq)
	if validateRec.Code != http.StatusOK {
		t.Fatalf("validate failed: %d %s", validateRec.Code, validateRec.Body.String())
	}
	var validateResp struct {
		ExpiresAt string `json:"expires_at"`
	}
	decodeRouterEnvelope(t, validateRec, &validateResp)
	if validateResp.ExpiresAt == "" {
		t.Fatal("expected expires_at in validate response")
	}

	// 无效 token → 40432。
	badReq := httptest.NewRequest(http.MethodPost, "/api/auth/invites/validate", bytes.NewReader([]byte(`{"token":"no-such-token"}`)))
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	env.router.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusNotFound {
		t.Fatalf("bad token = %d, want 404: %s", badRec.Code, badRec.Body.String())
	}

	// 请求体缺 token（空串）→ 40432。
	emptyReq := httptest.NewRequest(http.MethodPost, "/api/auth/invites/validate", bytes.NewReader([]byte(`{"token":""}`)))
	emptyReq.Header.Set("Content-Type", "application/json")
	emptyRec := httptest.NewRecorder()
	env.router.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusNotFound {
		t.Fatalf("empty token = %d, want 404: %s", emptyRec.Code, emptyRec.Body.String())
	}
}

func createRouterTestIssue(t *testing.T, db *gorm.DB, projectID string, opts ...func(*model.Issue)) *model.Issue {
	t.Helper()

	now := time.Now().UTC()
	issue := &model.Issue{
		ID:             uuid.NewString(),
		ProjectID:      projectID,
		Source:         model.IssueSourceGitHub,
		SequenceNumber: 1,
		State:          model.IssueStateOpen,
		Title:          "Crash on launch",
		Body:           "App crashes",
		AuthorLogin:    "alice",
		CreatedAt:      now.Add(-2 * time.Hour),
		UpdatedAt:      now.Add(-1 * time.Hour),
	}
	for _, opt := range opts {
		opt(issue)
	}
	if err := db.Create(issue).Error; err != nil {
		t.Fatalf("create issue: %v", err)
	}
	return issue
}

func createRouterTestInternalMeta(t *testing.T, db *gorm.DB, issueID string, opts ...func(*model.IssueInternalMeta)) *model.IssueInternalMeta {
	t.Helper()

	now := time.Now().UTC()
	meta := &model.IssueInternalMeta{
		IssueID:         issueID,
		WorkflowStatus:  model.IssueWorkflowStatusTodo,
		UpdatedByUserID: "test-user",
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	for _, opt := range opts {
		opt(meta)
	}
	if err := db.Create(meta).Error; err != nil {
		t.Fatalf("create internal meta: %v", err)
	}
	return meta
}

func TestRouterIssueWritesAcceptAPIKey(t *testing.T) {
	env := setupRouterTestEnv(t)
	user := createRouterTestUser(t, env.db, "user-issue-write", "issuewriter", "issuewriter@example.com")
	project := createRouterTestProject(t, env.db, user.ID)
	issue := createRouterTestIssue(t, env.db, project.ID, func(i *model.Issue) {
		i.Source = model.IssueSourceInternal
		i.Title = "API Key 编辑问题"
	})

	rawKey := "ISSUEWRITEKEY1234567890"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    user.ID,
		Name:      "CI-Writer",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	authHeader := "Bearer " + service.FormatApiKey(rawKey)

	doJSON := func(method, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", authHeader)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		return rec
	}

	// 1. internal-meta (workflow_status)
	rec := doJSON(http.MethodPut, "/api/issues/"+issue.ID+"/internal-meta", []byte(`{"workflow_status":"in_progress"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("internal-meta: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var metaResp struct {
		WorkflowStatus string `json:"workflow_status"`
	}
	decodeRouterEnvelope(t, rec, &metaResp)
	if metaResp.WorkflowStatus != "in_progress" {
		t.Fatalf("internal-meta: expected workflow_status=in_progress, got %q", metaResp.WorkflowStatus)
	}

	// 2. checklist
	rec = doJSON(http.MethodPut, "/api/issues/"+issue.ID+"/checklist", []byte(`{"items":[{"title":"步骤一","is_completed":false},{"title":"步骤二","is_completed":false}]}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("checklist: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. assets
	uploadReq := newRouterMultipartRequest(t, "/api/issues/"+issue.ID+"/assets", "file", "clip.png", routerTestPNGBytes, nil)
	uploadReq.Header.Set("Authorization", authHeader)
	uploadRec := httptest.NewRecorder()
	env.router.ServeHTTP(uploadRec, uploadReq)
	if uploadRec.Code != http.StatusOK {
		t.Fatalf("assets: expected 200, got %d: %s", uploadRec.Code, uploadRec.Body.String())
	}
}

func TestRouterIssueWriteRejectsCrossUserAPIKey(t *testing.T) {
	env := setupRouterTestEnv(t)
	owner := createRouterTestUser(t, env.db, "user-issue-owner", "issueowner", "issueowner@example.com")
	intruder := createRouterTestUser(t, env.db, "user-issue-intruder", "issueintruder", "issueintruder@example.com")
	ownerProject := createRouterTestProject(t, env.db, owner.ID)
	issue := createRouterTestIssue(t, env.db, ownerProject.ID, func(i *model.Issue) {
		i.Source = model.IssueSourceInternal
	})

	rawKey := "INTRUDERKEY1234567890123"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    intruder.ID,
		Name:      "CI-Intruder",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	authHeader := "Bearer " + service.FormatApiKey(rawKey)

	cases := []struct {
		name string
		req  *http.Request
	}{
		{"internal-meta", httptest.NewRequest(http.MethodPut, "/api/issues/"+issue.ID+"/internal-meta", bytes.NewReader([]byte(`{"workflow_status":"done"}`)))},
		{"checklist", httptest.NewRequest(http.MethodPut, "/api/issues/"+issue.ID+"/checklist", bytes.NewReader([]byte(`{"items":[]}`)))},
		{"assets", newRouterMultipartRequest(t, "/api/issues/"+issue.ID+"/assets", "file", "clip.png", routerTestPNGBytes, nil)},
		{"checklist-suggestions", httptest.NewRequest(http.MethodPost, "/api/issues/"+issue.ID+"/checklist-suggestions", nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Header.Set("Authorization", authHeader)
			if tc.req.Header.Get("Content-Type") == "" {
				tc.req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, tc.req)
			// 跨用户访问他人 Issue -> projectRepo 按 user_id 过滤 NotFound -> 404；若 middleware 退回 RequireJWT 则会是 403。
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s: expected 404 for cross-user API key, got %d: %s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestRouterCollabWritesRequireApiKey(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "collab-jwt", "collabjwt@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID)
	issue := createRouterTestIssue(t, env.db, project.ID)

	rawKey := "COLLABROUTERKEY12345678"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    auth.UserID,
		Name:      "CI-Collab",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	apiKeyAuth := "Bearer " + service.FormatApiKey(rawKey)
	jwtAuth := "Bearer " + auth.Token

	doReq := func(method, authHeader, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", authHeader)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		return rec
	}

	consensusPath := "/api/issues/" + issue.ID + "/collab/consensus"

	// JWT 写 → 403（仅限 API Key）
	if rec := doReq(http.MethodPut, jwtAuth, consensusPath, []byte(`{"body":"共识"}`)); rec.Code != http.StatusForbidden {
		t.Fatalf("JWT write consensus expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// API Key 写 → 200
	if rec := doReq(http.MethodPut, apiKeyAuth, consensusPath, []byte(`{"body":"达成本阶段共识"}`)); rec.Code != http.StatusOK {
		t.Fatalf("API key write consensus expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// GET 两类凭证均可，结构为 {consensus, summary}
	getRec := doReq(http.MethodGet, jwtAuth, "/api/issues/"+issue.ID+"/collab", nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET collab expected 200, got %d: %s", getRec.Code, getRec.Body.String())
	}
	var area struct {
		Consensus *struct {
			Body string `json:"body"`
		} `json:"consensus"`
		Summary *struct {
			Body string `json:"body"`
		} `json:"summary"`
	}
	decodeRouterEnvelope(t, getRec, &area)
	if area.Consensus == nil || area.Consensus.Body != "达成本阶段共识" {
		t.Fatalf("expected consensus after write, got %+v", area.Consensus)
	}
	if area.Summary != nil {
		t.Fatalf("expected nil summary before write, got %+v", area.Summary)
	}

	// 旧路径 suggestions/plan/review 的 PUT 与 DELETE 均应 404
	for _, path := range []string{
		"/api/issues/" + issue.ID + "/collab/suggestions",
		"/api/issues/" + issue.ID + "/collab/plan",
		"/api/issues/" + issue.ID + "/collab/review",
	} {
		if rec := doReq(http.MethodPut, apiKeyAuth, path, []byte(`{"body":"x"}`)); rec.Code != http.StatusNotFound {
			t.Fatalf("legacy PUT %s expected 404, got %d: %s", path, rec.Code, rec.Body.String())
		}
		if rec := doReq(http.MethodDelete, apiKeyAuth, path, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("legacy DELETE %s expected 404, got %d: %s", path, rec.Code, rec.Body.String())
		}
	}

	// DELETE area / consensus / summary 幂等 200
	for _, path := range []string{
		"/api/issues/" + issue.ID + "/collab",
		"/api/issues/" + issue.ID + "/collab/consensus",
		"/api/issues/" + issue.ID + "/collab/summary",
	} {
		if rec := doReq(http.MethodDelete, apiKeyAuth, path, nil); rec.Code != http.StatusOK {
			t.Fatalf("API key DELETE %s expected 200, got %d: %s", path, rec.Code, rec.Body.String())
		}
	}
}

func newRouterMultipartRequest(t *testing.T, target, fieldName, fileName string, content []byte, extra map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile(fieldName, fileName)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	for key, value := range extra {
		if err := writer.WriteField(key, value); err != nil {
			t.Fatalf("write field: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, target, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestRouterIssueCreateCommentRejectsAPIKey(t *testing.T) {
	env := setupRouterTestEnv(t)
	user := createRouterTestUser(t, env.db, "user-comment", "commenter", "commenter@example.com")
	project := createRouterTestProject(t, env.db, user.ID)
	issue := createRouterTestIssue(t, env.db, project.ID, func(i *model.Issue) {
		i.Source = model.IssueSourceInternal
	})

	rawKey := "COMMENTKEY1234567890123"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    user.ID,
		Name:      "CI-Comment",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/issues/"+issue.ID+"/comments", bytes.NewReader([]byte(`{"body":"通过 API Key 评论"}`)))
	req.Header.Set("Authorization", "Bearer "+service.FormatApiKey(rawKey))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for API Key comment, got %d: %s", rec.Code, rec.Body.String())
	}
	var envelope routerEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if envelope.Code != errs.ErrApiKeyForbidden.Code {
		t.Fatalf("expected code %d, got %d", errs.ErrApiKeyForbidden.Code, envelope.Code)
	}
}

func TestRouterBatchCloseRejectsAPIKey(t *testing.T) {
	env := setupRouterTestEnv(t)
	user := createRouterTestUser(t, env.db, "user-batch-close", "batchclose", "batchclose@example.com")

	rawKey := "BATCHCLOSEKEY1234567890"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    user.ID,
		Name:      "CI-Batch",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/issues/batch-close", nil)
	req.Header.Set("Authorization", "Bearer "+service.FormatApiKey(rawKey))
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for API Key batch-close, got %d: %s", rec.Code, rec.Body.String())
	}
	var envelope routerEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if envelope.Code != errs.ErrApiKeyForbidden.Code {
		t.Fatalf("expected code %d, got %d", errs.ErrApiKeyForbidden.Code, envelope.Code)
	}
}

// INT-246：全局批量关闭仅 JWT——静态段优先于 :iid，JWT 请求能路由到 handler
// （空 items 由 service 判 400，证明请求穿透中间件到达业务层而非 404）。
func TestRouterBatchCloseRoutesJWTToHandler(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "batchjwt", "batchjwt@example.com", "password-123")

	req := httptest.NewRequest(http.MethodPost, "/api/issues/batch-close", bytes.NewReader([]byte(`{"items":[]}`)))
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty items, got %d: %s", rec.Code, rec.Body.String())
	}
	var envelope routerEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if envelope.Code != errs.ErrInvalidParams.Code {
		t.Fatalf("expected code %d, got %d", errs.ErrInvalidParams.Code, envelope.Code)
	}
}

func TestRouterLogWritesRequireApiKey(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "log-jwt", "logjwt@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID)

	rawKey := "LOGROUTERKEY1234567890"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    auth.UserID,
		Name:      "CI-Logs",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	apiKeyAuth := "Bearer " + service.FormatApiKey(rawKey)
	jwtAuth := "Bearer " + auth.Token

	uploadBody := []byte(`{"run_id":"run-1","chunk_id":"chunk-1","source":"smux","description":"run note","entries":[{"timestamp":"2026-06-29T12:00:00Z","level":"info","message":"hello"}]}`)
	uploadPath := "/api/projects/" + project.ID + "/logs"

	doReq := func(method, authHeader, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", authHeader)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		return rec
	}

	rec := doReq(http.MethodPost, jwtAuth, uploadPath, uploadBody)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("JWT upload expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	var forbidden routerEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &forbidden); err != nil {
		t.Fatalf("decode forbidden: %v", err)
	}
	if forbidden.Code != errs.ErrApiKeyRequired.Code {
		t.Fatalf("expected code %d, got %d", errs.ErrApiKeyRequired.Code, forbidden.Code)
	}

	if rec = doReq(http.MethodPost, apiKeyAuth, uploadPath, uploadBody); rec.Code != http.StatusOK {
		t.Fatalf("API key upload expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var uploadResult struct {
		RunID       string `json:"run_id"`
		Description string `json:"description"`
	}
	decodeRouterEnvelope(t, rec, &uploadResult)
	if uploadResult.Description != "run note" {
		t.Fatalf("expected description in upload response, got %q", uploadResult.Description)
	}

	runPath := "/api/projects/" + project.ID + "/log-runs/" + uploadResult.RunID
	getRec := doReq(http.MethodGet, jwtAuth, runPath, nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("JWT get run expected 200, got %d: %s", getRec.Code, getRec.Body.String())
	}
	var runDetail struct {
		RunID       string `json:"run_id"`
		Description string `json:"description"`
	}
	decodeRouterEnvelope(t, getRec, &runDetail)
	if runDetail.Description != "run note" {
		t.Fatalf("expected description in get run, got %q", runDetail.Description)
	}

	apiKeyGetRec := doReq(http.MethodGet, apiKeyAuth, runPath, nil)
	if apiKeyGetRec.Code != http.StatusOK {
		t.Fatalf("API key get run expected 200, got %d: %s", apiKeyGetRec.Code, apiKeyGetRec.Body.String())
	}

	if rec := doReq(http.MethodGet, apiKeyAuth, "/api/projects/"+project.ID+"/log-runs/missing-run", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing run expected 404, got %d: %s", rec.Code, rec.Body.String())
	}

	if rec := doReq(http.MethodGet, apiKeyAuth, "/api/log-batches/legacy", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("legacy log-batches route expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, apiKeyAuth, "/api/projects/"+project.ID+"/log-batches", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("legacy project log-batches route expected 404, got %d: %s", rec.Code, rec.Body.String())
	}

	listPath := "/api/projects/" + project.ID + "/logs"
	if rec := doReq(http.MethodGet, jwtAuth, listPath, nil); rec.Code != http.StatusOK {
		t.Fatalf("JWT list expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, apiKeyAuth, listPath, nil); rec.Code != http.StatusOK {
		t.Fatalf("API key list expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	delRec := doReq(http.MethodDelete, apiKeyAuth, runPath, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("API key delete run expected 200, got %d: %s", delRec.Code, delRec.Body.String())
	}

	reuploadBody := []byte(`{"run_id":"run-1","chunk_id":"chunk-2","source":"smux","description":"run note","entries":[{"timestamp":"2026-06-29T12:00:00Z","level":"info","message":"hello"}]}`)
	clearRec := doReq(http.MethodPost, apiKeyAuth, uploadPath, reuploadBody)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("re-upload expected 200, got %d: %s", clearRec.Code, clearRec.Body.String())
	}
	decodeRouterEnvelope(t, clearRec, &uploadResult)

	projectClearRec := doReq(http.MethodDelete, jwtAuth, "/api/projects/"+project.ID+"/logs", nil)
	if projectClearRec.Code != http.StatusOK {
		t.Fatalf("JWT clear project logs expected 200, got %d: %s", projectClearRec.Code, projectClearRec.Body.String())
	}
}

func TestRouterLogUploadRejectsCrossUserAPIKey(t *testing.T) {
	env := setupRouterTestEnv(t)
	owner := createRouterTestUser(t, env.db, "user-log-owner", "logowner", "logowner@example.com")
	intruder := createRouterTestUser(t, env.db, "user-log-intruder", "logintruder", "logintruder@example.com")
	project := createRouterTestProject(t, env.db, owner.ID)

	rawKey := "LOGINTRUDERKEY123456789"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    intruder.ID,
		Name:      "CI-Log-Intruder",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}

	body := []byte(`{"run_id":"run-x","chunk_id":"chunk-1","entries":[{"timestamp":"2026-06-29T12:00:00Z","level":"info","message":"x"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/api/projects/"+project.ID+"/logs", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+service.FormatApiKey(rawKey))
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-user upload, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRouterDocumentCRUDJWTAndAPIKey(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "doc-user", "docuser@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID)

	rawKey := "DOCROUTERKEY1234567890"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    auth.UserID,
		Name:      "CI-Docs",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	apiKeyAuth := "Bearer " + service.FormatApiKey(rawKey)
	jwtAuth := "Bearer " + auth.Token

	doReq := func(method, authHeader, path string, body []byte) *httptest.ResponseRecorder {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req := httptest.NewRequest(method, path, reader)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", authHeader)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		return rec
	}

	if rec := doReq(http.MethodGet, "", "/api/projects/"+project.ID+"/documents", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth list expected 401, got %d", rec.Code)
	}

	createBody := []byte(`{"title":"Root Doc","body":"md body"}`)
	rec := doReq(http.MethodPost, jwtAuth, "/api/projects/"+project.ID+"/documents", createBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("JWT create expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var root struct {
		ID       string  `json:"id"`
		Title    string  `json:"title"`
		Body     string  `json:"body"`
		ParentID *string `json:"parent_id"`
	}
	decodeRouterEnvelope(t, rec, &root)
	if root.Title != "Root Doc" || root.Body != "md body" || root.ParentID != nil {
		t.Fatalf("unexpected root: %+v", root)
	}

	childBody := []byte(`{"title":"Child","parent_id":"` + root.ID + `"}`)
	rec = doReq(http.MethodPost, apiKeyAuth, "/api/projects/"+project.ID+"/documents", childBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("API key create child expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var child struct {
		ID       string  `json:"id"`
		ParentID *string `json:"parent_id"`
	}
	decodeRouterEnvelope(t, rec, &child)
	if child.ParentID == nil || *child.ParentID != root.ID {
		t.Fatalf("unexpected child: %+v", child)
	}

	listRec := doReq(http.MethodGet, apiKeyAuth, "/api/projects/"+project.ID+"/documents", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list expected 200, got %d: %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), `"body"`) {
		t.Fatalf("list response should not include body key: %s", listRec.Body.String())
	}

	getRec := doReq(http.MethodGet, jwtAuth, "/api/documents/"+root.ID, nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("get expected 200, got %d: %s", getRec.Code, getRec.Body.String())
	}

	updateBody := []byte(`{"title":"Root Updated","body":"","parent_id":null}`)
	moveBody := []byte(`{"parent_id":null}`)
	moveRec := doReq(http.MethodPut, apiKeyAuth, "/api/documents/"+child.ID, moveBody)
	if moveRec.Code != http.StatusOK {
		t.Fatalf("move to root expected 200, got %d: %s", moveRec.Code, moveRec.Body.String())
	}
	var moved struct {
		ParentID *string `json:"parent_id"`
	}
	decodeRouterEnvelope(t, moveRec, &moved)
	if moved.ParentID != nil {
		t.Fatalf("expected null parent, got %+v", moved.ParentID)
	}

	updateRec := doReq(http.MethodPut, jwtAuth, "/api/documents/"+root.ID, updateBody)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("update expected 200, got %d: %s", updateRec.Code, updateRec.Body.String())
	}

	reattach := []byte(`{"parent_id":"` + root.ID + `"}`)
	if rec := doReq(http.MethodPut, jwtAuth, "/api/documents/"+child.ID, reattach); rec.Code != http.StatusOK {
		t.Fatalf("reattach expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	delRec := doReq(http.MethodDelete, apiKeyAuth, "/api/documents/"+root.ID, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete expected 200, got %d: %s", delRec.Code, delRec.Body.String())
	}
	if rec := doReq(http.MethodGet, jwtAuth, "/api/documents/"+child.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("cascaded child expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRouterDocumentRejectsOversizedBody(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "doc-big", "docbig@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID)

	body := []byte(`{"title":"big","body":"` + strings.Repeat("a", 1<<20) + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/projects/"+project.ID+"/documents", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRouterIssueShipHookJWTWritesAndAPIKeyReads(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "ship-hook-jwt", "shiphook@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID)
	issue := createRouterTestIssue(t, env.db, project.ID, func(i *model.Issue) {
		i.Source = model.IssueSourceInternal
	})

	jwtAuth := "Bearer " + auth.Token
	putReq := httptest.NewRequest(http.MethodPut, "/api/issues/"+issue.ID+"/ship-hook", bytes.NewReader([]byte(`{"workflow_status":"done","close":true}`)))
	putReq.Header.Set("Content-Type", "application/json")
	putReq.Header.Set("Authorization", jwtAuth)
	putRec := httptest.NewRecorder()
	env.router.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("jwt put ship-hook: expected 200, got %d: %s", putRec.Code, putRec.Body.String())
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/api/issues/"+issue.ID+"/ship-hook", nil)
	delReq.Header.Set("Authorization", jwtAuth)
	delRec := httptest.NewRecorder()
	env.router.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("jwt delete ship-hook: expected 200, got %d: %s", delRec.Code, delRec.Body.String())
	}

	putReq2 := httptest.NewRequest(http.MethodPut, "/api/issues/"+issue.ID+"/ship-hook", bytes.NewReader([]byte(`{"workflow_status":"todo"}`)))
	putReq2.Header.Set("Content-Type", "application/json")
	putReq2.Header.Set("Authorization", jwtAuth)
	putRec2 := httptest.NewRecorder()
	env.router.ServeHTTP(putRec2, putReq2)
	if putRec2.Code != http.StatusOK {
		t.Fatalf("jwt put ship-hook seed: expected 200, got %d: %s", putRec2.Code, putRec2.Body.String())
	}

	rawKey := "SHIPHOOKREADKEY12345678"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    auth.UserID,
		Name:      "CI-ShipHook",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/api/issues/"+issue.ID, nil)
	getReq.Header.Set("Authorization", "Bearer "+service.FormatApiKey(rawKey))
	getRec := httptest.NewRecorder()
	env.router.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("api key get issue: expected 200, got %d: %s", getRec.Code, getRec.Body.String())
	}
	var issueResp struct {
		ShipHook *struct {
			Status          string `json:"status"`
			CommentEnabled  bool   `json:"comment_enabled"`
			CloseEnabled    bool   `json:"close_enabled"`
			WorkflowEnabled bool   `json:"workflow_enabled"`
			WorkflowStatus  string `json:"workflow_status"`
		} `json:"ship_hook"`
	}
	decodeRouterEnvelope(t, getRec, &issueResp)
	if issueResp.ShipHook == nil || issueResp.ShipHook.Status != "pending" || issueResp.ShipHook.WorkflowStatus != "todo" {
		t.Fatalf("expected ship_hook on api key get, got %+v", issueResp.ShipHook)
	}
	if !issueResp.ShipHook.WorkflowEnabled || issueResp.ShipHook.CommentEnabled || issueResp.ShipHook.CloseEnabled {
		t.Fatalf("expected only workflow enabled, got %+v", issueResp.ShipHook)
	}
}

func TestRouterIssueShipHookRejectsAPIKeyWrites(t *testing.T) {
	env := setupRouterTestEnv(t)
	user := createRouterTestUser(t, env.db, "ship-hook-owner", "shipowner", "shipowner@example.com")
	project := createRouterTestProject(t, env.db, user.ID)
	issue := createRouterTestIssue(t, env.db, project.ID, func(i *model.Issue) {
		i.Source = model.IssueSourceInternal
	})

	rawKey := "SHIPHOOKWRITEKEY1234567"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    user.ID,
		Name:      "CI-ShipHookWrite",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	authHeader := "Bearer " + service.FormatApiKey(rawKey)

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   []byte
	}{
		{"put", http.MethodPut, "/api/issues/" + issue.ID + "/ship-hook", []byte(`{"workflow_status":"done"}`)},
		{"delete", http.MethodDelete, "/api/issues/" + issue.ID + "/ship-hook", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req *http.Request
			if tc.body != nil {
				req = httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
			} else {
				req = httptest.NewRequest(tc.method, tc.path, http.NoBody)
			}
			req.Header.Set("Authorization", authHeader)
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
			}
			var envelope routerEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("decode envelope: %v", err)
			}
			if envelope.Code != errs.ErrApiKeyForbidden.Code {
				t.Fatalf("expected code %d, got %d", errs.ErrApiKeyForbidden.Code, envelope.Code)
			}
		})
	}
}

func TestRouterIssueMarkReadConsumesUnread(t *testing.T) {
	env := setupRouterTestEnv(t)

	registerBody := []byte(`{"username":"markreader","email":"markreader@example.com","password":"Password123"}`)
	registerReq := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader(registerBody))
	registerReq.Header.Set("Content-Type", "application/json")
	registerRec := httptest.NewRecorder()
	env.router.ServeHTTP(registerRec, registerReq)
	if registerRec.Code != http.StatusOK {
		t.Fatalf("expected register 200, got %d: %s", registerRec.Code, registerRec.Body.String())
	}
	var registerResp struct {
		Token string `json:"token"`
		User  struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	decodeRouterEnvelope(t, registerRec, &registerResp)

	project := createRouterTestProject(t, env.db, registerResp.User.ID)
	issue := createRouterTestIssue(t, env.db, project.ID)
	base := time.Now().UTC().Add(-24 * time.Hour)
	seedComment := func(githubCommentID int64, body string, createdAt time.Time) {
		if err := env.db.Create(&model.IssueComment{
			ID:              uuid.NewString(),
			IssueID:         issue.ID,
			Source:          model.IssueSourceGitHub,
			GitHubCommentID: githubCommentID,
			Body:            body,
			AuthorLogin:     "bob",
			GitHubCreatedAt: createdAt,
			GitHubUpdatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("create comment: %v", err)
		}
	}
	seedComment(1, "最早的一条", base)
	seedComment(2, model.FastShipHookCommentMarker+"ship-1 -->", base.Add(time.Hour))
	seedComment(3, "最新的一条", base.Add(2*time.Hour))

	type listedIssue struct {
		ID                  string `json:"id"`
		UnreadCommentsCount int    `json:"unread_comments_count"`
	}
	listIssues := func() []listedIssue {
		req := httptest.NewRequest(http.MethodGet, "/api/projects/"+project.ID+"/issues", nil)
		req.Header.Set("Authorization", "Bearer "+registerResp.Token)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected list 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var data struct {
			Items []listedIssue `json:"items"`
		}
		decodeRouterEnvelope(t, rec, &data)
		return data.Items
	}

	// 打开详情前：未读 = 2，发货钩子留言不计入
	items := listIssues()
	if len(items) != 1 || items[0].UnreadCommentsCount != 2 {
		t.Fatalf("unexpected unread list: %+v", items)
	}

	// API Key 不消未读
	rawKey := "MARKREADKEY1234567890123"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    registerResp.User.ID,
		Name:      "CI-MarkRead",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	apiKeyReq := httptest.NewRequest(http.MethodPost, "/api/issues/"+issue.ID+"/read", nil)
	apiKeyReq.Header.Set("Authorization", "Bearer "+service.FormatApiKey(rawKey))
	apiKeyRec := httptest.NewRecorder()
	env.router.ServeHTTP(apiKeyRec, apiKeyReq)
	if apiKeyRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for API Key mark-read, got %d: %s", apiKeyRec.Code, apiKeyRec.Body.String())
	}

	// JWT mark-read 成功后未读清零
	readReq := httptest.NewRequest(http.MethodPost, "/api/issues/"+issue.ID+"/read", nil)
	readReq.Header.Set("Authorization", "Bearer "+registerResp.Token)
	readRec := httptest.NewRecorder()
	env.router.ServeHTTP(readRec, readReq)
	if readRec.Code != http.StatusOK {
		t.Fatalf("expected mark-read 200, got %d: %s", readRec.Code, readRec.Body.String())
	}
	items = listIssues()
	if len(items) != 1 || items[0].UnreadCommentsCount != 0 {
		t.Fatalf("unread should be consumed after mark-read: %+v", items)
	}
}

func TestRouterIssueRecommendationEndpoints(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "rec-user", "rec@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID)
	issue := createRouterTestIssue(t, env.db, project.ID)
	dep := createRouterTestIssue(t, env.db, project.ID, func(i *model.Issue) {
		i.SequenceNumber = 2
	})

	rawKey := "RECROUTERKEY123456789"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    auth.UserID,
		Name:      "CI-Rec",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	apiKeyAuth := "Bearer " + service.FormatApiKey(rawKey)
	jwtAuth := "Bearer " + auth.Token
	recPath := "/api/issues/" + issue.ID + "/recommendation"

	doReq := func(method, authHeader, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", authHeader)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		return rec
	}

	// JWT 写推荐被拒：40303
	jwtRec := doReq(http.MethodPut, jwtAuth, recPath, []byte(`{"reason":"先做这个"}`))
	if jwtRec.Code != http.StatusForbidden {
		t.Fatalf("JWT upsert expected 403, got %d: %s", jwtRec.Code, jwtRec.Body.String())
	}
	var forbidden routerEnvelope
	if err := json.Unmarshal(jwtRec.Body.Bytes(), &forbidden); err != nil {
		t.Fatalf("decode forbidden: %v", err)
	}
	if forbidden.Code != errs.ErrApiKeyRequired.Code {
		t.Fatalf("expected code %d, got %d", errs.ErrApiKeyRequired.Code, forbidden.Code)
	}

	// API Key 写入 + 依赖
	upsertRec := doReq(http.MethodPut, apiKeyAuth, recPath, []byte(`{"reason":"先做这个","priority":"high","dependencies":["`+dep.ID+`"]}`))
	if upsertRec.Code != http.StatusOK {
		t.Fatalf("API key upsert expected 200, got %d: %s", upsertRec.Code, upsertRec.Body.String())
	}
	var upsertResult struct {
		Reason    string `json:"reason"`
		Priority  string `json:"priority"`
		CreatedBy string `json:"created_by"`
		Issue     struct {
			ID string `json:"id"`
		} `json:"issue"`
		Dependencies []struct {
			IssueID string `json:"issue_id"`
		} `json:"dependencies"`
	}
	decodeRouterEnvelope(t, upsertRec, &upsertResult)
	if upsertResult.Priority != "high" || upsertResult.CreatedBy != "CI-Rec" || len(upsertResult.Dependencies) != 1 || upsertResult.Dependencies[0].IssueID != dep.ID {
		t.Fatalf("unexpected upsert response: %+v", upsertResult)
	}

	// JWT 与 API Key 均可读取列表
	var listResult struct {
		Items []struct {
			Issue struct {
				ID string `json:"id"`
			} `json:"issue"`
		} `json:"items"`
	}
	listRec := doReq(http.MethodGet, jwtAuth, "/api/recommendations?project_id="+project.ID, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("JWT list expected 200, got %d: %s", listRec.Code, listRec.Body.String())
	}
	decodeRouterEnvelope(t, listRec, &listResult)
	if len(listResult.Items) != 1 || listResult.Items[0].Issue.ID != issue.ID {
		t.Fatalf("unexpected list items: %+v", listResult.Items)
	}
	apiKeyListRec := doReq(http.MethodGet, apiKeyAuth, "/api/recommendations", nil)
	if apiKeyListRec.Code != http.StatusOK {
		t.Fatalf("API key list expected 200, got %d: %s", apiKeyListRec.Code, apiKeyListRec.Body.String())
	}

	// 删除后再删返回 40411
	if rec := doReq(http.MethodDelete, jwtAuth, recPath, nil); rec.Code != http.StatusOK {
		t.Fatalf("JWT delete expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	againRec := doReq(http.MethodDelete, apiKeyAuth, recPath, nil)
	if againRec.Code != http.StatusNotFound {
		t.Fatalf("repeat delete expected 404, got %d: %s", againRec.Code, againRec.Body.String())
	}
	var notFound routerEnvelope
	if err := json.Unmarshal(againRec.Body.Bytes(), &notFound); err != nil {
		t.Fatalf("decode not found: %v", err)
	}
	if notFound.Code != errs.ErrRecommendationNotFound.Code {
		t.Fatalf("expected code %d, got %d", errs.ErrRecommendationNotFound.Code, notFound.Code)
	}
}

func TestRouterIssueRecommendationDefer(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "defer-user", "defer@example.com", "Password123")
	project := createRouterTestProject(t, env.db, auth.UserID)
	issue := createRouterTestIssue(t, env.db, project.ID)

	rawKey := "RECDeferKEY1234567890"
	if err := env.apiKeyRepo.Create(&model.ApiKey{
		ID:        uuid.NewString(),
		UserID:    auth.UserID,
		Name:      "CI-Defer",
		KeyPrefix: rawKey[:8],
		KeyHash:   service.HashApiKey(rawKey),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	apiKeyAuth := "Bearer " + service.FormatApiKey(rawKey)
	jwtAuth := "Bearer " + auth.Token
	recPath := "/api/issues/" + issue.ID + "/recommendation"
	deferPath := recPath + "/defer"

	doReq := func(method, authHeader, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", authHeader)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		return rec
	}
	expectErrCode := func(rec *httptest.ResponseRecorder, wantHTTP, wantCode int, label string) {
		t.Helper()
		if rec.Code != wantHTTP {
			t.Fatalf("%s: expected %d, got %d: %s", label, wantHTTP, rec.Code, rec.Body.String())
		}
		var env routerEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("%s: decode envelope: %v", label, err)
		}
		if env.Code != wantCode {
			t.Fatalf("%s: expected code %d, got %d", label, wantCode, env.Code)
		}
	}

	// 推荐不存在时 defer → 40411
	expectErrCode(doReq(http.MethodPut, jwtAuth, deferPath, nil), http.StatusNotFound, errs.ErrRecommendationNotFound.Code, "defer missing rec")

	// API Key 调 defer/restore 被 RequireJWT 拒绝 → 40301
	expectErrCode(doReq(http.MethodPut, apiKeyAuth, deferPath, nil), http.StatusForbidden, errs.ErrApiKeyForbidden.Code, "api-key defer")
	expectErrCode(doReq(http.MethodDelete, apiKeyAuth, deferPath, nil), http.StatusForbidden, errs.ErrApiKeyForbidden.Code, "api-key restore")

	if rec := doReq(http.MethodPut, apiKeyAuth, recPath, []byte(`{"reason":"先做这个","priority":"high"}`)); rec.Code != http.StatusOK {
		t.Fatalf("seed upsert expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	type recItem struct {
		Status     string  `json:"status"`
		DeferredAt *string `json:"deferred_at"`
		DeferNote  *string `json:"defer_note"`
		Reason     string  `json:"reason"`
	}

	// JWT defer 带 note → 200，响应含 status/deferred_at/defer_note
	deferRec := doReq(http.MethodPut, jwtAuth, deferPath, []byte(`{"note":"下周再看"}`))
	if deferRec.Code != http.StatusOK {
		t.Fatalf("defer expected 200, got %d: %s", deferRec.Code, deferRec.Body.String())
	}
	var deferred recItem
	decodeRouterEnvelope(t, deferRec, &deferred)
	if deferred.Status != "deferred" || deferred.DeferredAt == nil || deferred.DeferNote == nil || *deferred.DeferNote != "下周再看" || deferred.Reason != "先做这个" {
		t.Fatalf("unexpected defer response: %+v", deferred)
	}

	// 延后项：API Key 再 PUT → 40911
	expectErrCode(doReq(http.MethodPut, apiKeyAuth, recPath, []byte(`{"reason":"再推荐"}`)), http.StatusConflict, errs.ErrRecommendationDeferred.Code, "api-key upsert deferred")

	// 延后项：API Key DELETE → 40911；JWT DELETE → 200（彻底移除）
	expectErrCode(doReq(http.MethodDelete, apiKeyAuth, recPath, nil), http.StatusConflict, errs.ErrRecommendationDeferred.Code, "api-key delete deferred")

	// GET 列表中延后项仍返回且带三字段
	listRec := doReq(http.MethodGet, jwtAuth, "/api/recommendations?project_id="+project.ID, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list expected 200, got %d: %s", listRec.Code, listRec.Body.String())
	}
	var listResult struct {
		Items []recItem `json:"items"`
	}
	decodeRouterEnvelope(t, listRec, &listResult)
	if len(listResult.Items) != 1 || listResult.Items[0].Status != "deferred" {
		t.Fatalf("expected deferred item in list, got %+v", listResult.Items)
	}

	// JWT restore（DELETE defer，无 body）→ 200，移回 active
	restoreRec := doReq(http.MethodDelete, jwtAuth, deferPath, nil)
	if restoreRec.Code != http.StatusOK {
		t.Fatalf("restore expected 200, got %d: %s", restoreRec.Code, restoreRec.Body.String())
	}
	var restored recItem
	decodeRouterEnvelope(t, restoreRec, &restored)
	if restored.Status != "active" || restored.DeferredAt != nil || restored.DeferNote != nil {
		t.Fatalf("unexpected restore response: %+v", restored)
	}

	// 恢复后可再推荐；空 body defer 也容忍
	if rec := doReq(http.MethodPut, apiKeyAuth, recPath, []byte(`{"reason":"再推荐"}`)); rec.Code != http.StatusOK {
		t.Fatalf("re-upsert expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodPut, jwtAuth, deferPath, nil); rec.Code != http.StatusOK {
		t.Fatalf("empty-body defer expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	// JWT DELETE 延后项 = 彻底移除
	if rec := doReq(http.MethodDelete, jwtAuth, recPath, nil); rec.Code != http.StatusOK {
		t.Fatalf("jwt delete deferred expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

// INT-171 同源内容出口不变量：头像这条出口同样认 ?token=、内容也由用户提供，
// 必须与媒体代理一样带 nosniff / CSP / attachment，不能以同源文档交付。
func TestAvatarContentCarriesHardeningHeaders(t *testing.T) {
	env := setupRouterTestEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "avatarhard", "avatarhard@example.com", "Password123")

	pngBytes := append([]byte("\x89PNG\r\n\x1a\n"), []byte("0")...)
	uploadReq := newRouterMultipartRequest(t, "/api/auth/avatar", "file", "me.png", pngBytes, nil)
	uploadReq.Header.Set("Authorization", "Bearer "+auth.Token)
	uploadRec := httptest.NewRecorder()
	env.router.ServeHTTP(uploadRec, uploadReq)
	if uploadRec.Code != http.StatusOK {
		t.Fatalf("avatar upload = %d: %s", uploadRec.Code, uploadRec.Body.String())
	}

	var user struct {
		AvatarURL string `json:"avatar_url"`
	}
	decodeRouterEnvelope(t, uploadRec, &user)
	if user.AvatarURL == "" {
		t.Fatalf("expected avatar_url in %s", uploadRec.Body.String())
	}

	contentReq := httptest.NewRequest(http.MethodGet, user.AvatarURL+"?token="+auth.Token, nil)
	contentRec := httptest.NewRecorder()
	env.router.ServeHTTP(contentRec, contentReq)
	if contentRec.Code != http.StatusOK {
		t.Fatalf("avatar content = %d: %s", contentRec.Code, contentRec.Body.String())
	}
	if got := contentRec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("avatar nosniff = %q", got)
	}
	if got := contentRec.Header().Get("Content-Security-Policy"); got != "default-src 'none'; sandbox" {
		t.Fatalf("avatar csp = %q", got)
	}
	if got := contentRec.Header().Get("Content-Disposition"); !strings.HasPrefix(got, "attachment; filename=") || !strings.Contains(got, ".png") {
		t.Fatalf("avatar disposition = %q, want attachment + .png filename", got)
	}
}
