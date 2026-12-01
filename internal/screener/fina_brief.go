package screener

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"jingzhe-trader/internal/model"
)

// finaBriefMax 摘要整段长度上限，按字符数计（不是字节数——中文 3 字节），与 limit_brief 同口径。
const finaBriefMax = 600

// finaBriefUnknownTop 摘要里最多点名的未知只数（与 limit_brief 列前 10 的展示纪律一致）。
const finaBriefUnknownTop = 5

// FinaBrief 财务因子影子摘要：只对当日个股候选做 PIT 观测留痕，不参与打分与任何决策。
//
// 三态契约（与 limit_brief 同款）：调用方只在"真的观测过"时调用本函数 ⇒ 结果恒非空，
// 0 有值也写「财务影子 0/N 有值」；键缺失只表示没观测（未接线/旧二进制/当日无个股候选）。
//
// 指标口径：roe/gpm/or_yoy 取公告日 <= 当日的最新一期原始百分数；中位数只对已知值求，
// unknown 不参与、更不按 0 计。failed 是接口失败只数，单独报出——把"取数挂了"读成
// "这些票都没公告"是两回事。未知代码按候选原序列出，与候选清单可对照。
func FinaBrief(codes []string, funds map[string]model.FinaRecord, failed int) string {
	n := len(codes)
	if n == 0 {
		return "财务影子 0/候选 0 只（当日无候选，不观测）。"
	}
	var (
		unknown         []string
		roes, gpms, ors []float64
		minAnn, maxAnn  string
	)
	for _, code := range codes {
		rec, ok := funds[code]
		if !ok {
			unknown = append(unknown, code)
			continue
		}
		if rec.ROE != nil {
			roes = append(roes, *rec.ROE)
		}
		if rec.GPM != nil {
			gpms = append(gpms, *rec.GPM)
		}
		if rec.OrYoy != nil {
			ors = append(ors, *rec.OrYoy)
		}
		if rec.AnnDate != "" {
			if minAnn == "" || rec.AnnDate < minAnn {
				minAnn = rec.AnnDate
			}
			if rec.AnnDate > maxAnn {
				maxAnn = rec.AnnDate
			}
		}
	}
	hit := n - len(unknown)

	// 逐级降级：全量 → 不点名未知代码 → 只报总数。每一级都保证非空。
	build := func(withNames bool) string {
		var segs []string
		if hit > 0 {
			segs = append(segs, fmt.Sprintf("公告日 %s..%s；ROE中位 %s、毛利中位 %s、营收同比中位 %s",
				minAnn, maxAnn, medStr(roes), medStr(gpms), medStr(ors)))
		}
		if len(unknown) > 0 {
			u := fmt.Sprintf("未知 %d", len(unknown))
			if withNames {
				names := unknown
				suffix := ""
				if len(names) > finaBriefUnknownTop {
					names = names[:finaBriefUnknownTop]
					suffix = " 等"
				}
				u += "：" + strings.Join(names, ",") + suffix
			}
			segs = append(segs, u)
		}
		if failed > 0 {
			segs = append(segs, fmt.Sprintf("取数失败 %d", failed))
		}
		s := fmt.Sprintf("财务影子 %d/%d 有值", hit, n)
		if len(segs) > 0 {
			s += "（" + strings.Join(segs, "；") + "）"
		}
		return s + "。"
	}
	if s := build(true); utf8.RuneCountInString(s) <= finaBriefMax {
		return s
	}
	if s := build(false); utf8.RuneCountInString(s) <= finaBriefMax {
		return s
	}
	return fmt.Sprintf("财务影子 %d/%d 有值（未知 %d，含取数失败 %d；明细见 candidates 的 fund 字段）。",
		hit, n, len(unknown), failed)
}

// medStr 中位数（百分数两位小数）；空集返回「—」——unknown 不参与，更不按 0 计。
func medStr(vs []float64) string {
	if len(vs) == 0 {
		return "—"
	}
	s := append([]float64(nil), vs...)
	sort.Float64s(s)
	var m float64
	if len(s)%2 == 1 {
		m = s[len(s)/2]
	} else {
		m = (s[len(s)/2-1] + s[len(s)/2]) / 2
	}
	return fmt.Sprintf("%.2f%%", m)
}
