package screener

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"jingzhe-trader/internal/model"
)

func rfptr(v float64) *float64 { return &v }

// rankFixture 四只可评分（A/B/C/E）+ 一只缺指标（D）+ 一只无记录（F），
// 候选原序 A,B,C,D,E,F。百分位口径按预注册公式手算：
//
//	ROE 百分位  A=0   B=1/3 C=2/3 E=1
//	GPM 百分位  A=2/3 B=1/3 C=0   E=1
//	ORY 百分位  A=1/3 B=2/3 C=1   E=0
//	综合分      A=1/3 B=4/9 C=5/9 E=2/3 ⇒ 排名 E,C,B,A；TopK=4 与漏斗前 4（A,B,C,D）重合 3
func rankFixture() ([]string, map[string]model.FinaRecord) {
	codes := []string{"600000.SH", "600001.SH", "600002.SH", "600003.SH", "600004.SH", "600005.SH"}
	funds := map[string]model.FinaRecord{
		"600000.SH": {AnnDate: "20261029", EndDate: "20260930", ROE: rfptr(10), GPM: rfptr(30), OrYoy: rfptr(5)},
		"600001.SH": {AnnDate: "20261029", EndDate: "20260930", ROE: rfptr(20), GPM: rfptr(20), OrYoy: rfptr(10)},
		"600002.SH": {AnnDate: "20261029", EndDate: "20260930", ROE: rfptr(30), GPM: rfptr(10), OrYoy: rfptr(20)},
		"600003.SH": {AnnDate: "20261029", EndDate: "20260930", ROE: rfptr(99)}, // 缺 GPM/OrYoy ⇒ partial
		"600004.SH": {AnnDate: "20261029", EndDate: "20260930", ROE: rfptr(40), GPM: rfptr(40), OrYoy: rfptr(0)},
		// 600005.SH 无记录 ⇒ unknown
	}
	return codes, funds
}

func TestRankFundsPercentilesAndOrder(t *testing.T) {
	codes, funds := rankFixture()
	r := RankFunds(codes, funds, 0)

	if r.Total != 6 || r.Participants != 4 || r.Partial != 1 || r.Unknown != 1 || r.Failed != 0 {
		t.Fatalf("计数错误: %+v", r)
	}
	if r.K != 4 || len(r.Top) != 4 || len(r.Ranked) != 4 {
		t.Fatalf("TopK 错误（K=min(5,4)=4）: %+v", r)
	}
	wantCodes := []string{"600004.SH", "600002.SH", "600001.SH", "600000.SH"}
	wantComp := []float64{2.0 / 3.0, 5.0 / 9.0, 4.0 / 9.0, 1.0 / 3.0}
	for i := range wantCodes {
		if r.Ranked[i].Code != wantCodes[i] {
			t.Errorf("排名第 %d 位 = %s，期望 %s", i+1, r.Ranked[i].Code, wantCodes[i])
		}
		if d := math.Abs(r.Ranked[i].Composite - wantComp[i]); d > 1e-12 {
			t.Errorf("%s 综合分 = %.15f，期望 %.15f", r.Ranked[i].Code, r.Ranked[i].Composite, wantComp[i])
		}
	}
	// FunnelPos 记录候选原序位置（1-based）：E 在输入第 5 位。
	if r.Ranked[0].FunnelPos != 5 {
		t.Errorf("FunnelPos 错误: %+v", r.Ranked[0])
	}
	if r.Overlap != 3 {
		t.Errorf("与漏斗前 4 只重合应为 3（E 不在漏斗前 4），实际 %d", r.Overlap)
	}
}

func TestRankFundsTiebreakByCode(t *testing.T) {
	// 两只票三项完全相同 ⇒ 综合分并列 0.5；输入原序故意与代码序相反，验证同分按 ts_code 升序。
	codes := []string{"600001.SH", "600000.SH"}
	funds := map[string]model.FinaRecord{
		"600001.SH": {ROE: rfptr(10), GPM: rfptr(10), OrYoy: rfptr(10)},
		"600000.SH": {ROE: rfptr(10), GPM: rfptr(10), OrYoy: rfptr(10)},
	}
	r := RankFunds(codes, funds, 0)
	if r.Participants != 2 || r.K != 2 {
		t.Fatalf("计数错误: %+v", r)
	}
	if r.Ranked[0].Code != "600000.SH" || r.Ranked[1].Code != "600001.SH" {
		t.Errorf("同分未按 ts_code 升序: %+v", r.Ranked)
	}
	for _, it := range r.Ranked {
		if d := math.Abs(it.Composite - 0.5); d > 1e-12 {
			t.Errorf("全并列时百分位应为 0.5，实际 %.15f", it.Composite)
		}
	}
}

func TestRankFundsNeedsTwoParticipants(t *testing.T) {
	// 只有 1 只三项齐全 ⇒ 不排名（单只票的截面百分位没有信息量）。
	codes := []string{"600000.SH", "600001.SH"}
	funds := map[string]model.FinaRecord{
		"600000.SH": {ROE: rfptr(10), GPM: rfptr(10), OrYoy: rfptr(10)},
	}
	r := RankFunds(codes, funds, 0)
	if r.Participants != 1 || r.K != 0 || r.Ranked != nil || r.Top != nil || r.Overlap != 0 {
		t.Fatalf("不足 2 只不得出排名: %+v", r)
	}
	if b := r.Brief(); !strings.Contains(b, "可评分 1/2") || !strings.Contains(b, "不排名") {
		t.Errorf("摘要未自证参与不足: %q", b)
	}
}

