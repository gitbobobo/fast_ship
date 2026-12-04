package service

import (
	"context"
)

// ---- 发现端点 ----

// OAuthProtectedResourceMetadata RFC 9728 资源服务器元数据。
//
// 不声明 scopes_supported（RFC 9728 §2 的可选字段）：本服务的 scope 由授权时
// 用户勾选的项目集合决定，发现阶段列不出真实取值，写模板只会让客户端误以为
// 存在名为 project:<uuid>:read 的固定 scope；实际作用域在同意页选择后由服务端
// 生成，随 token 响应返回。
type OAuthProtectedResourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
}

// OAuthAuthorizationServerMetadata RFC 8414 授权服务器元数据。
//
// 键名必须是 RFC 8414 §2 的规范名（*_supported）。其中只有
// response_types_supported 是必填能力键，缺键时客户端直接拒绝；其余三项虽为
// 可选，省略会回落到 RFC 缺省值（grant_types_supported 缺省含 implicit、
// token_endpoint_auth_methods_supported 缺省 client_secret_basic），与本服务
// 「公开客户端 + 强制 PKCE」不符，所以四项都显式声明。同样省略
// scopes_supported（无可枚举初始 scope）。
//
// authorization_response_iss_parameter_supported 声明回调里始终带 iss
// （RFC 9207），客户端可据此校验授权响应确实来自本 issuer。
type OAuthAuthorizationServerMetadata struct {
	Issuer                                     string   `json:"issuer"`
	AuthorizationEndpoint                      string   `json:"authorization_endpoint"`
	TokenEndpoint                              string   `json:"token_endpoint"`
	RegistrationEndpoint                       string   `json:"registration_endpoint"`
	ResponseTypesSupported                     []string `json:"response_types_supported"`
	GrantTypesSupported                        []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported              []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported          []string `json:"token_endpoint_auth_methods_supported"`
	AuthorizationResponseIssParameterSupported bool     `json:"authorization_response_iss_parameter_supported"`
}

// ProtectedResourceMetadata GET /.well-known/oauth-protected-resource。
func (s *OAuthService) ProtectedResourceMetadata(ctx context.Context) (*OAuthProtectedResourceMetadata, error) {
	issuer, err := s.Issuer(ctx)
	if err != nil {
		return nil, err
	}
	return &OAuthProtectedResourceMetadata{
		Resource:             CanonicalResource(issuer),
		AuthorizationServers: []string{issuer},
	}, nil
}

// AuthorizationServerMetadata GET /.well-known/oauth-authorization-server。
// issuer 根路径即可发现：该端点挂在根路径下，不在 /api 下。
func (s *OAuthService) AuthorizationServerMetadata(ctx context.Context) (*OAuthAuthorizationServerMetadata, error) {
	issuer, err := s.Issuer(ctx)
	if err != nil {
		return nil, err
	}
	return &OAuthAuthorizationServerMetadata{
		Issuer:                                     issuer,
		AuthorizationEndpoint:                      issuer + OAuthAuthorizePath,
		TokenEndpoint:                              issuer + "/oauth/token",
		RegistrationEndpoint:                       issuer + "/oauth/register",
		ResponseTypesSupported:                     []string{"code"},
		GrantTypesSupported:                        []string{"authorization_code", "refresh_token"},
		CodeChallengeMethodsSupported:              []string{OAuthChallengeMethodS256},
		TokenEndpointAuthMethodsSupported:          []string{"none"},
		AuthorizationResponseIssParameterSupported: true,
	}, nil
}
