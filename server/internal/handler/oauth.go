package handler

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/godbobo/fast_ship/server/internal/middleware"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"github.com/godbobo/fast_ship/server/internal/pkg/response"
	"github.com/godbobo/fast_ship/server/internal/service"
)

// OAuthHandler OAuth 2.1 授权服务（INT-222 / INT-245）的协议与管理端点。
//
// 两类响应格式并存：
//   - 协议端点（/oauth/authorize、/oauth/deny、/oauth/register、/oauth/token、
//     /.well-known/*）按 RFC 6749 / 7591 / 8414 / 9207 / 9728 返回原生响应，
//     不套 Fast Ship envelope；错误说明只用固定 ASCII 文案。
//   - 管理 API（/api/oauth/*）按 Fast Ship envelope 返回（前端契约）。
type OAuthHandler struct {
	oauthService *service.OAuthService
}

func NewOAuthHandler(oauthService *service.OAuthService) *OAuthHandler {
	return &OAuthHandler{oauthService: oauthService}
}

// oauthUnavailable 把 issuer 配置问题映射成 503：OAuth/MCP 协议面整体不可用，
// 提示去「设置 → 部署」修正 public_url（REST/Web 的 public_url 语义不变）。
func oauthUnavailable(c *gin.Context, _ error) {
	// 协议错误说明只用固定 ASCII 文案：本地化配置提示由 Web 展示。
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusServiceUnavailable, oauthErrorResponse{
		Error:            "temporarily_unavailable",
		ErrorDescription: "oauth is unavailable until public_url is configured as an https origin",
	})
}

// oauthProtocolBadRequest 协议端点无法重定向时的 400（ASCII 文案，不套 envelope）。
func oauthProtocolBadRequest(c *gin.Context, code, description string) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusBadRequest, oauthErrorResponse{Error: code, ErrorDescription: description})
}

// ---- 协议端点 ----

type dynamicRegisterRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	// nil 表示省略（按 RFC 7591 取默认值），非 nil 表示显式给出（必须合法）。
	ResponseTypes []string `json:"response_types"`
	GrantTypes    []string `json:"grant_types"`
	// 其余 RFC 7591 字段（software_id、contacts 等）按规范忽略。
}

type dynamicRegisterResponse struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	ResponseTypes           []string `json:"response_types"`
	GrantTypes              []string `json:"grant_types"`
}

type oauthErrorResponse struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description,omitempty"`
}

func oauthError(c *gin.Context, status int, code, description string) {
	c.JSON(status, oauthErrorResponse{Error: code, ErrorDescription: description})
}

// Register POST /oauth/register：RFC 7591 动态客户端注册，无认证。持久化并在
// 201 里回显生效的 response_types / grant_types。
func (h *OAuthHandler) Register(c *gin.Context) {
	// issuer 不合规时整个协议面不可用：注册也不能写库，否则客户端拿到永远
	// 无法使用的凭据。
	if _, err := h.oauthService.Issuer(c.Request.Context()); err != nil {
		oauthUnavailable(c, err)
		return
	}
	var req dynamicRegisterRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		oauthError(c, http.StatusBadRequest, "invalid_client_metadata", "request body must be valid JSON")
		return
	}

	client, err := h.oauthService.RegisterClient(c.Request.Context(), req.ClientName, req.RedirectURIs, req.ResponseTypes, req.GrantTypes, req.TokenEndpointAuthMethod)
	if err != nil {
		// 校验类失败统一 400；invalid_redirect_uri 仅当 redirect_uri 是
		// 触发点时使用，其余元数据问题归 invalid_client_metadata。
		if strings.Contains(errMessage(err), "redirect_uri") {
			oauthError(c, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uri is not acceptable")
			return
		}
		oauthError(c, http.StatusBadRequest, "invalid_client_metadata", "client metadata is not supported")
		return
	}

	c.JSON(http.StatusCreated, dynamicRegisterResponse{
		ClientID:                client.ClientID,
		ClientIDIssuedAt:        client.CreatedAt.Unix(),
		ClientName:              client.ClientName,
		RedirectURIs:            service.RedirectURIsOf(client),
		TokenEndpointAuthMethod: "none",
		ResponseTypes:           service.ResponseTypesOf(client),
		GrantTypes:              service.GrantTypesOf(client),
	})
}

