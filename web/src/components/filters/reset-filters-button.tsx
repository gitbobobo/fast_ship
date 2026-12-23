import { RotateCcw } from "lucide-react";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";

/**
 * 列表页筛选行的「重置筛选」。问题列表、日志列表、日志详情共用同一个组件，
 * 免得同一个动作在三处各有一套样式与文案。
 *
 * 没有可重置的筛选时保持可见但禁用：筛选行的高度不随筛选状态变化。
 */
export function ResetFiltersButton({
  onReset,
  disabled,
  className,
}: {
  onReset: () => void;
  disabled: boolean;
  className?: string;
}) {
  return (
    <Button
      variant={disabled ? "ghost" : "outline"}
      onClick={onReset}
      disabled={disabled}
      className={cn("h-8 px-2", className)}
    >
      <RotateCcw className="mr-1.5 h-3.5 w-3.5" />
      重置筛选
    </Button>
  );
}
