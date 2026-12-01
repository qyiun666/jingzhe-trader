package screener

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"jingzhe-trader/internal/model"
)

func fpct(v float64) *float64 { return &v }

// TestFinaBriefThreeStates 三态契约的产出侧：0 候选、全 unknown、有值混合各有独立文案，
// 且任何输入下都恒非空（空串会被 omitempty 吞掉键，等于把"算过"塌成"没算过"）。
func TestFinaBriefThreeStates(t *testing.T) {
	if got := FinaBrief(nil, nil, 0); got != "财务影子 0/候选 0 只（当日无候选，不观测）。" {
		t.Errorf("零候选文案异常: %q", got)
	}

	// 全 unknown：只点名、不虚报指标。
	allUnknown := FinaBrief([]string{"A", "B", "C"}, map[string]model.FinaRecord{}, 0)
	if allUnknown != "财务影子 0/3 有值（未知 3：A,B,C）。" {
		t.Errorf("全 unknown 文案异常: %q", allUnknown)
	}
	if !strings.Contains(allUnknown, "0/3") {
		t.Error("全 unknown 必须自证分母（0/N 也要写），否则与「没算过」同形")
	}

	// 有值混合：中位数只对已知值求；nil 指标显示「—」而不是 0。
	funds := map[string]model.FinaRecord{
		"A": {AnnDate: "20261029", EndDate: "20260930", ROE: fpct(10), GPM: nil, OrYoy: fpct(5)},
		"B": {AnnDate: "20261130", EndDate: "20260930", ROE: fpct(20), GPM: fpct(30), OrYoy: nil},
	}
	mixed := FinaBrief([]string{"A", "B", "C"}, funds, 1)
	want := "财务影子 2/3 有值（公告日 20261029..20261130；ROE中位 15.00%、毛利中位 30.00%、营收同比中位 5.00%；未知 1：C；取数失败 1）。"
	if mixed != want {
		t.Errorf("混合文案异常:\n实际=%q\n期望=%q", mixed, want)
	}

	// 记录在但指标全 nil：算「有值」（该票有可用公告），指标显示「—」，不得静默写 0。
	allNil := FinaBrief([]string{"A"}, map[string]model.FinaRecord{
		"A": {AnnDate: "20261029", EndDate: "20260930"},
	}, 0)
	if !strings.Contains(allNil, "1/1 有值") || !strings.Contains(allNil, "ROE中位 —") {
		t.Errorf("指标全 nil 时应显示「—」而非 0: %q", allNil)
	}
	if strings.Contains(allNil, "0.00%") {
		t.Errorf("unknown 指标被按 0 计入了中位数: %q", allNil)
	}
}

// TestFinaBriefDegradeLadder 摘要超长时逐级降级（不点名 → 只报总数），
// 每一级都必须仍然非空、仍能自证分母。名字超长是人为构造，用来证明降级不是死代码。
func TestFinaBriefDegradeLadder(t *testing.T) {
	long := strings.Repeat("X", 200)
	codes := []string{long + "A", long + "B", long + "C", long + "D", long + "E"}
	got := FinaBrief(codes, map[string]model.FinaRecord{}, 0)
	if got == "" {
		t.Fatal("降级链走到底不得返回空串")
	}
	if utf8.RuneCountInString(got) > finaBriefMax {
		t.Errorf("摘要 %d 字符，超过上限 %d", utf8.RuneCountInString(got), finaBriefMax)
	}
	if strings.Contains(got, long) {
		t.Errorf("超长时应降级到不点名: %q", got)
	}
	if !strings.Contains(got, fmt.Sprintf("未知 %d", len(codes))) {
		t.Errorf("降级后仍须报出未知只数: %q", got)
	}
}

// TestMedStr unknown 不参与中位数：空集给「—」，偶数个取中间两数均值。
func TestMedStr(t *testing.T) {
	cases := []struct {
		in   []float64
		want string
	}{
		{nil, "—"},
		{[]float64{7}, "7.00%"},
		{[]float64{10, 20}, "15.00%"},
		{[]float64{3, 1, 2}, "2.00%"},
	}
	for _, c := range cases {
		if got := medStr(c.in); got != c.want {
			t.Errorf("medStr(%v) = %q，期望 %q", c.in, got, c.want)
		}
	}
}