func TestRankSnapshotFundsMatchesRankFunds(t *testing.T) {
	// 回收侧（载荷重算）与观测侧（map 入口）必须产出逐字段相同的排名：
	// 载荷里的 fund 与观测当日的记录是同一份数值，两条入口只允许在 failed 计数上有差别。
	codes, funds := rankFixture()
	obs := RankFunds(codes, funds, 7)

	cands := make([]model.CandidateSnapshot, 0, len(codes))
	for _, code := range codes {
		cs := model.CandidateSnapshot{TsCode: code}
		if rec, ok := funds[code]; ok {
			r := rec
			cs.Fund = &r
		}
		cands = append(cands, cs)
	}
	rec := RankSnapshotFunds(cands)
	if rec.Failed != 0 {
		t.Errorf("载荷重算侧没有 failed 计数，应恒 0: %+v", rec)
	}
	if rec.Total != obs.Total || rec.Participants != obs.Participants ||
		rec.Partial != obs.Partial || rec.Unknown != obs.Unknown || rec.K != obs.K || rec.Overlap != obs.Overlap {
		t.Fatalf("两侧计数/重合度不一致:\n观测=%+v\n重算=%+v", obs, rec)
	}
	for i := range obs.Ranked {
		if obs.Ranked[i] != rec.Ranked[i] {
			t.Errorf("第 %d 位排名不一致: 观测=%+v 重算=%+v", i, obs.Ranked[i], rec.Ranked[i])
		}
	}
}

func TestRankFundsDoesNotMutateInput(t *testing.T) {
	// 影子排名是只读的：候选顺序与 fund 记录在调用后必须逐字段不变。
	codes, funds := rankFixture()
	before := funds["600000.SH"]
	cands := make([]model.CandidateSnapshot, 0, len(codes))
	for i, code := range codes {
		cs := model.CandidateSnapshot{TsCode: code, Rank: i + 1}
		if rec, ok := funds[code]; ok {
			r := rec
			cs.Fund = &r
		}
		cands = append(cands, cs)
	}
	_ = RankFunds(codes, funds, 0)
	_ = RankSnapshotFunds(cands)

	after := funds["600000.SH"]
	if before.AnnDate != after.AnnDate || *before.ROE != *after.ROE || *before.GPM != *after.GPM || *before.OrYoy != *after.OrYoy {
		t.Error("RankFunds 修改了输入 map")
	}
	for i, code := range codes {
		if cands[i].TsCode != code || cands[i].Rank != i+1 {
			t.Errorf("RankSnapshotFunds 打乱了输入顺序: %+v", cands[i])
		}
	}
}

func TestFundRankBriefTexts(t *testing.T) {
	// ① 观测过但 0 可评分：非空、自证分母、不排名。
	zero := RankFunds([]string{"600000.SH", "600001.SH"}, map[string]model.FinaRecord{}, 2)
	b := zero.Brief()
	if b == "" || !strings.Contains(b, "可评分 0/2") || !strings.Contains(b, "取数失败 2") || !strings.Contains(b, "不排名") {
		t.Errorf("全 unknown 摘要不合契约: %q", b)
	}

	// ② 当日无候选：仍非空（调用方只在观测过时调用）。
	empty := RankFunds(nil, nil, 0)
	if b := empty.Brief(); b == "" || !strings.Contains(b, "可评分 0/0") {
		t.Errorf("空候选摘要不合契约: %q", b)
	}

	// ③ 正常排名：点名口径、全部参与票、重合度。
	codes, funds := rankFixture()
	full := RankFunds(codes, funds, 0).Brief()
	for _, want := range []string{
		"可评分 4/6", "缺指标 1、unknown 1、取数失败 0",
		"口径=ROE/GPM/OrYoy 日内百分位均值",
		"排名：600004.SH 0.67、600002.SH 0.56、600001.SH 0.44、600000.SH 0.33",
		"与漏斗前 4 重合 3 只",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("摘要缺少 %q: %q", want, full)
		}
	}
	if n := utf8.RuneCountInString(full); n > fundRankBriefMax {
		t.Errorf("摘要 %d 字符超过上限 %d", n, fundRankBriefMax)
	}
}

func TestFundRankBriefDegradesUnderCap(t *testing.T) {
	// 构造会超长的排名（30 只长代码、ROE 单调递增）逼出降级：
	// 全量带分数 > 只列代码 > 前 K 只；每一级都必须非空且 ≤600 字符。
	codes := make([]string, 0, 30)
	funds := map[string]model.FinaRecord{}
	for i := 0; i < 30; i++ {
		code := fmt.Sprintf("6%011d.SH-LONG-SUFFIX", i) // 20+ 字符，纯为压长度
		codes = append(codes, code)
		funds[code] = model.FinaRecord{ROE: rfptr(float64(i)), GPM: rfptr(1), OrYoy: rfptr(1)}
	}
	rank := RankFunds(codes, funds, 0)
	if rank.Participants != 30 {
		t.Fatalf("参与数 %d", rank.Participants)
	}
	b := rank.Brief()
	if b == "" || utf8.RuneCountInString(b) > fundRankBriefMax {
		t.Fatalf("降级失败：长度 %d / 上限 %d: %q", utf8.RuneCountInString(b), fundRankBriefMax, b)
	}
	if !strings.Contains(b, "排名前 5") || !strings.Contains(b, "等") {
		t.Errorf("应降到「前 K 只」级: %q", b)
	}
	if !strings.Contains(b, "与漏斗前 5 重合") {
		t.Errorf("重合度是核心对照项，任何一级都不得丢: %q", b)
	}
}