// errMessage 取 AppError 文案；非 AppError 按内部错误兜底（不外泄细节）。
func errMessage(err error) string {
	var appErr *errs.AppError
	if errors.As(err, &appErr) {
		return appErr.Message
	}
	return "请求无效"
}

// tokenStandardParams token 端点会被重复检测的标准字段：重复即拒绝，不能
// 静默取第一个（否则代理/中间件追加的参数会改变令牌归属）。
var tokenStandardParams = []string{
	"grant_type", "client_id", "code", "redirect_uri", "code_verifier",
	"refresh_token", "scope", "resource",
}

// oauthRefreshTokenBudget 刷新授权的服务端入口预算（INT-251）：从请求进入
// token 端点到轮换提交完成最多 10 秒，比客户端 15 秒预算少 5 秒，让响应还能
// 在客户端超时前送回。测试经 h.token 注入过去的入口时间走真实耗尽路径。
const oauthRefreshTokenBudget = 10 * time.Second

// withRefreshTokenBudget 给刷新授权派生预算 ctx：截止 = 入口时间 + 预算；
// 父请求更早截止/已取消时父级优先（context.WithDeadline 自身语义），不会被
// 这份预算延长。
func withRefreshTokenBudget(parent context.Context, entry time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadline(parent, entry.Add(oauthRefreshTokenBudget))
}

// oauthTemporarilyUnavailable 技术故障（刷新预算耗尽、部署配置读故障、锁
// 重试耗尽）的 503 响应：客户端应带同一令牌稍后重试，不能据此判定授权失效。
// 响应体固定 ASCII 文案，不携带底层错误。
func oauthTemporarilyUnavailable(c *gin.Context) {
	c.JSON(http.StatusServiceUnavailable, oauthErrorResponse{
		Error:            "temporarily_unavailable",
		ErrorDescription: "Please retry later.",
	})
}

// abortIfRequestCanceled 父请求已取消/到期时中止链路并返回 true：客户端
// 已经收不到响应，写了反而可能把「撤销家族」这类提交后的错误结果发出歧义
// 信号。Gin 会在链路末尾补一个空 200，此时连接已断开，无实际意义。
func abortIfRequestCanceled(c *gin.Context) bool {
	if c.Request.Context().Err() != nil {
		c.Abort()
		return true
	}
	return false
}

// Token POST /oauth/token：RFC 6749 token 端点，只接受 form 编码。公开客户端
// 用表单 client_id 标识；不支持 Basic 认证（忽略密码等于放弃了认证语义）。
func (h *OAuthHandler) Token(c *gin.Context) {
	h.token(c, time.Now())
}

