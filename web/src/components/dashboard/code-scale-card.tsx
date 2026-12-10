import { useMemo, useState } from "react";
import { AlertTriangle, ChevronDown, FolderGit2 } from "lucide-react";
import { Card, CardContent } from "@/components/ui/card";
import { SectionUnavailable } from "@/components/dashboard/panel-bits";
import { cn } from "@/lib/utils";
import type { components } from "@/types/api.gen";

type CodeScaleBlock = components["schemas"]["DashboardCodeScale"];
type CodeScaleRepo = components["schemas"]["DashboardCodeScaleRepo"];
type CodeLanguage = components["schemas"]["DashboardCodeLanguage"];

/** 折叠阈值：超过 10 个代码库时，尾部合成一行不可点的「其他 N 个代码库」。 */
const MAX_REPO_ROWS = 10;

/** 占比条前 3 语言各占一段固定色，其余语言合并进「其他」中性段。 */
const LANG_BAR_CLASSES = [
  "bg-blue-500/70",
  "bg-emerald-500/70",
  "bg-amber-500/70",
];
const LANG_OTHER_CLASS = "bg-muted-foreground/40";

/** status≠ready 时的徽章文案：只说状态，不铺 git 原文（原文里常带克隆地址）。 */
const STATUS_FALLBACK: Partial<Record<CodeScaleRepo["status"], string>> = {
  pending: "尚未采集",
  cloning: "采集中",
  failed: "采集失败",
  too_large: "仓库过大",
};

/** 千分位分组（zh-CN 与 en 同为逗号），测试断言按 "1,200" 形式。 */
export function formatLines(value: number) {
  return value.toLocaleString("zh-CN");
}

/**
 * 「代码规模」卡（INT-250）：按代码库去重的行数统计。纯展示，数据由页面
 * 装配；加载/失败时页面不挂载本卡，块级 complete=false 显示「暂不可用」，
 * 不渲染任何清零占位。
 */
export function CodeScaleCard({ scale }: { scale: CodeScaleBlock }) {
  // 与后端同键（code_lines 降序）重排一次：展示顺序是本卡的展示不变量，
  // 不依赖传输顺序；非 ready 行 code_lines 为 0 自然沉底。
  const repos = useMemo(
    () =>
      scale.repos
        .slice()
        .sort(
          (a, b) =>
            b.code_lines - a.code_lines ||
            `${a.owner}/${a.repo}`.localeCompare(`${b.owner}/${b.repo}`),
        ),
    [scale.repos],
  );
  const visible = repos.slice(0, MAX_REPO_ROWS);
  const hiddenCount = repos.length - visible.length;
  // 占比条的宽度按行数比例画（当前最大仓库占满）：代码库之间的大小差要看得
  // 见，否则两根等长的条形会让人以为体量相当。
  const maxLines = repos.reduce(
    (max, repo) => (repo.status === "ready" ? Math.max(max, repo.code_lines) : max),
    0,
  );

  return (
    <Card className="overflow-hidden" data-testid="code-scale-card">
      <CardContent className="p-5">
        <div className="mb-4 flex items-center justify-between gap-3">
          <div>
            <div className="flex items-center gap-2">
              <FolderGit2 className="h-4 w-4 shrink-0 text-muted-foreground" />
              <h3 className="text-sm font-semibold">代码规模</h3>
            </div>
            {/* 与「代码变更」卡（物理行）口径不同：这里只算代码行；本卡不受
                右侧代码变更卡的项目下拉影响，范围写进副标题免得被误读 */}
            <p className="text-xs text-muted-foreground">
              全部代码库 · 按代码库去重 · 仅代码行（不含注释与空行）
            </p>
          </div>
        </div>

        {/* 卡片的第一个问题「代码库现在多大」，所以合计是主数字；降级载荷的
            total_code_lines 是清零占位，绝不能当真实读数 */}
        {scale.complete !== false && scale.total_code_lines > 0 && (
          <div className="mb-4 flex items-baseline gap-1.5">
            <span className="text-2xl font-semibold leading-none tabular-nums">
              {formatLines(scale.total_code_lines)}
            </span>
            <span className="text-xs text-muted-foreground">行代码</span>
          </div>
        )}

        {scale.complete === false ? (
          <SectionUnavailable />
        ) : repos.length === 0 ? (
          // 与代码变更卡的空态同高、同样居中：同一屏里两张卡因为同一个原因
          // 空着，排布要一致，否则像是两个不同的组件状态
          <div className="flex h-[120px] items-center justify-center">
            <p className="text-xs text-muted-foreground">
              暂无已绑定代码仓的项目
            </p>
          </div>
        ) : (
          <ul className="space-y-4">
            {visible.map((repo) => (
              <RepoRow key={repo.repo_key} repo={repo} maxLines={maxLines} />
            ))}
          </ul>
        )}

        {/* 折叠行没有真实入口，不可点 */}
        {scale.complete !== false && hiddenCount > 0 && (
          <div className="mt-4 text-xs text-muted-foreground">
            其他 {hiddenCount} 个代码库
          </div>
        )}
      </CardContent>
    </Card>
  );
}

