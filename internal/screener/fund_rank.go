package screener

// 财务影子打分排名：纯观测产物，不参与候选、评分与任何决策（阶段3 影子打分）。
//
// 公式 ex-ante 预注册（组长 20261215 派工②），观察期内三处都不许调：
//   - 参与资格：PIT 记录里 ROE/GPM/OrYoy 三项全部非 nil（complete-case）。有记录但缺
//     任一指标的不参与、不按可得项拼凑、不填充——不同指标组合算出的百分位不可比，
//     填 0 更会把「没披露」压成已知值。无记录 = unknown；取数失败单独计数（来自观测侧，
//     不影响排名本身）。
//   - 单指标百分位（参与集合 P 只内）：(严格小于只数 + 0.5×并列只数) / (P−1)。
//     并列共享中点值；P<2 时整个排名不给出（单只票的截面百分位没有信息量）。
//   - 综合分：三项百分位等权平均 ∈ [0,1]，不设权重（等权本身也是预注册内容）。
//     排序按综合分降序、同分按 ts_code 升序——确定性且与输入顺序无关。
//
// 影子 TopK 的 K 是代码常量不是配置键：它同时定义「与漏斗前 K 只的重合度」与
// T+1/T+5 回收的对比集合，「漏斗前 K」取候选原序前 K 只（载荷序，不另读 rank 字段）。
// 回收侧用 RankSnapshotFunds 从当日载荷的 fund 字段重算排名：同一公式、同一份数值，
// 观察日与回收日不会出现第二套口径。

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"jingzhe-trader/internal/model"
)

// FundRankTopK 影子 TopK 的 K（对比集合大小；不是持仓数、不是配置键）。
const FundRankTopK = 5

// fundRankBriefMax 摘要整段长度上限，按字符数计（不是字节数——中文 3 字节），
// 与 fina_brief/limit_brief 同口径。
const fundRankBriefMax = 600

// FundRankItem 影子排名里的一只票。
type FundRankItem struct {
	Code      string
	Composite float64 // 三项日内百分位的等权平均，[0,1]
	FunnelPos int     // 在候选原序里的位置（1-based），供与漏斗排名对照
}

// FundRank 一次影子排名的完整结果（观测侧出摘要、回收侧重算，共用这一形状）。
type FundRank struct {
	Total        int            // 候选总数
	Participants int            // 可评分只数（三项齐全）
	Partial      int            // 有记录但缺指标
	Unknown      int            // 无记录
	Failed       int            // 取数失败只数（观测侧独有；回收侧载荷里没有该计数，恒 0）
	K            int            // 生效 TopK = min(FundRankTopK, Participants)；Participants<2 时为 0
	Ranked       []FundRankItem // 全部可评分票的影子排名（Participants<2 时为 nil）
	Top          []FundRankItem // Ranked 的前 K 只
	Overlap      int            // Top 与漏斗前 K 只的重合只数
}

// fundRankRow 排名唯一算式的输入行：与来源形状解耦（观测侧 map / 载荷侧 *FinaRecord）。
type fundRankRow struct {
	code string
	rec  *model.FinaRecord
}

// RankFunds 观测侧入口：codes 为候选原序（漏斗序），funds 键缺失 = 该票 unknown。
func RankFunds(codes []string, funds map[string]model.FinaRecord, failed int) FundRank {
	rows := make([]fundRankRow, 0, len(codes))
	for _, code := range codes {
		var rec *model.FinaRecord
		if r, ok := funds[code]; ok {
			rr := r // 取副本的地址：调用方 map 与排名结果生命周期解耦
			rec = &rr
		}
		rows = append(rows, fundRankRow{code: code, rec: rec})
	}
	return rankRows(rows, failed)
}

// RankSnapshotFunds 回收侧入口：用当日载荷里的 candidate.Fund 重算同一公式。
//
// 载荷不记录 failed 计数（它只影响摘要文案，不影响排名），故这里恒传 0。
func RankSnapshotFunds(cands []model.CandidateSnapshot) FundRank {
	rows := make([]fundRankRow, 0, len(cands))
	for _, c := range cands {
		rows = append(rows, fundRankRow{code: c.TsCode, rec: c.Fund})
	}
	return rankRows(rows, 0)
}

