package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/godbobo/fast_ship/server/internal/config"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"github.com/google/uuid"
)

// OAuth 授权请求面（INT-245 C）：issuer 派生、唯一资源、回调匹配、scope 解析
// 与签名同意上下文。协议细节见 docs/internal/oauth-mcp.md。

const (
	// OAuthAuthorizePath 授权端点（协议入口，浏览器打开）。
	OAuthAuthorizePath = "/oauth/authorize"
	// OAuthConsentPath 登录后的同意页（SPA 路由），只接受签名上下文。
	OAuthConsentPath = "/oauth/consent"
	// OAuthDenyPath 拒绝授权的服务端出口，只接受签名上下文。
	OAuthDenyPath = "/oauth/deny"

	// oauthConsentTTL 签名同意上下文的有效期：只够用户登录并确认一次。
	oauthConsentTTL = 10 * time.Minute
	// oauthConsentPurpose 独立用途标记：同一密钥的其他签名不能冒充同意上下文。
	oauthConsentPurpose = "fast_ship.oauth.consent.v1"
)

// StrictPublicURLSource 严格版部署基址来源：数据库读失败必须上抛，
// 刷新令牌路径不能把临时读故障当成授权失效。
type StrictPublicURLSource interface {
	PublicURLStrict(ctx context.Context) (string, error)
}

// OAuthPublicURLSource OAuth 协议面的部署基址来源：普通读取供发现文档/授权页
// 等非关键路径，严格读取供刷新令牌路径（读故障必须上抛，不能当成授权失效）。
type OAuthPublicURLSource interface {
	PublicURL(ctx context.Context) string
	StrictPublicURLSource
}

// Issuer 从部署公开基址派生 OAuth issuer（HTTPS origin，无路径）。
//
// 只用于 OAuth/MCP 协议面：public_url 允许带路径前缀、允许 http 供站内 Web
// 使用（REST/Web 语义不变），但协议端点的 issuer 与资源标识必须是纯 HTTPS
// origin。不合规时返回配置类错误，调用方按 503 + 配置提示处理。
func (s *OAuthService) Issuer(ctx context.Context) (string, error) {
	raw := ""
	if s.publicURL != nil {
		raw = s.publicURL.PublicURL(ctx)
	}
	return canonicalIssuer(raw)
}

// IssuerStrict 刷新令牌路径专用的 issuer 解析：与 Issuer 同源，但部署基址走
// 严格读取，读故障原样上抛（交由调用方折成 temporarily_unavailable），不
// 静默回落 config 当成授权失效。
func (s *OAuthService) IssuerStrict(ctx context.Context) (string, error) {
	raw := ""
	if s.publicURL != nil {
		v, err := s.publicURL.PublicURLStrict(ctx)
		if err != nil {
			return "", err
		}
		raw = v
	}
	return canonicalIssuer(raw)
}