/** 单个代码库行：ready 行有行数与语言占比，其余状态只给状态徽章、不出数字。 */
function RepoRow({
  repo,
  maxLines,
}: {
  repo: CodeScaleRepo;
  maxLines: number;
}) {
  const [expanded, setExpanded] = useState(false);
  const ready = repo.status === "ready";
  const hasLanguages = ready && repo.languages.length > 0 && repo.code_lines > 0;
  const statusLabel = STATUS_FALLBACK[repo.status] ?? "暂不可用";
  // 原因可能是 git 的整句报错（含克隆地址）：只进 title / aria-label，
  // 不铺在界面上，也不截断在一半的 URL 上。后端对 pending 仓会把 error
  // 填成同一句状态短句，重复念两遍（「尚未采集：尚未采集」）没有意义。
  const reason = repo.error || statusLabel;
  const label = reason === statusLabel ? statusLabel : `${statusLabel}：${reason}`;

  return (
    <li className="space-y-2" data-testid="code-scale-row">
      <div className="flex items-start justify-between gap-3">
        <div className="min-w-0">
          {/* 多个项目共用一个仓库时只出现一行，项目名「、」连接并截断 */}
          <div
            className="truncate text-xs font-medium"
            title={repo.project_names.join("、")}
          >
            {repo.project_names.join("、")}
          </div>
          <div
            className="truncate text-[11px] text-muted-foreground"
            title={`${repo.owner}/${repo.repo}`}
          >
            {repo.owner}/{repo.repo}
          </div>
        </div>
        {ready ? (
          // 与合计同一记法：带「行」单位，字重低于合计
          <span className="shrink-0 text-[13px] tabular-nums">
            {formatLines(repo.code_lines)} 行
          </span>
        ) : (
          // 非 ready 行的 code_lines 恒为 0，不是真实读数：只给状态，不给数字。
          // 图标 + 文案一起表达失败，不只靠颜色区分。
          <span
            title={reason}
            aria-label={label}
            className="inline-flex shrink-0 items-center gap-1 rounded-full bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-700 dark:text-amber-400"
          >
            <AlertTriangle aria-hidden="true" className="h-3 w-3 shrink-0" />
            {statusLabel}
          </span>
        )}
      </div>

      {hasLanguages && (
        <>
          <LanguageBar
            languages={repo.languages}
            totalCode={repo.code_lines}
            maxLines={maxLines}
          />
          {/* 展开控件是有动作的按钮，不是说明文字：边框 + 28px 点击区 +
              hover/焦点态，文案带动作词，chevron 随状态旋转 */}
          <button
            type="button"
            aria-expanded={expanded}
            onClick={() => setExpanded((open) => !open)}
            className="inline-flex min-h-7 items-center gap-1 rounded-md border border-border px-2 py-1 text-[11px] text-muted-foreground transition-colors hover:bg-muted hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
          >
            <ChevronDown
              aria-hidden="true"
              className={cn("h-3 w-3 transition-transform", expanded && "rotate-180")}
            />
            {expanded
              ? "收起语言明细"
              : `展开 ${repo.languages.length} 种语言明细`}
          </button>
          {expanded && <LanguageDetails languages={repo.languages} />}
        </>
      )}
      {ready && !hasLanguages && (
        <p className="text-[11px] text-muted-foreground">暂无语言统计</p>
      )}
    </li>
  );
}

