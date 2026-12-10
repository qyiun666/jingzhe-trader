package tushare

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// stubServer 按 api_name 回放固定响应，并记录收到的请求（参数与 fields 都断言：
// 财务接口只传 period 会被服务端拒成 50101，静默空数据比报错更难发现）。
type stubServer struct {
	srv       *httptest.Server
	requests  []tushareRequest
	responses map[string]*tushareData
}

func newStubServer(t *testing.T, responses map[string]*tushareData) *stubServer {
	t.Helper()
	st := &stubServer{responses: responses}
	st.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req tushareRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解析请求失败: %v", err)
		}
		st.requests = append(st.requests, req)
		data, ok := responses[req.API]
		if !ok {
			data = &tushareData{Fields: []string{}, Items: [][]interface{}{}}
		}
		_ = json.NewEncoder(w).Encode(tushareResponse{Code: 0, Msg: "ok", Data: data})
	}))
	t.Cleanup(st.srv.Close)
	return st
}

func (s *stubServer) client() *Client {
	return NewClient("tok", s.srv.URL, 2000)
}

// TestFinaIndicatorRequestAndNullableDecode 钉住两件事：
//
//  1. 请求必须带 ts_code（只传 period 会被服务端拒成 50101）且只传 end_date=asOf，
//     不带 start_date；fields 里六个字段缺一不可（ann_date 是 PIT 判定的唯一依据）。
//  2. null 指标必须落 nil（unknown），显式 0 必须保持已知的 0 —— 这正是本接口
//     不走 DecodeItems 的唯一原因；字符串形态的数字也要解出来（服务端偶尔给串）。
func TestFinaIndicatorRequestAndNullableDecode(t *testing.T) {
	st := newStubServer(t, map[string]*tushareData{
		"fina_indicator": {
			Fields: []string{"ts_code", "ann_date", "end_date", "roe", "grossprofit_margin", "or_yoy"},
			Items: [][]interface{}{
				// 银行股实测形态：grossprofit_margin 为 null（不适用），不得变 0。
				{"600000.SH", "20261029", "20260930", 10.5, nil, "12.3"},
				// 显式 0 是已知值：roe=0 常见于亏损边缘，不能与 unknown 合并。
				{"600000.SH", "20260828", "20260630", 0.0, 0.0, nil},
			},
		},
	})
	rows, err := st.client().FinaIndicator(context.Background(), "600000.SH", "20261201")
	if err != nil {
		t.Fatalf("FinaIndicator: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("行数 %d，期望 2", len(rows))
	}
	r := rows[0]
	if r.AnnDate != "20261029" || r.EndDate != "20260930" {
		t.Errorf("日期解析异常: %+v", r)
	}
	if r.ROE == nil || *r.ROE != 10.5 {
		t.Errorf("roe = %v，期望 10.5", r.ROE)
	}
	if r.GPM != nil {
		t.Errorf("null 毛利被落成 %v，应为 nil（unknown 不得记 0）", *r.GPM)
	}
	if r.OrYoy == nil || *r.OrYoy != 12.3 {
		t.Errorf("字符串数字未解出: %v", r.OrYoy)
	}
	z := rows[1]
	if z.ROE == nil || *z.ROE != 0 {
		t.Errorf("显式 0 被吞成 nil（0 与 unknown 混淆）: %v", z.ROE)
	}
	if z.OrYoy != nil {
		t.Errorf("null 营收同比被落成 %v，应为 nil", *z.OrYoy)
	}

	req := st.requests[0]
	if req.API != "fina_indicator" {
		t.Errorf("api_name = %q", req.API)
	}
	if req.Params["ts_code"] != "600000.SH" || req.Params["end_date"] != "20261201" {
		t.Errorf("params = %v，期望 ts_code + end_date=asOf", req.Params)
	}
	if _, ok := req.Params["start_date"]; ok {
		t.Errorf("不应带 start_date（会缩小返回窗口把更早公告的最新期挡掉）: %v", req.Params)
	}
	if want := "ts_code,ann_date,end_date,roe,grossprofit_margin,or_yoy"; req.Fields != want {
		t.Errorf("fields = %q，期望 %q", req.Fields, want)
	}
}

// TestDecodeFinaItemsToleratesShapeDrift 列缺席 / 行短于 fields / 非数值一律 unknown，
// 不 panic 也不崩出零值：财务接口的列序与列集以响应为准，不能假设。
func TestDecodeFinaItemsToleratesShapeDrift(t *testing.T) {
	fields := []string{"ts_code", "ann_date"}
	rows := decodeFinaItems(fields, [][]interface{}{
		{"600000.SH", "20261029"},              // 没有任何指标列
		{"600001.SH"},                          // 行短于 fields
		{"600002.SH", "20261030", "oops", 1.0}, // 多余列 + 非数值
	})
	if len(rows) != 3 {
		t.Fatalf("行数 %d", len(rows))
	}
	for _, r := range rows {
		if r.ROE != nil || r.GPM != nil || r.OrYoy != nil {
			t.Errorf("缺列/非数值被落成已知值: %+v", r)
		}
	}
	if rows[1].AnnDate != "" {
		t.Errorf("缺失的公告日应为空串（PIT 选择器随后会弃行）: %+v", rows[1])
	}
	if rows[2].AnnDate != "20261030" {
		t.Errorf("公告日解析异常: %+v", rows[2])
	}
}