// token token 端点处理体：entry 是请求进入时间，刷新预算从这里起算。独立成
// 私有方法让测试注入过去的入口时间，走真实预算耗尽路径而非改写全局。
func (h *OAuthHandler) token(c *gin.Context, entry time.Time) {
	// RFC 6749 §5.1：令牌端点全部响应（成功与失败）都不可缓存。
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || mediaType != "application/x-www-form-urlencoded" {
		oauthError(c, http.StatusBadRequest, "invalid_request", "token endpoint accepts form-encoded bodies only")
		return
	}
	if strings.TrimSpace(c.GetHeader("Authorization")) != "" {
		oauthError(c, http.StatusBadRequest, "invalid_request", "client authentication via Authorization header is not supported")
		return
	}
	if err := c.Request.ParseForm(); err != nil {
		if abortIfRequestCanceled(c) {
			return
		}
		oauthError(c, http.StatusBadRequest, "invalid_request", "request body must be form encoded")
		return
	}
	form := c.Request.PostForm
	for _, key := range append(tokenStandardParams, "client_secret") {
		// query 里的标准参数同样拒绝：令牌端点只认 form 体，避免代理/中间件
		// 在 URL 上追加参数改写令牌归属，或让公开客户端把 secret 放进 URL。
		if len(c.Request.URL.Query()[key]) > 0 {
			oauthError(c, http.StatusBadRequest, "invalid_request", "token parameters must be sent in the form body")
			return
		}
	}
	for _, key := range tokenStandardParams {
		if len(form[key]) > 1 {
			oauthError(c, http.StatusBadRequest, "invalid_request", "duplicate parameter: "+key)
			return
		}
	}
	if len(form["client_secret"]) > 0 {
		oauthError(c, http.StatusBadRequest, "invalid_request", "public clients must not send client_secret")
		return
	}

	req := &service.OAuthTokenRequest{
		GrantType:    form.Get("grant_type"),
		ClientID:     form.Get("client_id"),
		Code:         form.Get("code"),
		RedirectURI:  form.Get("redirect_uri"),
		CodeVerifier: form.Get("code_verifier"),
		RefreshToken: form.Get("refresh_token"),
		Scope:        form.Get("scope"),
		Resource:     form.Get("resource"),
	}

	var pair *service.OAuthTokenPair
	switch req.GrantType {
	case "authorization_code":
		pair, err = h.oauthService.ExchangeAuthorizationCode(c.Request.Context(), req)
	case "refresh_token":
		// 刷新走 10 秒入口预算：客户端放弃（连接断开/15s 超时）后不再事后
		// 轮换令牌，否则客户端拿旧令牌重试会被判重用、整个家族被撤销。
		ctx, cancel := withRefreshTokenBudget(c.Request.Context(), entry)
		defer cancel()
		pair, err = h.oauthService.RefreshToken(ctx, req)
	case "":
		oauthError(c, http.StatusBadRequest, "invalid_request", "grant_type is required")
		return
	default:
		oauthError(c, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token are supported")
		return
	}
	if err != nil {
		// 父请求已取消/到期：不再写任何响应——客户端已经收不到，写了反而
		// 可能把「撤销家族」这类提交后的错误结果发出歧义信号。
		if abortIfRequestCanceled(c) {
			return
		}
		// issuer 未配置/不合规时协议面整体不可用：503 而不是把配置问题伪装成
		// invalid_grant。
		var appErr *errs.AppError
		if errors.As(err, &appErr) {
			switch appErr.Code {
			case errs.ErrPublicURLMissing.Code, errs.ErrOAuthIssuerInvalid.Code:
				oauthUnavailable(c, err)
				return
			case errs.ErrOAuthTemporarilyUnavailable.Code:
				// 技术故障：客户端应稍后带同一令牌重试。
				oauthTemporarilyUnavailable(c)
				return
			}
		}
		if grant, ok := service.AsOAuthGrant(err); ok {
			status := http.StatusBadRequest
			if grant.Code == "server_error" {
				// RFC 6749 §5.2 的 server_error 是服务端故障，不能伪装成 400。
				status = http.StatusInternalServerError
			}
			oauthError(c, status, grant.Code, grant.Description)
			return
		}
		// 识别不出的错误一律按服务端故障处理：技术错误绝不能伪装成
		// invalid_grant，否则客户端会误判授权失效并丢弃有效令牌。
		oauthError(c, http.StatusInternalServerError, "server_error", "internal error")
		return
	}

	c.JSON(http.StatusOK, pair)
}

// Authorize GET /oauth/authorize：授权协议入口（不是 SPA）。
//
// 只有已注册的 client_id + redirect_uri 校验通过后才允许重定向；缺失或不匹配
// 直接 400。回调已验证时，请求错误按 OAuth error 回跳并原样带回 state，成功后
// 302 进入 /oauth/consent 并携带 10 分钟有效的签名上下文。
func (h *OAuthHandler) Authorize(c *gin.Context) {
	ctx := c.Request.Context()
	issuer, err := h.oauthService.Issuer(ctx)
	if err != nil {
		oauthUnavailable(c, err)
		return
	}

	// Query() 会静默丢弃编码错误的字段，让畸形参数看起来像「未提供」；这里
	// 显式解析，畸形 query 直接 400。
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		oauthProtocolBadRequest(c, "invalid_request", "query string is not valid form encoding")
		return
	}
	// 决定回调是否可信的参数不能重复，也无法安全回跳：重复的 state 没有
	// 可信的回显值，直接 400。
	for _, key := range []string{"client_id", "redirect_uri", "state"} {
		if len(query[key]) > 1 {
			oauthProtocolBadRequest(c, "invalid_request", "duplicate parameter: "+key)
			return
		}
	}

	clientID := query.Get("client_id")
	redirectURI := query.Get("redirect_uri")
	client, err := h.oauthService.FindAuthorizeClient(clientID)
	if err != nil {
		// 存储故障不能伪装成「客户端不存在」，否则客户端会反复重试同一个请求。
		var appErr *errs.AppError
		if errors.As(err, &appErr) && appErr.Code == errs.ErrInternal.Code {
			c.Header("Cache-Control", "no-store")
			c.JSON(http.StatusInternalServerError, oauthErrorResponse{Error: "server_error", ErrorDescription: "internal error"})
			return
		}
		oauthProtocolBadRequest(c, "invalid_request", "client_id is missing or unknown")
		return
	}
	if !service.RegisteredRedirect(client, redirectURI) {
		oauthProtocolBadRequest(c, "invalid_request", "redirect_uri is missing or not registered")
		return
	}

	state := query.Get("state")
	redirectError := func(code, description string) {
		c.Header("Cache-Control", "no-store")
		c.Redirect(http.StatusFound, service.BuildAuthorizeCallback(redirectURI, map[string]string{
			"error":             code,
			"error_description": description,
			"state":             state,
			"iss":               issuer,
		}))
	}

	// state 无法安全回显：超长时与重复 state 一样直接 400，不拼进 Location。
	if len(query.Get("state")) > 512 {
		oauthProtocolBadRequest(c, "invalid_request", "state is too long")
		return
	}

	// 回调已验证，其余标准参数重复时按 RFC 6749 §4.1.2.1 回跳。
	for _, key := range []string{"response_type", "code_challenge", "code_challenge_method", "scope", "resource"} {
		if len(query[key]) > 1 {
			redirectError("invalid_request", "duplicate parameter: "+key)
			return
		}
	}

	responseType := query.Get("response_type")
	if responseType == "" {
		redirectError("invalid_request", "response_type is required")
		return
	}
	if responseType != "code" {
		redirectError("unsupported_response_type", "only the code response type is supported")
		return
	}
	if query.Get("code_challenge_method") != service.OAuthChallengeMethodS256 {
		redirectError("invalid_request", "code_challenge_method must be S256")
		return
	}
	challenge := query.Get("code_challenge")
	if !service.ValidateCodeChallenge(challenge) {
		redirectError("invalid_request", "code_challenge must be a 43 character base64url SHA-256 digest")
		return
	}
	scope, err := service.ParseOAuthScope(query.Get("scope"))
	if err != nil {
		redirectError("invalid_scope", "scope must be project:<uuid>:read or project:<uuid>:write")
		return
	}
	canonicalResource := service.CanonicalResource(issuer)
	if !service.OAuthResourceMatches(query.Get("resource"), canonicalResource) {
		redirectError("invalid_target", "unknown resource")
		return
	}

	consent, err := h.oauthService.SignConsentContext(&service.OAuthConsentContext{
		Issuer:              issuer,
		ClientID:            client.ClientID,
		RedirectURI:         redirectURI,
		CodeChallenge:       challenge,
		CodeChallengeMethod: service.OAuthChallengeMethodS256,
		State:               state,
		Scope:               scope,
		Resource:            canonicalResource,
	})
	if err != nil {
		redirectError("server_error", "consent request could not be signed")
		return
	}

	c.Header("Cache-Control", "no-store")
	c.Redirect(http.StatusFound, service.OAuthConsentPath+"?request="+url.QueryEscape(consent))
}

