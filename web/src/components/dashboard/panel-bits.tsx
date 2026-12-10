/**
 * 仪表盘卡共用的小件：降级占位。
 * 只放纯展示逻辑，不带数据获取； INT-250 删掉「AI 运行」「发布节奏」两卡后，
 * 仅剩降级占位这一个导出。
 */

/** 块级降级（complete=false）的标准占位：零值是清零占位，不能当真实读数。 */
export function SectionUnavailable() {
  return <p className="text-xs text-muted-foreground">暂不可用</p>;
}
