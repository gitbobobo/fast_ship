import { useMemo, useState } from "react";
import { ChevronDown, ChevronUp, Copy, Server, ShieldOff } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertDialogTrigger,
} from "@/components/ui/alert-dialog";
import { Skeleton } from "@/components/ui/skeleton";
import { SettingsPageShell } from "@/routes/settings/layout";
import {
  useOAuthAuthorizations,
  useRevokeOAuthAuthorization,
} from "@/lib/hooks/use-oauth";
import { useProjects } from "@/lib/hooks/use-projects";
import { useDeploymentSettings } from "@/lib/hooks/use-deployment";
import { copyWithToast } from "@/lib/copy";
import { formatDate } from "@/lib/utils/format";
import { toast } from "sonner";
import type { components } from "@/types/api.gen";

type OAuthAuthorization = components["schemas"]["OAuthAuthorization"];
type Project = components["schemas"]["Project"];

/** 解析 scope 串（project:<uuid>:read|write，空格分隔）为「项目 id → 读写档」。 */
function parseScopes(scopes: string): Map<string, boolean> {
  const map = new Map<string, boolean>();
  for (const scope of scopes.split(/\s+/).filter(Boolean)) {
    const match = /^project:([^:]+):(read|write)$/.exec(scope);
    if (!match) continue;
    // 任一 write 即视整体为读写档，并覆盖该项目的只读记录。
    map.set(match[1], match[2] === "write" || (map.get(match[1]) ?? false));
  }
  return map;
}

/** 折叠阈值：一屏内最多平铺这么多项目标签，其余收进「+N」。 */
const COLLAPSED_PROJECT_COUNT = 6;

/**
 * 授权范围友好展示：读写档 + 覆盖的项目名（id 对不上名字时退回截断 id）。
 * 项目名按标签流式换行排列，超过阈值折叠为「+N」并可展开，避免多个项目
 * 拼成一整段长文本后不可扫读。
 */
function ScopeSummary({
  authorization,
  projects,
}: {
  authorization: OAuthAuthorization;
  projects: Project[] | undefined;
}) {
  const [expanded, setExpanded] = useState(false);
  const { write, names } = useMemo(() => {
    const scopeMap = parseScopes(authorization.scopes);
    const anyWrite = [...scopeMap.values()].some(Boolean);
    const nameById = new Map((projects ?? []).map((p) => [p.id, p.name]));
    return {
      write: anyWrite,
      names: [...scopeMap.keys()].map(
        (id) => nameById.get(id) ?? `项目 ${id.slice(0, 8)}…`,
      ),
    };
  }, [authorization.scopes, projects]);

  const hasOverflow = names.length > COLLAPSED_PROJECT_COUNT;
  const visibleNames = expanded
    ? names
    : names.slice(0, COLLAPSED_PROJECT_COUNT);
  const hiddenCount = names.length - visibleNames.length;

  return (
    <div className="flex min-w-0 flex-col items-start gap-1.5">
      <Badge variant="secondary" className="px-2 py-0.5 text-muted-foreground">
        权限 · {write ? "读写" : "只读"}
      </Badge>
      {/* 不给容器加 title：它会被当成可访问名，把折叠起来的项目也读出来。 */}
      <ul className="flex w-full min-w-0 flex-wrap gap-1">
        {visibleNames.map((name, index) => (
          <li
            key={`${index}-${name}`}
            className="inline-flex max-w-full items-start rounded-full border bg-muted/40 px-2 py-0.5 text-xs text-foreground"
          >
            {/* 不截断：这个单元格的作用就是核对被授权的项目，完整名字要直接可读。 */}
            <span className="min-w-0 whitespace-normal wrap-anywhere">{name}</span>
          </li>
        ))}
      </ul>

      {/* 折叠开关独占一行、和标签同一套 chip 外观，不挤在标签流末尾。 */}
      {hasOverflow && (
        <Button
          variant="outline"
          size="xs"
          className="h-7 gap-1 rounded-full px-2 text-xs"
          aria-expanded={expanded}
          onClick={() => setExpanded(!expanded)}
        >
          {expanded ? "收起" : `+${hiddenCount} 展开`}
          {expanded ? (
            <ChevronUp className="h-3 w-3" />
          ) : (
            <ChevronDown className="h-3 w-3" />
          )}
        </Button>
      )}
    </div>
  );
}

/**
 * MCP 服务地址：由部署设置的 public_url 拼出 `{base}/mcp`（INT-222 的资源标识），
 * 供客户端直接复制。未配置对外地址时提示去部署设置填写，不展示半截地址。
 */
