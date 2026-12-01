package tushare

import (
	"context"
	"strconv"

	"jingzhe-trader/internal/model"
)

// FinaIndicator 拉取单只股票截至 asOf 的财务指标历史（按公告日倒序，单次最多 100 行）。
//
// 接口口径（2026-12-01 只读探针实测，5000 积分档内，未新增付费权限）：
//   - 本接口**必须带 ts_code**：只传 period 会被拒（code=50101「必填参数, ts_code」），
//     所以财务影子按候选逐只调用，不能像 daily 那样一次拉全市场；
//   - start_date/end_date 过滤的是**报告期 end_date**，不是公告日 —— 实测
//     000001.SZ end_date=20261201 返回满 100 行（单次上限）且按公告日倒序，
//     因此只传 end_date=asOf 就能排除"报告期晚于当日"的行，最新一期必在返回窗口内；
//   - **公告日的 point-in-time 过滤必须由调用方做**（按 ann_date <= asOf 再选一次），
//     不能依赖服务端窗口，否则"报告期早但当天之后才公告"的行会提前可见。
//
// 缺失值：Tushare 对不适用的指标返回 null（实测银行股 grossprofit_margin=null），
// 与"值为 0"必须可分，因此本接口不走 DecodeItems 的零值落位（见 decodeFinaItems）。
func (c *Client) FinaIndicator(ctx context.Context, tsCode, asOf string) ([]model.FinaRecord, error) {
	fields, items, err := c.Call(ctx, "fina_indicator",
		map[string]interface{}{"ts_code": tsCode, "end_date": asOf},
		"ts_code", "ann_date", "end_date", "roe", "grossprofit_margin", "or_yoy")
	if err != nil {
		return nil, err
	}
	return decodeFinaItems(fields, items), nil
}

// decodeFinaItems 把 fina_indicator 的 fields/items 解成 model.FinaRecord。
//
// 与通用 DecodeItems 的唯一差别：可空指标落 *float64（nil=unknown，显式 0 仍是已知的 0）。
// 刻意不扩展通用解码器：指针三态只属于财务字段，外溢到其他 DTO 会把"可空"变成默认语义。
// 字段按响应里的 fields 名定位（不假设列序），缺列按 nil/空串处理。
func decodeFinaItems(fields []string, items [][]interface{}) []model.FinaRecord {
	idx := make(map[string]int, len(fields))
	for i, f := range fields {
		idx[f] = i
	}
	out := make([]model.FinaRecord, 0, len(items))
	for _, row := range items {
		out = append(out, model.FinaRecord{
			AnnDate: strCell(row, idx, "ann_date"),
			EndDate: strCell(row, idx, "end_date"),
			ROE:     optFloatCell(row, idx, "roe"),
			GPM:     optFloatCell(row, idx, "grossprofit_margin"),
			OrYoy:   optFloatCell(row, idx, "or_yoy"),
		})
	}
	return out
}

// strCell 取字符串单元；缺列/nil 返回空串（该行随后会因公告日不可用被 PIT 选择器丢弃）。
func strCell(row []interface{}, idx map[string]int, name string) string {
	i, ok := idx[name]
	if !ok || i >= len(row) || row[i] == nil {
		return ""
	}
	switch v := row[i].(type) {
	case string:
		return v
	case float64: // 服务端偶尔把日期给成数值
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return ""
	}
}

// optFloatCell 取可空浮点单元：nil / 空串 / 非数值 ⇒ nil（unknown）；数值原样（含 0）。
func optFloatCell(row []interface{}, idx map[string]int, name string) *float64 {
	i, ok := idx[name]
	if !ok || i >= len(row) || row[i] == nil {
		return nil
	}
	var f float64
	switch v := row[i].(type) {
	case float64:
		f = v
	case string:
		parsed, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return nil // 空串或非数值一律 unknown，不拿 0 顶替
		}
		f = parsed
	default:
		return nil
	}
	return &f
}
