package handler

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/godbobo/fast_ship/server/internal/config"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/crypto"
	"github.com/godbobo/fast_ship/server/internal/pkg/storage"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"github.com/godbobo/fast_ship/server/internal/service"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type handlerTestEnv struct {
	db                 *gorm.DB
	authHandler        *AuthHandler
	aiHandler          *AIHandler
	issuePromptHandler *IssuePromptHandler
	versionHandler     *VersionHandler
	issueHandler       *IssueHandler
	collabHandler      *IssueCollabHandler
	artifactHandler    *ArtifactHandler
	attachmentHandler  *IssueAttachmentHandler
	screenshotHandler  *ScreenshotHandler
	annotationHandler  *ScreenshotAnnotationHandler
	projectHandler     *ProjectHandler
	githubTokenHandler *GitHubTokenHandler
}

type apiEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func setupHandlerTestEnv(t *testing.T) *handlerTestEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}

	if err := db.AutoMigrate(
		&model.User{},
		&model.UserGitHubToken{},
		&model.UserAISetting{},
		&model.UserIssuePromptSetting{},
		&model.ApiKey{},
		&model.Project{},
		// 项目写路径的集成存在性条件引用 forge_integrations（生产恒有）。
		&model.ForgeIntegration{},
		&model.Version{},
		&model.Issue{},
		&model.IssueGitHubMeta{},
		&model.IssueComment{},
		&model.IssueCommentDraft{},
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
		&model.ScreenshotScreen{},
		&model.ScreenshotAnnotation{},
		&model.T3Environment{},
		&model.ProjectT3Binding{},
		&model.Notification{},
		&model.GitHubWebhookDelivery{},
		&model.QuotaAccount{},
	); err != nil {
		t.Fatalf("migrate test db: %v", err)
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
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_screenshot_screens_variant ON screenshot_screens(project_id, screen_key, COALESCE(platform,''),COALESCE(locale,''),COALESCE(theme,''))")

	cfg := &config.Config{
		JWT: config.JWTConfig{
			Secret:      "test-secret",
			ExpireHours: 24,
		},
		Encryption: config.EncryptionConfig{
			Key: "12345678901234567890123456789012",
		},
	}

	fileStorage := storage.NewLocalStorage(filepath.Join(t.TempDir(), "uploads"))

	userRepo := repository.NewUserRepository(db)
	userAISettingRepo := repository.NewUserAISettingRepository(db)
	userIssuePromptRepo := repository.NewUserIssuePromptSettingRepository(db)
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
	jwtBlacklistRepo := repository.NewJWTBlacklistRepository(db)
	refreshTokenRepo := repository.NewRefreshTokenRepository(db)
	t3EnvironmentRepo := repository.NewT3EnvironmentRepository(db)

	authService := service.NewAuthService(userRepo, jwtBlacklistRepo, refreshTokenRepo, cfg, nil)
	aiService := service.NewAIService(userAISettingRepo, issueRepo, issueCommentRepo, projectRepo, cfg, zap.NewNop())
	issuePromptService := service.NewIssuePromptService(userIssuePromptRepo, t3EnvironmentRepo)
	versionService := service.NewVersionService(versionRepo, projectRepo, githubTokenRepo, fileStorage, cfg, zap.NewNop())
	githubRepoLabelRepo := repository.NewGitHubRepoLabelRepository(db)
	issueService := service.NewIssueService(issueRepo, issueGitHubMetaRepo, issueCommentRepo, issueTimelineRepo, issueInternalMetaRepo, issueShipHookService, issueChecklistRepo, issueSyncStateRepo, issueAssetRepo, issueDraftAssetRepo, projectRepo, githubTokenRepo, userRepo, githubRepoLabelRepo, repository.NewIssueReadStateRepository(db), repository.NewIssueRecommendationRepository(db), repository.NewIssuePullRequestRepository(db), issueAttachmentRepo, repository.NewIssueCommentDraftRepository(db), fileStorage, cfg, zap.NewNop(), screenshotAnnotationRepo, repository.NewForgeIntegrationRepository(db), nil)
	collabRepo := repository.NewIssueCollabRepository(db)
	collabService := service.NewIssueCollabService(collabRepo, issueRepo, projectRepo, userRepo)
	artifactService := service.NewArtifactService(artifactRepo, versionRepo, projectRepo, fileStorage)
	issueAttachmentService := service.NewIssueAttachmentService(issueAttachmentRepo, issueRepo, projectRepo, fileStorage, cfg, zap.NewNop())
	screenshotService := service.NewScreenshotService(screenshotRepo, projectRepo, fileStorage, cfg)
	screenshotAnnotationService := service.NewScreenshotAnnotationService(screenshotAnnotationRepo, screenshotRepo, issueRepo, projectRepo, fileStorage)
	shipService := service.NewShipService(versionRepo, projectRepo, githubTokenRepo, artifactRepo, issueRepo, issueShipHookRepo, issueService, fileStorage, cfg, zap.NewNop())

	return &handlerTestEnv{
		db:                 db,
		authHandler:        NewAuthHandler(authService, fileStorage, cfg),
		aiHandler:          NewAIHandler(aiService),
		issuePromptHandler: NewIssuePromptHandler(issuePromptService),
		versionHandler:     NewVersionHandler(versionService, shipService),
		issueHandler:       NewIssueHandler(issueService, issueShipHookService, collabService),
		collabHandler:      NewIssueCollabHandler(collabService),
		artifactHandler:    NewArtifactHandler(artifactService),
		attachmentHandler:  NewIssueAttachmentHandler(issueAttachmentService, cfg),
		screenshotHandler:  NewScreenshotHandler(screenshotService, cfg),
		annotationHandler:  NewScreenshotAnnotationHandler(screenshotAnnotationService),
		projectHandler:     NewProjectHandler(service.NewProjectService(projectRepo, versionRepo, issueSyncStateRepo, githubTokenRepo, fileStorage, cfg, zap.NewNop(), nil)),
		githubTokenHandler: NewGitHubTokenHandler(service.NewGitHubTokenService(githubTokenRepo, cfg, zap.NewNop())),
	}
}

