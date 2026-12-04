package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
)

// ---- 动态客户端注册（RFC 7591） ----

// ValidateRedirectURI 校验注册用的 redirect_uri：必须是 https，或 http 的
// 回环地址（127.0.0.1/localhost/[::1]，任意端口，RFC 8252）；不得带 fragment。
func ValidateRedirectURI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || u.RawFragment != "" || u.Host == "" || strings.Contains(raw, "#") {
		return false
	}
	// query 必须能被无损解析：回调拼 code/state 时会重写 query，含分号等
	// 无法解析的字段会在拼装时被静默丢弃。
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		host := u.Hostname()
		return host == "127.0.0.1" || host == "localhost" || host == "::1"
	default:
		return false
	}
}

// normalClientResponseTypes 归一并校验注册的 response_types：省略按 RFC 7591
// 默认为 ["code"]，显式值必须全是 code。
func normalClientResponseTypes(values []string) ([]string, error) {
	if values == nil {
		return []string{"code"}, nil
	}
	if len(values) == 0 {
		return nil, errs.New(errs.ErrInvalidParams.Code, "response_types 必须包含 code")
	}
	for _, v := range values {
		if v != "code" {
			return nil, errs.New(errs.ErrInvalidParams.Code, "response_types 只支持 code")
		}
	}
	return []string{"code"}, nil
}

// normalClientGrantTypes 归一并校验注册的 grant_types：必须包含
// authorization_code，可选 refresh_token；省略按 RFC 7591 默认仅
// authorization_code。返回去重后的固定顺序（authorization_code 在前）。
func normalClientGrantTypes(values []string) ([]string, error) {
	if values == nil {
		return []string{"authorization_code"}, nil
	}
	hasCode, hasRefresh := false, false
	for _, v := range values {
		switch v {
		case "authorization_code":
			hasCode = true
		case "refresh_token":
			hasRefresh = true
		default:
			return nil, errs.New(errs.ErrInvalidParams.Code, "grant_types 只支持 authorization_code 与 refresh_token")
		}
	}
	if !hasCode {
		return nil, errs.New(errs.ErrInvalidParams.Code, "grant_types 必须包含 authorization_code")
	}
	if hasRefresh {
		return []string{"authorization_code", "refresh_token"}, nil
	}
	return []string{"authorization_code"}, nil
}

// RegisterClient 动态注册一个公开客户端（无认证）：校验 redirect_uris、
// response_types / grant_types 与 token_endpoint_auth_method=none，生成随机
// client_id，并持久化生效能力集（201 回显同一组值）。未知字段忽略。
func (s *OAuthService) RegisterClient(ctx context.Context, name string, redirectURIs, responseTypes, grantTypes []string, authMethod string) (*model.OAuthClient, error) {
	if len(redirectURIs) == 0 {
		return nil, errs.New(errs.ErrInvalidParams.Code, "redirect_uris 不能为空")
	}
	for _, uri := range redirectURIs {
		if !ValidateRedirectURI(uri) {
			return nil, errs.New(errs.ErrInvalidParams.Code, "redirect_uri 不合法：仅接受 https 或回环地址 http（RFC 8252）")
		}
	}
	if authMethod != "" && authMethod != "none" {
		return nil, errs.New(errs.ErrInvalidParams.Code, "token_endpoint_auth_method 仅接受 none（公开客户端）")
	}
	normalizedResponseTypes, err := normalClientResponseTypes(responseTypes)
	if err != nil {
		return nil, err
	}
	normalizedGrantTypes, err := normalClientGrantTypes(grantTypes)
	if err != nil {
		return nil, err
	}

	raw, err := GenerateApiKeyRaw()
	if err != nil {
		return nil, errs.ErrInternal
	}
	client := &model.OAuthClient{
		ClientID:      raw,
		ClientName:    strings.TrimSpace(name),
		RedirectURIs:  marshalURIs(redirectURIs),
		ResponseTypes: strings.Join(normalizedResponseTypes, " "),
		GrantTypes:    strings.Join(normalizedGrantTypes, " "),
		CreatedAt:     time.Now(),
	}
	if err := s.repo.CreateClient(client); err != nil {
		return nil, errs.ErrInternal
	}

	// 只记元信息：client_id 是授权流程的公开标识可以记；redirect_uri 等不落日志。
	s.log(ctx).Info("OAuth 客户端注册",
		slog.String("client_id", client.ClientID),
		slog.String("client_name", client.ClientName),
	)
	return client, nil
}

// RedirectURIsOf 读出客户端注册的 redirect_uri 列表。
func RedirectURIsOf(client *model.OAuthClient) []string {
	var uris []string
	if err := json.Unmarshal([]byte(client.RedirectURIs), &uris); err != nil {
		return nil
	}
	return uris
}

func marshalURIs(uris []string) string {
	b, err := json.Marshal(uris)
	if err != nil {
		// 字符串列表序列化不会失败；兜底保证合法 JSON。
		return "[]"
	}
	return string(b)
}
