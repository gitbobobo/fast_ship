import { describe, expect, it } from "vitest";
import {
  parseBatchCloseList,
  selectSubmitableEntries,
} from "./batch-close-list";

const ID_A = "11111111-1111-4111-8111-111111111111";
const ID_B = "22222222-2222-4222-8222-222222222222";
const ID_C = "33333333-3333-4333-8333-333333333333";

describe("parseBatchCloseList 头行", () => {
  it("空文本报「不是可识别的关闭清单」", () => {
    const parsed = parseBatchCloseList("   \n\n```");
    expect(parsed.entries).toEqual([]);
    expect(parsed.error).toContain("不是可识别的关闭清单");
  });

  it("头行缺失或写错时整体拒绝，不产出条目", () => {
    for (const text of [
      `${ID_A} completed`,
      "fast-ship-close v2\n" + `${ID_A} completed`,
    ]) {
      const parsed = parseBatchCloseList(text);
      expect(parsed.entries).toEqual([]);
      expect(parsed.error).toContain("不是可识别的关闭清单");
    }
  });

  it("头行容忍首尾空白", () => {
    const parsed = parseBatchCloseList(
      `  fast-ship-close v1  \n${ID_A} completed`,
    );
    expect(parsed.error).toBeUndefined();
    expect(parsed.entries).toHaveLength(1);
  });
});

describe("parseBatchCloseList 条目", () => {
  it("正常清单：剥离注释、跳过空行与代码围栏、行号按原始文本计", () => {
    const text = [
      "```markdown",
      "fast-ship-close v1",
      "```",
      "",
      `${ID_A} completed      # INT-12 标题 理由`,
      "",
      "```",
      `${ID_B} not_planned    # GH-34 重复`,
      "```",
    ].join("\n");

    const parsed = parseBatchCloseList(text);
    expect(parsed.error).toBeUndefined();
    expect(parsed.entries).toHaveLength(2);

    expect(parsed.entries[0]).toMatchObject({
      lineNumber: 5,
      issueId: ID_A,
      stateReason: "completed",
      valid: true,
    });
    expect(parsed.entries[0].raw).toContain("# INT-12 标题 理由");

    expect(parsed.entries[1]).toMatchObject({
      lineNumber: 8,
      issueId: ID_B,
      stateReason: "not_planned",
      valid: true,
    });
  });

  it("非法行作废但保留行号与原文，不作废其余行", () => {
    const text = [
      "fast-ship-close v1",
      "not-a-uuid completed",
      `${ID_A} later`,
      `${ID_B}`,
      `${ID_C} completed`,
    ].join("\n");

    const parsed = parseBatchCloseList(text);
    expect(parsed.error).toBeUndefined();
    expect(parsed.entries).toHaveLength(4);

    const invalid = parsed.entries.filter((entry) => !entry.valid);
    expect(invalid).toHaveLength(3);
    for (const entry of invalid) {
      expect(entry.note).toBe("无法解析");
      expect(entry.lineNumber).toBeGreaterThan(1);
      expect(entry.raw.length).toBeGreaterThan(0);
    }
    // 正常行不受影响，且行号与原文一致
    expect(parsed.entries[3]).toMatchObject({
      lineNumber: 5,
      issueId: ID_C,
      valid: true,
    });
  });

  it("同一 issue_id 以最后一行为准，前面的行标重复且不作废其余行", () => {
    const text = [
      "fast-ship-close v1",
      `${ID_A} completed`,
      `${ID_B} completed`,
      `${ID_A} not_planned   # 改主意了`,
    ].join("\n");

    const parsed = parseBatchCloseList(text);
    expect(parsed.entries[0]).toMatchObject({
      issueId: ID_A,
      valid: false,
      duplicate: true,
      note: "重复，已按最后一行",
    });
    // 最后一行生效
    expect(parsed.entries[2]).toMatchObject({
      issueId: ID_A,
      stateReason: "not_planned",
      valid: true,
    });
    // 重复行不作废无关行
    expect(parsed.entries[1]).toMatchObject({ issueId: ID_B, valid: true });
  });

  it("容忍行首尾空白与 CRLF", () => {
    const parsed = parseBatchCloseList(
      `fast-ship-close v1\r\n  ${ID_A}  completed  \r\n`,
    );
    expect(parsed.error).toBeUndefined();
    expect(parsed.entries[0]).toMatchObject({
      issueId: ID_A,
      stateReason: "completed",
      valid: true,
    });
  });
});

describe("selectSubmitableEntries", () => {
  it("只保留可提交条目：非法行与被重复覆盖的行都被过滤", () => {
    const text = [
      "fast-ship-close v1",
      `${ID_A} completed`,
      `${ID_A} not_planned`,
      "bad line",
      `${ID_B} completed`,
    ].join("\n");

    const parsed = parseBatchCloseList(text);
    const submitable = selectSubmitableEntries(parsed.entries);
    expect(submitable.map((entry) => entry.issueId)).toEqual([ID_A, ID_B]);
    expect(submitable[0].stateReason).toBe("not_planned");
  });
});

describe("parseBatchCloseList 边界", () => {
  it("头行之后整行的注释与围栏一样被忽略，不产生无效条目", () => {
    const parsed = parseBatchCloseList(
      [
        "fast-ship-close v1",
        "# 下面是不计划做的事项",
        "   # 缩进的注释也算",
        `${ID_A} not_planned`,
      ].join("\n"),
    );
    expect(parsed.error).toBeUndefined();
    expect(parsed.entries).toHaveLength(1);
    expect(parsed.entries[0]).toMatchObject({ issueId: ID_A, valid: true });
  });

  it("同一 id 的最后一行原因写错时该 id 整组不提交，不让前一行顶替", () => {
    const parsed = parseBatchCloseList(
      [
        "fast-ship-close v1",
        `${ID_A} completed`,
        `${ID_B} completed`,
        `${ID_A} not_planed`,
      ].join("\n"),
    );
    const submitable = selectSubmitableEntries(parsed.entries);
    expect(submitable.map((entry) => entry.issueId)).toEqual([ID_B]);
    expect(parsed.entries[0]).toMatchObject({ duplicate: true, valid: false });
    expect(parsed.entries[2].valid).toBe(false);
    expect(parsed.entries[2].note).toContain("最后一行无法解析");
  });

  it("issue_id 按小写归一，大小写变体视为同一条", () => {
    const parsed = parseBatchCloseList(
      [
        "fast-ship-close v1",
        `${ID_A.toUpperCase()} completed`,
        `${ID_A} not_planned`,
      ].join("\n"),
    );
    const submitable = selectSubmitableEntries(parsed.entries);
    expect(submitable).toHaveLength(1);
    expect(submitable[0].issueId).toBe(ID_A);
    expect(submitable[0].stateReason).toBe("not_planned");
  });
});