func createHandlerTestUser(t *testing.T, db *gorm.DB, id string) *model.User {
	t.Helper()

	user := &model.User{
		ID:           id,
		Username:     "user_" + id,
		Email:        id + "@example.com",
		PasswordHash: "hashed",
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}

	if err := db.Create(user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}

	return user
}

func createHandlerTestProject(t *testing.T, db *gorm.DB, userID string, opts ...func(*model.Project)) *model.Project {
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
			TokenEncrypted:   encryptHandlerTestToken(t, "12345678901234567890123456789012", "gh-token"),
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

// createHandlerTestToken 建一条属于指定用户的 Token 库记录。
func createHandlerTestToken(t *testing.T, env *handlerTestEnv, userID, plaintext string) *model.UserGitHubToken {
	t.Helper()

	token := &model.UserGitHubToken{
		ID:               uuid.NewString(),
		UserID:           userID,
		Title:            "token-" + plaintext,
		TokenEncrypted:   encryptHandlerTestToken(t, "12345678901234567890123456789012", plaintext),
		TokenFingerprint: uuid.NewString(),
		TokenPrefix:      plaintext[:8],
		DetectionStatus:  model.TokenDetectionUnchecked,
		DetectionType:    model.TokenTypeUnknown,
		DetectionScopes:  "[]",
	}
	if err := env.db.Create(token).Error; err != nil {
		t.Fatalf("create handler test token: %v", err)
	}
	return token
}

func encryptHandlerTestToken(t *testing.T, key, plaintext string) []byte {
	t.Helper()
	encrypted, err := crypto.Encrypt([]byte(plaintext), []byte(key))
	if err != nil {
		t.Fatalf("encrypt token: %v", err)
	}
	return encrypted
}

func createHandlerTestVersion(t *testing.T, db *gorm.DB, projectID string, opts ...func(*model.Version)) *model.Version {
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

func createHandlerTestIssue(t *testing.T, db *gorm.DB, projectID string, opts ...func(*model.Issue)) *model.Issue {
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
	meta := &model.IssueGitHubMeta{
		IssueID:       issue.ID,
		ProjectID:     projectID,
		GitHubIssueID: 1001,
		GitHubNodeID:  "I_kw_handler",
		Number:        42,
		HTMLURL:       "https://github.com/owner/repo/issues/42",
		SyncedAt:      now,
	}
	if err := db.Create(meta).Error; err != nil {
		t.Fatalf("create issue github meta: %v", err)
	}

	return issue
}

func newJSONContext(method, target string, body []byte) (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(method, target, bytes.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")
	return ctx, rec
}

func decodeEnvelope(t *testing.T, rec *httptest.ResponseRecorder, target any) apiEnvelope {
	t.Helper()

	var envelope apiEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}

	if target != nil && len(envelope.Data) > 0 && string(envelope.Data) != "null" {
		if err := json.Unmarshal(envelope.Data, target); err != nil {
			t.Fatalf("decode data: %v", err)
		}
	}

	return envelope
}

func newMultipartUploadRequest(t *testing.T, target, fieldName, fileName string, content []byte, extra map[string]string) (*http.Request, string) {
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
		t.Fatalf("close writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, target, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req, body.String()
}