// Deny GET /oauth/deny：拒绝授权的服务端出口。只接受未过期的签名上下文，
// 校验通过后 302 回调 redirect_uri 并携带 error=access_denied、state 与 iss；
// 不再接受原始回调参数（旧入口的可开放重定向面已删除）。
func (h *OAuthHandler) Deny(c *gin.Context) {
	ctx := c.Request.Context()
	issuer, err := h.oauthService.Issuer(ctx)
	if err != nil {
		oauthUnavailable(c, err)
		return
	}
	consent, err := h.oauthService.VerifyConsentContext(ctx, c.Query("request"))
	if err != nil {
		oauthProtocolBadRequest(c, "invalid_request", "invalid or expired consent request")
		return
	}
	target := service.BuildAuthorizeCallback(consent.RedirectURI, map[string]string{
		"error": "access_denied",
		"state": consent.State,
		"iss":   issuer,
	})
	c.Header("Cache-Control", "no-store")
	c.Redirect(http.StatusFound, target)
}

// WellKnownProtectedResource GET /.well-known/oauth-protected-resource（RFC 9728）。
func (h *OAuthHandler) WellKnownProtectedResource(c *gin.Context) {
	metadata, err := h.oauthService.ProtectedResourceMetadata(c.Request.Context())
	if err != nil {
		oauthUnavailable(c, err)
		return
	}
	c.JSON(http.StatusOK, metadata)
}

