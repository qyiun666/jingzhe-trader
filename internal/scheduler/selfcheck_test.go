package scheduler

import (
	"context"
	"strings"
	"testing"

	"jingzhe-trader/internal/model"
	"jingzhe-trader/internal/store"
)

// dailyMailLine 取自检区块里「日报邮件」那一行。
func dailyMailLine(t *testing.T, block string) string {
	t.Helper()
	for _, ln := range strings.Split(block, "\n") {
		if strings.Contains(ln, "日报邮件") {
			return ln
		}
	}
	t.Fatalf("自检区块缺少「日报邮件」行:\n%s", block)
	return ""
}

// TestBuildDailyBlockPreSendDoesNotFalseAlarmM5 发送前生成的 M5 正文不得把当日尚无
// mail:M5 轨迹判成未发送（该轨迹行在发送成功后才写入）。
func TestBuildDailyBlockPreSendDoesNotFalseAlarmM5(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir() + "/selfcheck.db")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer st.Close()
	const date = "20261218"

	block := BuildDailyBlock(ctx, st, date, 1)
	if !strings.Contains(block, "== 静默失败自检（6 项）==") {
		t.Errorf("自检区块标题被改动:\n%s", block)
	}
	marks := 0
	for _, ln := range strings.Split(strings.TrimSpace(block), "\n") {
		if strings.HasPrefix(ln, "✓") || strings.HasPrefix(ln, "✗") {
			marks++
		}
	}
	if marks != 6 {
		t.Errorf("自检项数 %d，期望 6:\n%s", marks, block)
	}
	line := dailyMailLine(t, block)
	if strings.Contains(line, "MAIL_NOT_SENT") || strings.HasPrefix(line, "✗") {
		t.Errorf("发送前自检误报 M5 未发送: %q", line)
	}
	if !strings.Contains(line, "待发送") {
		t.Errorf("发送前自检应将日报邮件标为待发送，实际: %q", line)
	}

	// 严格口径（发送后复核）仍把无行判成未发送。
	for _, r := range BuildDailyChecks(ctx, st, date, 1) {
		if r.Name == "日报邮件" {
			if r.OK || r.Code != "MAIL_NOT_SENT" {
				t.Errorf("发送后口径应判 M5 未发送，实际 %+v", r)
			}
		}
	}
}

// TestBuildDailyBlockRealM5FailureStillReported 已有真实 mail:M5 fail 轨迹时，
// 发送前自检仍须报失败（不能因为「待发送」特例掩盖真实发送错误）。
func TestBuildDailyBlockRealM5FailureStillReported(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir() + "/selfcheck_fail.db")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer st.Close()
	const date = "20261218"

	if err := st.TraceRepo().Write(ctx, model.RunTrace{
		TradeDate: date, Subject: model.TraceMail(model.MailM5), Outcome: model.TraceFail,
		Detail: "SMTP 发送失败: dial tcp timeout", At: "2026-12-18T10:00:00Z",
	}); err != nil {
		t.Fatalf("写轨迹失败: %v", err)
	}

	line := dailyMailLine(t, BuildDailyBlock(ctx, st, date, 1))
	if !strings.HasPrefix(line, "✗") || !strings.Contains(line, "M5 发送失败：SMTP 发送失败: dial tcp timeout") || !strings.Contains(line, "[MAIL_NOT_SENT]") {
		t.Errorf("真实 mail:M5 fail 未如实报错: %q", line)
	}
}
