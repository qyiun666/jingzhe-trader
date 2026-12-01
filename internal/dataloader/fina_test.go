package dataloader

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"jingzhe-trader/internal/model"
	"jingzhe-trader/internal/store"
	"jingzhe-trader/internal/tushare"
)

// finaStub 按 ts_code 回放 fina_indicator：这一族的接口必须逐票调用，回报也按票分。
type finaStub struct {
	byCode map[string][][]interface{}
	fail   map[string]bool // 该票回 40203（永久错误，不重试，测试不会因退避变慢）
	calls  int
}

func (s *finaStub) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			API    string                 `json:"api_name"`
			Params map[string]interface{} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("stub 解析请求失败: %v", err)
		}
		s.calls++
		code, _ := req.Params["ts_code"].(string)
		if s.fail[code] {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 40203, "msg": "没有接口访问权限", "data": nil,
			})
			return
		}
		items := s.byCode[code]
		if items == nil {
			items = [][]interface{}{}
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": 0, "msg": "ok",
			"data": map[string]interface{}{
				"fields": []string{"ts_code", "ann_date", "end_date", "roe", "grossprofit_margin", "or_yoy"},
				"items":  items,
			},
		})
	}
}

func newFinaDataloader(t *testing.T, stub *finaStub) *Dataloader {
	t.Helper()
	srv := httptest.NewServer(stub.handler(t))
	t.Cleanup(srv.Close)
	st, err := store.Open(t.TempDir() + "/fina.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return New(st, tushare.NewClient("tok", srv.URL, 2000))
}

func fp(v float64) *float64 { return &v }

// TestPickLatestFinaAsOf point-in-time 选择器的三条硬规则：
// 公告日晚于当日一律不可见（不能用报告期冒充可得时点）；ann_date 缺失/畸形弃行；
// 同公告日并列取报告期更新的一期。任何一条放松都会把未来信息灌进因子。
func TestPickLatestFinaAsOf(t *testing.T) {
	asOf := "20261201"
	rows := []model.FinaRecord{
		{AnnDate: "20261029", EndDate: "20260930", ROE: fp(10)},
		{AnnDate: "20261210", EndDate: "20260930", ROE: fp(99)}, // 未来公告：不可见
		{AnnDate: "20261029", EndDate: "20260630", ROE: fp(8)},  // 同日并列：报告期更旧
		{AnnDate: "2026101", EndDate: "20260331", ROE: fp(1)},   // 畸形公告日：弃行
		{AnnDate: "2026120", EndDate: "20260930", ROE: fp(77)},  // 7 位但字典序大于真日期：isYMD 必须拦住
		{AnnDate: "", EndDate: "20251231", ROE: fp(2)},          // 缺失公告日：弃行
	}
	rec, ok := pickLatestFinaAsOf(rows, asOf)
	if !ok {
		t.Fatal("应选中 20261029 那期")
	}
	if rec.AnnDate != "20261029" || rec.EndDate != "20260930" || rec.ROE == nil || *rec.ROE != 10 {
		t.Errorf("选中的期有误（未来行/旧期/脏公告日之一混入）: %+v", rec)
	}

	// 全不可见：未来行不算数。
	if _, ok := pickLatestFinaAsOf([]model.FinaRecord{{AnnDate: "20261202", EndDate: "20260930"}}, asOf); ok {
		t.Error("公告日晚于当日仍被选中：未来信息灌进了因子")
	}
	// 空集。
	if _, ok := pickLatestFinaAsOf(nil, asOf); ok {
		t.Error("空行集不应有选中结果")
	}
	// 同日并列：取报告期更新的一期，与被选中的顺序无关。
	tie := []model.FinaRecord{
		{AnnDate: "20261029", EndDate: "20260331", ROE: fp(3)},
		{AnnDate: "20261029", EndDate: "20260930", ROE: fp(9)},
	}
	rec, ok = pickLatestFinaAsOf(tie, asOf)
	if !ok || rec.EndDate != "20260930" || *rec.ROE != 9 {
		t.Errorf("同日并列未取较新报告期: %+v", rec)
	}
}

// TestLatestFinaPerCodeFailures 逐票失败只计 Failed、不打断；"没公告"与"取数挂了"
// 必须分开计数（前者不进 Failed），且返回的观测恒非 nil、firstErr 让调用方在摘要里挂缺口。
func TestLatestFinaPerCodeFailures(t *testing.T) {
	ctx := context.Background()
	stub := &finaStub{
		byCode: map[string][][]interface{}{
			"600000.SH": {
				{"600000.SH", "20261029", "20260930", 10.5, nil, 12.3},
				{"600000.SH", "20261210", "20260930", 99.0, 1.0, 1.0}, // 未来公告，不得进因子
			},
			"600002.SH": {}, // 无公告
			"600003.SH": {   // 公告日全缺失：与无公告同义
				{"600003.SH", nil, "20260630", 5.0, 5.0, 5.0},
			},
		},
		fail: map[string]bool{"600001.SH": true},
	}
	d := newFinaDataloader(t, stub)
	obs, err := d.LatestFina(ctx, []string{"600000.SH", "600001.SH", "600002.SH", "600003.SH"}, "20261201")
	if obs == nil {
		t.Fatal("观测结果不得为 nil（nil 会被载荷读成「没观测过」）")
	}
	if err == nil {
		t.Error("有取数失败时应返回 firstErr，供摘要标注缺口")
	}
	if stub.calls != 4 {
		t.Errorf("接口调用 %d 次，期望 4（逐票一次）", stub.calls)
	}
	if len(obs.ByCode) != 1 {
		t.Errorf("ByCode 应只含 600000.SH，实际 %+v", obs.ByCode)
	}
	rec, ok := obs.ByCode["600000.SH"]
	if !ok || rec.AnnDate != "20261029" || rec.GPM != nil {
		t.Errorf("PIT 记录异常（未来行混入或 null 被落成 0）: %+v", rec)
	}
	if obs.Failed != 1 {
		t.Errorf("Failed=%d，期望 1（只数接口失败；无公告不算失败）", obs.Failed)
	}

	// 零候选：恒非 nil、零调用、无错误。
	obs, err = d.LatestFina(ctx, nil, "20261201")
	if obs == nil || err != nil || len(obs.ByCode) != 0 || obs.Failed != 0 {
		t.Errorf("零候选应返回空观测: obs=%+v err=%v", obs, err)
	}
	if stub.calls != 4 {
		t.Errorf("零候选仍发起了调用（calls=%d）", stub.calls)
	}
}