// canonicalIssuer 把 public_url 原文归一成 issuer 用的 HTTPS origin：允许
// 尾部 `/`，拒绝非 HTTPS、路径前缀、用户信息、query 与 fragment；host 归一
// 为小写并省略默认端口。
func canonicalIssuer(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	// 允许尾部 `/`：只去掉路径分隔符，不去掉其他字符。
	raw = strings.TrimRight(raw, "/")
	if raw == "" {
		return "", errs.ErrPublicURLMissing
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawFragment != "" || strings.HasSuffix(u.Host, ":") ||
		strings.Contains(raw, "#") {
		return "", errs.ErrOAuthIssuerInvalid
	}
	if !strings.EqualFold(u.Scheme, "https") || !validOriginPort(u.Port()) {
		return "", errs.ErrOAuthIssuerInvalid
	}
	origin, ok := config.OriginOfURL(raw)
	if !ok {
		return "", errs.ErrOAuthIssuerInvalid
	}
	return origin, nil
}

// validOriginPort 接受空端口或规范十进制 1-65535；拒绝 0、越界与带前导零的
// 写法，避免把不可连接的 origin 发布成 issuer。
func validOriginPort(port string) bool {
	if port == "" {
		return true
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return false
	}
	return strconv.Itoa(n) == port
}

// CanonicalResource 是 issuer 对应的唯一 MCP 资源标识。
func CanonicalResource(issuer string) string {
	return issuer + OAuthResourcePath
}

// Resource 返回当前部署的唯一 MCP 资源标识；issuer 不合规时返回配置类错误。
func (s *OAuthService) Resource(ctx context.Context) (string, error) {
	issuer, err := s.Issuer(ctx)
	if err != nil {
		return "", err
	}
	return CanonicalResource(issuer), nil
}

// OAuthResourceMatches 判定请求里的 resource 是否绑定到唯一资源：省略
// （空串）兼容并默认绑定，显式值必须逐字等于规范 URI。
func OAuthResourceMatches(requested, canonical string) bool {
	return requested == "" || requested == canonical
}

// loopbackIPLiteral 判定 host 是否为 RFC 8252 的 HTTP 回环 IP 字面量。
// 只认这两条：localhost 走精确匹配，其他 loopback IP（127.0.0.2、IPv4 映射的
// IPv6 等）不放宽。
func loopbackIPLiteral(host string) bool {
	return host == "127.0.0.1" || host == "::1"
}

// RedirectURIMatches 校验请求里的 redirect_uri 是否被客户端注册接受：
// 除 HTTP 回环 IP 字面量外全部逐字精确匹配。HTTP `127.0.0.1` / `[::1]` 允许
// 请求端口与注册值不同（RFC 8252 §7.3 的本机回调），其余部分必须一致；
// HTTP `localhost` 保留既有精确匹配。
func RedirectURIMatches(registered, requested string) bool {
	if registered == requested {
		return true
	}
	reg, err := url.Parse(registered)
	if err != nil {
		return false
	}
	req, err := url.Parse(requested)
	if err != nil {
		return false
	}
	if reg.Scheme != "http" || req.Scheme != "http" {
		return false
	}
	if !loopbackIPLiteral(reg.Hostname()) || reg.Hostname() != req.Hostname() {
		return false
	}
	if reg.User != nil || req.User != nil {
		return false
	}
	if reg.EscapedPath() != req.EscapedPath() {
		return false
	}
	if reg.RawQuery != req.RawQuery || reg.ForceQuery != req.ForceQuery {
		return false
	}
	if reg.Fragment != "" || req.Fragment != "" || reg.RawFragment != "" || req.RawFragment != "" {
		return false
	}
	// 走到这里说明字面已经不同：只有端口不同才允许。
	return reg.Port() != req.Port()
}

// splitProjectScope 拆解 `project:<uuid>:read|write`；其他形态（占位符、
// 未来新增的 scope 族）一律不合法。
func splitOAuthProjectScope(scope string) (projectID, level string, ok bool) {
	parts := strings.Split(scope, ":")
	if len(parts) != 3 || parts[0] != "project" {
		return "", "", false
	}
	parsed, err := uuid.Parse(parts[1])
	// Parse 会接受 38 字节的包裹形态，这里要求规范 36 位小写字面量。
	if err != nil || parsed.String() != parts[1] {
		return "", "", false
	}
	level = parts[2]
	if level != "read" && level != "write" {
		return "", "", false
	}
	return parsed.String(), level, true
}

// ParseOAuthScope 校验并归一化显式请求的 scope：只接受实际
// `project:<UUID>:read|write`，同一项目合并（write 覆盖 read），排序去重。
// 空串表示客户端省略 scope（保留交互选择），返回空串与 nil。
func ParseOAuthScope(scope string) (string, error) {
	if scope == "" {
		return "", nil
	}
	// RFC 6749 §3.3：scope 以单个 SP 分隔，token 非空。制表符、换行、前导/
	// 尾随空格与连续空格都不合法，不能静默拆分。
	if strings.TrimSpace(scope) != scope || strings.ContainsAny(scope, "\t\n\r\v\f") {
		return "", errs.ErrOAuthScopeInvalid
	}
	fields := strings.Split(scope, " ")
	if len(fields) == 0 {
		return "", nil
	}
	levels := make(map[string]string, len(fields))
	for _, raw := range fields {
		projectID, level, ok := splitOAuthProjectScope(raw)
		if !ok {
			return "", errs.ErrOAuthScopeInvalid
		}
		if current, seen := levels[projectID]; !seen || (current == "read" && level == "write") {
			levels[projectID] = level
		}
	}
	scopes := make([]string, 0, len(levels))
	for projectID, level := range levels {
		scopes = append(scopes, "project:"+projectID+":"+level)
	}
	sort.Strings(scopes)
	return strings.Join(scopes, " "), nil
}

// OAuthScopeProjectIDs 取 scope 串里的项目 ID（规范化后的 UUID 字面量）。
func OAuthScopeProjectIDs(scope string) []string {
	seen := make(map[string]bool)
	ids := make([]string, 0)
	for _, raw := range strings.Fields(scope) {
		projectID, _, ok := splitOAuthProjectScope(raw)
		if !ok || seen[projectID] {
			continue
		}
		seen[projectID] = true
		ids = append(ids, projectID)
	}
	return ids
}

// OAuthConsentContext 是 GET /oauth/authorize 校验通过后签发给同意页的上下文：
// 回调、PKCE、state、显式 scope 与资源都在这里固定，登录回跳、同意与拒绝共用。
// 提交时只接受它和用户选择，不接受表单改写这些字段。
type OAuthConsentContext struct {
	Purpose             string `json:"purpose"`
	Issuer              string `json:"issuer"`
	ClientID            string `json:"client_id"`
	RedirectURI         string `json:"redirect_uri"`
	CodeChallenge       string `json:"code_challenge"`
	CodeChallengeMethod string `json:"code_challenge_method"`
	State               string `json:"state,omitempty"`
	// Scope 是客户端显式请求的规范 scope 串；空表示省略（交互选择）。
	Scope string `json:"scope,omitempty"`
	// Resource 是绑定的唯一资源（始终是规范 URI）。
	Resource  string `json:"resource"`
	ExpiresAt int64  `json:"expires_at"`
}

func (s *OAuthService) consentSigningKey() []byte {
	sum := sha256.Sum256([]byte(s.secret + "\x00" + oauthConsentPurpose))
	return sum[:]
}

func (s *OAuthService) signConsentPayload(payload string) string {
	mac := hmac.New(sha256.New, s.consentSigningKey())
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// SignConsentContext 序列化并签名同意上下文，有效期 10 分钟。
func (s *OAuthService) SignConsentContext(ctx *OAuthConsentContext) (string, error) {
	ctx.Purpose = oauthConsentPurpose
	ctx.ExpiresAt = time.Now().Add(oauthConsentTTL).Unix()
	raw, err := json.Marshal(ctx)
	if err != nil {
		return "", errs.ErrInternal
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return payload + "." + s.signConsentPayload(payload), nil
}

// VerifyConsentContext 校验签名、用途与有效期，并确认 issuer 仍是当前部署的
// issuer（public_url 变更后旧上下文整体失效）。
func (s *OAuthService) VerifyConsentContext(ctx context.Context, token string) (*OAuthConsentContext, error) {
	payload, sig, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || payload == "" || sig == "" {
		return nil, errs.ErrOAuthConsentRequestInvalid
	}
	if !hmac.Equal([]byte(sig), []byte(s.signConsentPayload(payload))) {
		return nil, errs.ErrOAuthConsentRequestInvalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, errs.ErrOAuthConsentRequestInvalid
	}
	var parsed OAuthConsentContext
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, errs.ErrOAuthConsentRequestInvalid
	}
	if parsed.Purpose != oauthConsentPurpose {
		return nil, errs.ErrOAuthConsentRequestInvalid
	}
	if parsed.ExpiresAt <= time.Now().Unix() {
		return nil, errs.ErrOAuthConsentRequestInvalid
	}
	issuer, err := s.Issuer(ctx)
	if err != nil {
		return nil, err
	}
	if parsed.Issuer != issuer || parsed.Resource != CanonicalResource(issuer) {
		return nil, errs.ErrOAuthConsentRequestInvalid
	}
	if parsed.ClientID == "" || parsed.RedirectURI == "" || parsed.CodeChallenge == "" {
		return nil, errs.ErrOAuthConsentRequestInvalid
	}
	return &parsed, nil
}

// ResponseTypesOf 客户端注册的生效 response_types；空值按 code 兼容。
func ResponseTypesOf(client *model.OAuthClient) []string {
	fields := strings.Fields(client.ResponseTypes)
	if len(fields) == 0 {
		return []string{"code"}
	}
	return fields
}

// GrantTypesOf 客户端注册的生效 grant_types；空值来自本任务前的旧注册，按
// authorization_code + refresh_token 兼容（一次性迁移会回填成同样的值）。
func GrantTypesOf(client *model.OAuthClient) []string {
	fields := strings.Fields(client.GrantTypes)
	if len(fields) == 0 {
		return []string{"authorization_code", "refresh_token"}
	}
	return fields
}

// ClientAllowsRefreshToken 报告客户端是否注册了 refresh_token 授权类型。
func ClientAllowsRefreshToken(client *model.OAuthClient) bool {
	for _, grant := range GrantTypesOf(client) {
		if grant == "refresh_token" {
			return true
		}
	}
	return false
}
