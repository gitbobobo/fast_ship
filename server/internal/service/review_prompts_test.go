package service

import (
	"strings"
	"testing"

	"github.com/godbobo/fast_ship/server/internal/model"
)

// INT-158 提示词凭证节：两份系统提示词都必须指导 agent 把运行令牌放进 curl
// 配置文件（argv 只剩文件路径）、不进命令行参数/进程列表；渲染后凭证节里仍
// 含真实 fsr_ 令牌（首条消息传输方式不变）。
// INT-169：端点全部 run 作用域（/runs/<run id>/...）；凭证节要求建
// fast-ship-review-<run_id>-<随机后缀> 独立目录、禁共享固定路径。
func TestRenderReviewPromptCredentials(t *testing.T) {
	run := &model.ReviewRun{
		ID:            "run-x",
		IntegrationID: model.ForgeIntegrationBuiltinGitHubID,
		RepoFullName:  "o/r", PRNumber: 7, PRTitle: "t", PRURL: "https://x/pr/7",
		HeadSHA: "sha", BaseRef: "main", HeadRef: "feat",
	}
	for _, kind := range []model.ReviewKind{model.ReviewKindCode, model.ReviewKindVisual} {
		run.Kind = kind
		prompt := renderReviewPrompt(run, "https://fs.example/", "fsr_testtoken123", "", 1, 3)
		if !strings.Contains(prompt, "## 临时目录与凭证") {
			t.Fatalf("%s 提示词缺临时目录与凭证节", kind)
		}
		if !strings.Contains(prompt, "fast-ship-review-run-x-") {
			t.Fatalf("%s 提示词缺按运行隔离的临时目录名", kind)
		}
		if !strings.Contains(prompt, "/api/review-agent/runs/run-x/") {
			t.Fatalf("%s 提示词的接口未按 run 作用域渲染", kind)
		}
		if strings.Contains(prompt, "{{run_id}}") || strings.Contains(prompt, "{{run_token}}") {
			t.Fatalf("%s 提示词有未渲染的占位符", kind)
		}
		if !strings.Contains(prompt, "curl -K <绝对路径>") {
			t.Fatalf("%s 提示词缺 curl -K 配置文件用法", kind)
		}
		if strings.Contains(prompt, "$(cat") {
			t.Fatalf("%s 提示词的命令替换会让令牌泄进进程参数", kind)
		}
		if !strings.Contains(prompt, `header = "Authorization: Bearer fsr_testtoken123"`) {
			t.Fatalf("%s 渲染后凭证节的配置文件示例应含真实令牌", kind)
		}
	}
}

func TestRenderReviewPromptObjectRead(t *testing.T) {
	run := &model.ReviewRun{
		ID:            "run-170",
		IntegrationID: model.ForgeIntegrationBuiltinGitHubID,
		RepoFullName:  "o/r", PRNumber: 7, PRTitle: "t", PRURL: "https://x/pr/7",
		BaseSHA: "base170", HeadSHA: "sha170", BaseRef: "main", HeadRef: "feat-1",
	}
	run.Kind = model.ReviewKindCode
	code := renderReviewPrompt(run, "https://fs.example.com", "fsr_tok", "", 1, 3)

	for _, want := range []string{"git cat-file", "git diff base170...sha170", "git show sha170:", "git ls-tree", "git grep", "--no-write-fetch-head", "--refmap= origin base170 sha170", "禁止提交结论"} {
		if !strings.Contains(code, want) {
			t.Fatalf("缺少 %s", want)
		}
	}
	for _, bad := range []string{"git checkout", "git worktree", "git branch", "当前 HEAD", "{{"} {
		if strings.Contains(code, bad) {
			t.Fatalf("残留 %s", bad)
		}
	}
	// 视觉模板：无收尾节、无 cleanup 行；结束文案原文保留。
	run.Kind = model.ReviewKindVisual
	visual := renderReviewPrompt(run, "https://fs.example.com", "fsr_tok", "", 1, 3)
	if strings.Contains(visual, "收尾") || strings.Contains(visual, "cleanup: worktree=") {
		t.Fatal("视觉模板不应含收尾节（视觉不开工作区）")
	}
	if !strings.Contains(visual, "提交成功即结束") {
		t.Fatal("视觉模板应保留「提交成功即结束」原文")
	}
}

// TestRenderReviewPromptVisualImageBudget INT-186 读图预算：视觉提示词写明
// 清单给审查尺寸地址（原图按需）、单张/整轮读入预算、成对读取；代码提示词
// 不含截图读图预算（只动视觉模板）。
func TestRenderReviewPromptVisualImageBudget(t *testing.T) {
	run := &model.ReviewRun{
		ID:            "run-186",
		IntegrationID: model.ForgeIntegrationBuiltinGitHubID,
		RepoFullName:  "o/r", PRNumber: 7, PRTitle: "t", PRURL: "https://x/pr/7",
		HeadSHA: "sha", BaseRef: "main", HeadRef: "feat",
	}
	run.Kind = model.ReviewKindVisual
	visual := renderReviewPrompt(run, "https://fs.example.com", "fsr_tok", "", 1, 3)
	for _, want := range []string{
		"## 读图预算",
		"{items:[{id,label,url,width,height,original_url,served}],changed}",
		"served=scaled` 的行返回长边 ≤1536 的 JPEG",
		"original_*` 的行返回原图字节",
		"original_url` 是原图地址",
		"默认已带缩放参数与单张预算，不要自己加参数改尺寸或抬高预算",
		"original_url` 只用于细节复核",
		"≤500KB",
		"≤4MB",
		"served=scaled` 的行是预算内的审查尺寸变体，正常读",
		"served=original_light` 是原图字节但落在单张预算内（长边 ≤1536 且文件不超预算），照常可读",
		"served=original_heavy` 的行是原图字节且不受预算保护",
		"必须看的读完即停，并在结论里注明读的是原图",
		"取图失败（404）时把该图写进",
		"不要改读 ",
		"reason 写明预算截断",
		"不要把全部截图一次性读进上下文",
	} {
		if !strings.Contains(visual, want) {
			t.Fatalf("视觉提示词缺读图预算关键条目: %q", want)
		}
	}

	// 代码模板不含截图读图预算。
	run.Kind = model.ReviewKindCode
	code := renderReviewPrompt(run, "https://fs.example.com", "fsr_tok", "", 1, 3)
	if strings.Contains(code, "读图预算") || strings.Contains(code, "original_url") {
		t.Fatal("代码提示词不应含截图读图预算")
	}
}
