import { beforeEach, describe, expect, it, vi } from "vitest";

const post = vi.fn();
const del = vi.fn();

vi.mock("./client", () => ({
  api: {
    post,
    delete: del,
  },
}));

describe("issueApi.batchClose", () => {
  beforeEach(() => {
    post.mockReset();
    post.mockReturnValue({ json: vi.fn() });
  });

  it("posts to the global endpoint with a 60s timeout for serial upserts", async () => {
    const { issueApi } = await import("./issues");

    issueApi.batchClose({
      items: [
        { issue_id: "11111111-1111-4111-8111-111111111111", state_reason: "completed" },
      ],
    });

    expect(post).toHaveBeenCalledWith("issues/batch-close", {
      json: {
        items: [
          { issue_id: "11111111-1111-4111-8111-111111111111", state_reason: "completed" },
        ],
      },
      timeout: 60_000,
    });
  });

  it("passes dry_run through for preview-only validation", async () => {
    const { issueApi } = await import("./issues");

    issueApi.batchClose({ items: [], dry_run: true });

    expect(post).toHaveBeenCalledWith("issues/batch-close", {
      json: { items: [], dry_run: true },
      timeout: 60_000,
    });
  });
});

describe("issueApi pull request links", () => {
  beforeEach(() => {
    post.mockReset();
    del.mockReset();
    post.mockReturnValue({ json: vi.fn() });
    del.mockReturnValue({ json: vi.fn() });
  });

  it("posts the PR url to the attach endpoint", async () => {
    const { issueApi } = await import("./issues");

    issueApi.attachPullRequest(
      "issue-1",
      "https://github.com/acme/alpha/pull/123",
    );

    expect(post).toHaveBeenCalledWith("issues/issue-1/pull-requests", {
      json: { url: "https://github.com/acme/alpha/pull/123" },
    });
  });

  it("posts to the sync endpoint", async () => {
    const { issueApi } = await import("./issues");

    issueApi.syncPullRequests("issue-1");

    // 拉取整批预算 30s + 写回/读库余量，客户端 120s 等满——不能靠
    // ky 默认 10s 提前掐断服务端 ctx（INT-175）。
    expect(post).toHaveBeenCalledWith("issues/issue-1/pull-requests/sync", {
      timeout: 120_000,
    });
  });

  it("deletes the link by id", async () => {
    const { issueApi } = await import("./issues");

    issueApi.detachPullRequest("issue-1", "link-9");

    expect(del).toHaveBeenCalledWith("issues/issue-1/pull-requests/link-9");
  });
});