/**
 * 前 3 语言占比条 + 「其他」合并段。条宽本身按行数占最大仓的比例画（留淡轨
 * 显对照），内部再按语言分段，条段与图例小圆点逐一同色。
 */
function LanguageBar({
  languages,
  totalCode,
  maxLines,
}: {
  languages: CodeLanguage[];
  totalCode: number;
  maxLines: number;
}) {
  const top = languages.slice(0, 3);
  const topSum = top.reduce((sum, lang) => sum + lang.code, 0);
  const other = Math.max(totalCode - topSum, 0);

  const segments = [
    ...top.map((lang, index) => ({
      key: lang.name,
      value: lang.code,
      className: LANG_BAR_CLASSES[index],
    })),
    // 「其他」合并剩余全部语言； languages 按 code 降序，index≥3 即剩余
    ...(other > 0
      ? [
          {
            key: "其他",
            value: other,
            className: LANG_OTHER_CLASS,
          },
        ]
      : []),
  ].filter((segment) => segment.value > 0);

  return (
    <div data-testid="code-scale-langbar">
      <div className="relative h-1.5 w-full overflow-hidden rounded-full bg-muted">
        <div
          className="absolute inset-y-0 left-0 flex overflow-hidden rounded-full"
          style={{ width: `${maxLines > 0 ? (totalCode / maxLines) * 100 : 100}%` }}
        >
          {segments.map((segment) => (
            <div
              key={segment.key}
              className={segment.className}
              style={{ width: `${(segment.value / totalCode) * 100}%` }}
            />
          ))}
        </div>
      </div>
      <div className="mt-1.5 flex flex-wrap gap-x-3 gap-y-1 text-[11px] text-muted-foreground">
        {segments.map((segment) => (
          <span
            key={segment.key}
            className="inline-flex items-center gap-1.5 tabular-nums"
          >
            <span
              aria-hidden="true"
              className={`h-2 w-2 shrink-0 rounded-full ${segment.className}`}
            />
            <span>
              {segment.key} {percentLabel(segment.value, totalCode)}
            </span>
          </span>
        ))}
      </div>
    </div>
  );
}

/** 占比整数百分比；非零但四舍五入到 0% 时显示 <1%，别把小语言画没了。 */
function percentLabel(value: number, total: number) {
  const percent = Math.round((value / total) * 100);
  if (value > 0 && percent === 0) return "<1%";
  return `${percent}%`;
}

/** 展开的语言明细：全部语言逐行给出 code/comment/blank/files。 */
function LanguageDetails({ languages }: { languages: CodeLanguage[] }) {
  return (
    <ul className="space-y-1 rounded-md bg-muted/40 p-2.5">
      {languages.map((lang) => (
        <li
          key={lang.name}
          className="flex items-center justify-between gap-2 text-[11px]"
        >
          <span className="shrink-0 font-medium">{lang.name}</span>
          <span className="min-w-0 truncate text-right tabular-nums text-muted-foreground">
            代码 {formatLines(lang.code)} · 注释 {formatLines(lang.comment)} ·
            空行 {formatLines(lang.blank)} · {formatLines(lang.files)} 个文件
          </span>
        </li>
      ))}
    </ul>
  );
}