// rankRows 排名唯一算式（见文件头预注册口径）。不修改入参。
func rankRows(rows []fundRankRow, failed int) FundRank {
	res := FundRank{Total: len(rows), Failed: failed}
	type part struct {
		pos  int
		code string
		roe  float64
		gpm  float64
		ory  float64
	}
	var ps []part
	for i, r := range rows {
		switch {
		case r.rec == nil:
			res.Unknown++
		case r.rec.ROE == nil || r.rec.GPM == nil || r.rec.OrYoy == nil:
			res.Partial++
		default:
			ps = append(ps, part{pos: i + 1, code: r.code, roe: *r.rec.ROE, gpm: *r.rec.GPM, ory: *r.rec.OrYoy})
		}
	}
	res.Participants = len(ps)
	if len(ps) < 2 {
		return res
	}
	roes := make([]float64, len(ps))
	gpms := make([]float64, len(ps))
	ors := make([]float64, len(ps))
	for i, p := range ps {
		roes[i], gpms[i], ors[i] = p.roe, p.gpm, p.ory
	}
	items := make([]FundRankItem, len(ps))
	for i, p := range ps {
		items[i] = FundRankItem{
			Code:      p.code,
			Composite: (pctRank(roes, i) + pctRank(gpms, i) + pctRank(ors, i)) / 3,
			FunnelPos: p.pos,
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Composite != items[j].Composite {
			return items[i].Composite > items[j].Composite
		}
		return items[i].Code < items[j].Code
	})
	res.Ranked = items
	res.K = FundRankTopK
	if res.K > res.Participants {
		res.K = res.Participants
	}
	res.Top = items[:res.K]
	// 漏斗前 K 只：候选原序（不要求可评分——漏斗排名与财务面本来就是两回事）。
	funnel := make(map[string]bool, res.K)
	for i := 0; i < res.K && i < len(rows); i++ {
		funnel[rows[i].code] = true
	}
	for _, it := range res.Top {
		if funnel[it.Code] {
			res.Overlap++
		}
	}
	return res
}

// pctRank 单指标在参与集合内的百分位：严格小于 + 0.5×并列，除以 P−1。
// P<2 时返回 0.5（调用方在 P<2 时不出排名，这里只防除零）。
func pctRank(vs []float64, i int) float64 {
	n := len(vs)
	if n < 2 {
		return 0.5
	}
	var lt, eq float64
	for j, v := range vs {
		if j == i {
			continue
		}
		switch {
		case v < vs[i]:
			lt++
		case v == vs[i]:
			eq++
		}
	}
	return (lt + 0.5*eq) / float64(n-1)
}

// Brief 影子排名摘要（screen:topn 载荷的 fund_rank_brief 字段）。
//
// 三态契约与 fina_brief 同款：调用方只在"真的观测过"时调用 ⇒ 结果恒非空，
// 0 名可评分也写「可评分 0/N」；键缺失只表示没观测（未接线/旧二进制）。
//
// 逐级降级：全量（全部排名带分数）→ 只列代码 → 只列前 K 只 → 只报总数与重合度。
// 每一级都保证非空；600 字符按 rune 计（中文 3 字节）。
func (r FundRank) Brief() string {
	head := fmt.Sprintf("财务影子排名 可评分 %d/%d（缺指标 %d、unknown %d、取数失败 %d）",
		r.Participants, r.Total, r.Partial, r.Unknown, r.Failed)
	if r.Participants < 2 {
		return head + "｜可评分不足 2 只，不排名。"
	}
	tail := fmt.Sprintf("｜与漏斗前 %d 重合 %d 只。", r.K, r.Overlap)
	build := func(names, scores bool) string {
		segs := []string{"口径=ROE/GPM/OrYoy 日内百分位均值"}
		var list []string
		if names {
			for _, it := range r.Ranked {
				if scores {
					list = append(list, fmt.Sprintf("%s %.2f", it.Code, it.Composite))
				} else {
					list = append(list, it.Code)
				}
			}
			segs = append(segs, "排名："+strings.Join(list, "、"))
		} else {
			list = make([]string, 0, r.K)
			for _, it := range r.Top {
				list = append(list, it.Code)
			}
			s := fmt.Sprintf("排名前 %d：%s", r.K, strings.Join(list, "、"))
			if r.Participants > r.K {
				s += " 等"
			}
			segs = append(segs, s)
		}
		return head + "｜" + strings.Join(segs, "｜") + tail
	}
	for _, lv := range [][2]bool{{true, true}, {true, false}, {false, false}} {
		if s := build(lv[0], lv[1]); utf8.RuneCountInString(s) <= fundRankBriefMax {
			return s
		}
	}
	return head + "｜明细见 candidates 的 fund 字段" + tail
}