// WellKnownAuthorizationServer GET /.well-known/oauth-authorization-server（RFC 8414）。
// 挂在根路径下，issuer 根路径即可发现。
func (h *OAuthHandler) WellKnownAuthorizationServer(c *gin.Context) {
	metadata, err := h.oauthService.AuthorizationServerMetadata(c.Request.Context())
	if err != nil {
		oauthUnavailable(c, err)
		return
	}
	c.JSON(http.StatusOK, metadata)
}

// ---- 管理 API（/api/oauth/*，JWT 必须，Fast Ship envelope） ----

type authorizePostRequest struct {
	Request    string   `json:"request"`
	ProjectIDs []string `json:"project_ids"`
	Write      bool     `json:"write"`
}

type authorizePostResponse struct {
	Redirect string `json:"redirect"`
}

// AuthorizeGet GET /api/oauth/authorize：同意页预取。只接受签名上下文。
func (h *OAuthHandler) AuthorizeGet(c *gin.Context) {
	// 授权上下文响应一律不入缓存：参数里含一次性材料。
	c.Writer.Header().Set("Cache-Control", "no-store")
	preview, err := h.oauthService.AuthorizePreview(
		c.Request.Context(),
		middleware.GetUserID(c),
		c.Query("request"),
	)
	if err != nil {
		middleware.HandleAppError(c, err)
		return
	}
	response.Success(c, preview)
}

// AuthorizePost POST /api/oauth/authorize：授权提交。只接受签名上下文与用户
// 选择（项目集合 + 读写档）；客户端显式 scope 时以上下文为准。
func (h *OAuthHandler) AuthorizePost(c *gin.Context) {
	// 提交结果带着授权码回跳地址，同样不能留在任何缓存里。
	c.Writer.Header().Set("Cache-Control", "no-store")
	var req authorizePostRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, 40001, "请求参数无效: "+err.Error())
		return
	}

	redirect, err := h.oauthService.AuthorizeSubmit(c.Request.Context(), middleware.GetUserID(c), &service.OAuthAuthorizeSubmit{
		Request:    req.Request,
		ProjectIDs: req.ProjectIDs,
		Write:      req.Write,
	})
	if err != nil {
		middleware.HandleAppError(c, err)
		return
	}
	response.Success(c, authorizePostResponse{Redirect: redirect})
}

// ListAuthorizations GET /api/oauth/authorizations：本人授权清单。
func (h *OAuthHandler) ListAuthorizations(c *gin.Context) {
	views, err := h.oauthService.ListAuthorizations(middleware.GetUserID(c))
	if err != nil {
		middleware.HandleAppError(c, err)
		return
	}
	response.Success(c, views)
}

// DeleteAuthorization DELETE /api/oauth/authorizations/:id：吊销授权 + 名下
// 全部令牌（仅本人）。
func (h *OAuthHandler) DeleteAuthorization(c *gin.Context) {
	if err := h.oauthService.RevokeAuthorization(c.Request.Context(), c.Param("id"), middleware.GetUserID(c)); err != nil {
		middleware.HandleAppError(c, err)
		return
	}
	response.SuccessEmpty(c)
}