function MCPServerAddress() {
  const { data, isLoading } = useDeploymentSettings();
  const publicUrl = data?.public_url ?? "";
  const mcpUrl = publicUrl ? `${publicUrl}/mcp` : "";

  return (
    <div className="rounded-xl border p-4">
      <div className="flex items-start gap-3">
        <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-full bg-muted text-foreground">
          <Server className="h-4 w-4" />
        </div>
        <div className="min-w-0 flex-1 space-y-2">
          <p className="font-medium">MCP 服务地址</p>
          {isLoading ? (
            <Skeleton className="h-8 w-72 rounded-md" />
          ) : mcpUrl ? (
            <div className="flex min-w-0 items-center gap-2">
              <code className="min-w-0 flex-1 truncate rounded-md border bg-muted px-2 py-1.5 text-sm">
                {mcpUrl}
              </code>
              <Button
                variant="outline"
                size="sm"
                aria-label="复制 MCP 服务地址"
                onClick={() => void copyWithToast(mcpUrl, "已复制 MCP 服务地址")}
              >
                <Copy className="mr-1.5 h-3.5 w-3.5" />
                复制
              </Button>
            </div>
          ) : (
            <p className="text-xs text-muted-foreground">
              尚未配置对外访问地址（public_url），请联系管理员在设置「部署」页填写后刷新本页。
            </p>
          )}
        </div>
      </div>
    </div>
  );
}

export default function OAuthAppsPage() {
  const { data: authorizations, isLoading } = useOAuthAuthorizations();
  const { data: projectsPage } = useProjects();
  const projects = projectsPage?.items;
  const revoke = useRevokeOAuthAuthorization();

  const handleRevoke = async (id: string) => {
    try {
      await revoke.mutateAsync(id);
      toast.success("已吊销该应用的授权");
    } catch {
      toast.error("吊销失败，请重试");
    }
  };

  return (
    <SettingsPageShell wide>
      <div className="space-y-6">
        <div>
          <h2 className="text-lg font-medium">已授权的应用</h2>
          <p className="text-sm text-muted-foreground">
            通过 OAuth 授权接入的应用会出现在这里，吊销后其授权码与会话立即失效。
          </p>
        </div>

        <MCPServerAddress />

        {isLoading ? (
          <div className="space-y-3">
            {Array.from({ length: 3 }).map((_, i) => (
              <Skeleton key={i} className="h-10 rounded" />
            ))}
          </div>
        ) : !authorizations?.length ? (
          <div className="rounded-lg border bg-muted/40 py-12 text-center">
            <p className="text-sm text-muted-foreground">还没有已授权的应用</p>
            <p className="mt-1 text-xs text-muted-foreground">
              当 MCP 客户端请求访问你的项目时，可在这里统一管理或吊销
            </p>
          </div>
        ) : (
          <div className="overflow-x-auto rounded-lg border">
            <Table className="table-fixed min-w-[44rem]">
              <TableHeader>
                <TableRow>
                  {/* 小屏收窄应用列，把宽度让给授权范围。 */}
                  <TableHead className="w-32 sm:w-48">应用</TableHead>
                  <TableHead>授权范围</TableHead>
                  <TableHead className="w-40">授权时间</TableHead>
                  {/* 表格在窄屏横向滚动，操作列贴右缘保证「吊销」始终可见。 */}
                  <TableHead className="sticky right-0 z-10 w-24 border-l bg-background text-right">
                    操作
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {authorizations.map((auth) => (
                  <TableRow
                    key={auth.id}
                    // 行内的折叠开关带 aria-expanded，而 TableRow 基样式会把
                    // `has(*[aria-expanded=true])` 的行涂成 muted——那是给可展开
                    // 详情行用的。这里只在未悬停时抵消（:not(:hover) 让选择器特异性
                    // 高于基样式），悬停底色仍由基样式提供。
                    className="[&:not(:hover)]:has-aria-expanded:bg-transparent"
                  >
                    <TableCell
                      className="font-medium"
                      title={auth.client_name}
                    >
                      {/* 同名应用可能有多条授权，补一行项目总数方便区分。 */}
                      <span className="block truncate">{auth.client_name}</span>
                      <span className="block text-xs font-normal text-muted-foreground">
                        {parseScopes(auth.scopes).size} 个项目
                      </span>
                    </TableCell>
                    <TableCell>
                      <ScopeSummary authorization={auth} projects={projects} />
                    </TableCell>
                    <TableCell>{formatDate(auth.created_at)}</TableCell>
                    <TableCell className="sticky right-0 border-l bg-background text-right">
                      <AlertDialog>
                        <AlertDialogTrigger
                          render={
                            <Button
                              variant="ghost"
                              size="sm"
                              className="text-destructive hover:bg-destructive/10 hover:text-destructive"
                              aria-label={`吊销 ${auth.client_name} 的授权`}
                            />
                          }
                        >
                          <ShieldOff className="mr-1.5 h-3.5 w-3.5" />
                          吊销
                        </AlertDialogTrigger>
                        <AlertDialogContent>
                          <AlertDialogHeader>
                            <AlertDialogTitle>
                              吊销 {auth.client_name} 的授权？
                            </AlertDialogTitle>
                            <AlertDialogDescription>
                              吊销后该应用将立即失去对所选项目的访问，需重新授权才能恢复。
                            </AlertDialogDescription>
                          </AlertDialogHeader>
                          <AlertDialogFooter>
                            <AlertDialogCancel>取消</AlertDialogCancel>
                            <AlertDialogAction
                              variant="destructive"
                              onClick={() => handleRevoke(auth.id)}
                            >
                              确认吊销
                            </AlertDialogAction>
                          </AlertDialogFooter>
                        </AlertDialogContent>
                      </AlertDialog>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
      </div>
    </SettingsPageShell>
  );
}
