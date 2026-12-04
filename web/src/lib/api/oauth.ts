import type { components } from "@/types/api.gen";
import { api, decodeApiError } from "./client";

/** 契约类型直接引用 api.gen.ts；字段语义见 openapi.yaml 的 @description。 */
type Schemas = components["schemas"];

type OAuthAuthorizePreview = Schemas["OAuthAuthorizePreview"];
type OAuthAuthorizeRequest = Schemas["OAuthAuthorizeRequest"];
type OAuthAuthorizeResult = Schemas["OAuthAuthorizeResult"];
type OAuthAuthorization = Schemas["OAuthAuthorization"];

/** 同意页预取参数：只带 GET /oauth/authorize 签发的签名上下文。 */
export interface OAuthAuthorizeParams {
  request: string;
}

export const oauthApi = {
  /** 授权预览：客户端名 + 当前用户项目清单（显式 scope 时锁定权限集）。 */
  preview: (params: OAuthAuthorizeParams) =>
    api
      .get("oauth/authorize", { searchParams: { request: params.request } })
      .json<ApiResponse<OAuthAuthorizePreview>>(),

  /** 提交授权，返回服务端拼好的 redirect（含 code 与 state）。 */
  authorize: (data: OAuthAuthorizeRequest) =>
    decodeApiError(
      api
        .post("oauth/authorize", { json: data })
        .json<ApiResponse<OAuthAuthorizeResult>>(),
    ),

  list: () =>
    api.get("oauth/authorizations").json<ApiResponse<OAuthAuthorization[]>>(),

  revoke: (id: string) =>
    api.delete(`oauth/authorizations/${id}`).json<ApiResponse<null>>(),
};
