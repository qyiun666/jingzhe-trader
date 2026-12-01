package dataloader

import (
	"context"
	"time"

	"go.uber.org/zap"
	"jingzhe-trader/internal/model"
	"jingzhe-trader/internal/observability"
)

// finaFetchBudget 一次财务影子观测的总时间预算。
//
// 19~20 只候选逐只调用（fina_indicator 必须带 ts_code），正常耗时 6~20s；预算只兜
// "接口抽风 + 客户端指数退避"把整条晚链拖长的情况。超时后剩余候选一律 unknown 并计入
// Failed —— 观测有缺口是数据面事实，不能悄悄变短。
const finaFetchBudget = 90 * time.Second

// FinaObservation 一次财务因子影子观测的结果（纯观测，不落库、不进决策）。
//
// ByCode 只含 PIT 可用的票；没键 = unknown（无公告/取数失败），调用侧不得补零值记录。
type FinaObservation struct {
	ByCode map[string]model.FinaRecord // 键是 ts_code（带交易所后缀）
	Failed int                         // 接口失败只数，与"没有公告"分开计数
}

// LatestFina 逐票取 asOf 当日可见的最新一期财务指标（point-in-time）。
//
// 规则（组长 2026-11-18 硬约束）：每只票只在"公告日 ann_date <= asOf"的行里选最新一期
// （同公告日再比报告期 end_date）；ann_date 缺失/畸形/晚于当日的行一律不可用，
// 宁可记 unknown，也不拿报告期冒充可得时点。
//
// 失败纪律：单只取数失败只记 WARN + Failed++，不打断观测；返回 firstErr 让调用方
// 在载荷摘要里标出"取数有缺口"。返回的 *FinaObservation 恒非 nil（含 0 只候选）。
func (d *Dataloader) LatestFina(ctx context.Context, codes []string, asOf string) (*FinaObservation, error) {
	obs := &FinaObservation{ByCode: make(map[string]model.FinaRecord, len(codes))}
	if len(codes) == 0 {
		return obs, nil
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, finaFetchBudget)
	defer cancel()

	var firstErr error
	noDisclosure := 0
	for _, code := range codes {
		rows, err := d.tushare.FinaIndicator(ctx, code, asOf)
		if err != nil {
			obs.Failed++
			if firstErr == nil {
				firstErr = err
			}
			observability.S().Warnw("财务影子取数失败，该票按 unknown（纯观测，不断链）",
				"date", asOf, "code", code, "err", err.Error())
			continue
		}
		rec, ok := pickLatestFinaAsOf(rows, asOf)
		if !ok {
			noDisclosure++
			continue
		}
		obs.ByCode[code] = rec
	}
	observability.L().Info("财务影子观测完成",
		zap.String("date", asOf), zap.Int("codes", len(codes)),
		zap.Int("hit", len(obs.ByCode)), zap.Int("no_disclosure", noDisclosure),
		zap.Int("failed", obs.Failed), zap.Duration("elapsed", time.Since(start)))
	return obs, firstErr
}

// pickLatestFinaAsOf 在返回行里选"公告日 <= asOf 的最新一期"。
//
// 公告日必须是 8 位数字（YYYYMMDD）才可用于 PIT 判定：这不是格式洁癖 ——
// 拿一个缺失或畸形的公告日做字符串比较，会静默地把"不可证可得"的行当成可见。
// 同公告日的并列（少数公司同日发多期）按报告期取更新的一期。
func pickLatestFinaAsOf(rows []model.FinaRecord, asOf string) (model.FinaRecord, bool) {
	var best model.FinaRecord
	found := false
	for _, r := range rows {
		if !isYMD(r.AnnDate) || r.AnnDate > asOf {
			continue
		}
		if !found || r.AnnDate > best.AnnDate || (r.AnnDate == best.AnnDate && r.EndDate > best.EndDate) {
			best, found = r, true
		}
	}
	return best, found
}

// isYMD 8 位纯数字日期。
func isYMD(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
