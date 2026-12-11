package server

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

//go:embed static
var staticFS embed.FS

// registerMockAPI 注册控制台的页面与控制 API。控制 API 只在本机使用，不做鉴权。
func (s *Server) registerMockAPI() {
	mux := s.mux
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/mock/", http.StatusFound)
	})
	mux.HandleFunc("GET /mock", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/mock/", http.StatusFound)
	})
	mux.HandleFunc("GET /mock/{$}", s.serveStatic("console.html"))
	mux.HandleFunc("GET /mock/static/{name}", func(w http.ResponseWriter, r *http.Request) {
		s.serveStatic(r.PathValue("name"))(w, r)
	})
	mux.HandleFunc("GET /mock/cashier.html", s.serveStatic("cashier.html"))

	// H5 支付链接与 Native 二维码链接去掉协议头后，指向的也是模拟收银台。
	mux.HandleFunc("GET /cgi-bin/mmpayweb-bin/checkmweb", s.serveStatic("cashier.html"))
	mux.HandleFunc("GET /wxpay/bizpayurl", s.serveStatic("cashier.html"))

	mux.HandleFunc("GET /mock/api/overview", s.apiOverview)
	mux.HandleFunc("GET /mock/api/settings", s.apiGetSettings)
	mux.HandleFunc("PATCH /mock/api/settings", s.apiUpdateSettings)
	mux.HandleFunc("PUT /mock/api/settings", s.apiUpdateSettings)
	mux.HandleFunc("GET /mock/api/platform", s.apiPlatform)
	mux.HandleFunc("POST /mock/api/reset", s.apiReset)

	mux.HandleFunc("GET /mock/api/merchants", s.apiListMerchants)
	mux.HandleFunc("POST /mock/api/merchants", s.apiUpsertMerchant)
	mux.HandleFunc("POST /mock/api/merchants/generate", s.apiGenerateMerchant)
	mux.HandleFunc("GET /mock/api/merchants/{mchid}", s.apiGetMerchant)
	mux.HandleFunc("GET /mock/api/merchants/{mchid}/secret", s.apiMerchantSecret)
	mux.HandleFunc("PUT /mock/api/merchants/{mchid}", s.apiUpdateMerchant)
	mux.HandleFunc("DELETE /mock/api/merchants/{mchid}", s.apiDeleteMerchant)

	mux.HandleFunc("GET /mock/api/orders", s.apiListOrders)
	mux.HandleFunc("GET /mock/api/orders/{mchid}/{out_trade_no}", s.apiGetOrder)
	mux.HandleFunc("POST /mock/api/orders/{mchid}/{out_trade_no}/pay", s.apiPay)
	mux.HandleFunc("POST /mock/api/orders/{mchid}/{out_trade_no}/pay-error", s.apiPayError)

	mux.HandleFunc("GET /mock/api/refunds", s.apiListRefunds)
	mux.HandleFunc("GET /mock/api/refunds/{mchid}/{out_refund_no}", s.apiGetRefund)
	mux.HandleFunc("POST /mock/api/refunds/{mchid}/{out_refund_no}/succeed", s.apiRefundSucceed)
	mux.HandleFunc("POST /mock/api/refunds/{mchid}/{out_refund_no}/close", s.apiRefundClose)

	mux.HandleFunc("GET /mock/api/events", s.apiListEvents)
	mux.HandleFunc("GET /mock/api/events/{id}", s.apiGetEvent)
	mux.HandleFunc("POST /mock/api/events/{id}/resend", s.apiResendEvent)

	mux.HandleFunc("GET /mock/api/logs", s.apiLogs)

	mux.HandleFunc("GET /mock/api/faults", s.apiListFaults)
	mux.HandleFunc("POST /mock/api/faults", s.apiAddFault)
	mux.HandleFunc("DELETE /mock/api/faults/{id}", s.apiDeleteFault)

	mux.HandleFunc("GET /mock/api/cashier", s.apiCashier)
	mux.HandleFunc("POST /mock/api/cashier/pay", s.apiCashierPay)
}

// serveStatic 返回嵌入的静态文件。
func (s *Server) serveStatic(name string) http.HandlerFunc {
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }
	}
	data, err := staticFS.ReadFile("static/" + name)
	if err != nil {
		return func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }
	}
	contentType := "text/html; charset=utf-8"
	switch {
	case strings.HasSuffix(name, ".js"):
		contentType = "text/javascript; charset=utf-8"
	case strings.HasSuffix(name, ".css"):
		contentType = "text/css; charset=utf-8"
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(data)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", jsonContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, e *sim.Error) {
	writeJSON(w, e.Status, e)
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, *sim.Error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		return nil, sim.ErrParam("请求体读取失败")
	}
	return body, nil
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) *sim.Error {
	body, e := readBody(w, r)
	if e != nil {
		return e
	}
	if err := json.Unmarshal(body, v); err != nil {
		return sim.ErrParam("请求体不是合法的 JSON")
	}
	return nil
}

func queryInt(r *http.Request, key string, def, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get(key))
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// ---------- 总览与设置 ----------

type overview struct {
	Version    string           `json:"version"`
	StartedAt  time.Time        `json:"started_at"`
	BaseURL    string           `json:"base_url"`
	ConsoleURL string           `json:"console_url"`
	Settings   sim.Settings     `json:"settings"`
	Platform   sim.PlatformInfo `json:"platform"`
	Stats      sim.Stats        `json:"stats"`
}

func (s *Server) apiOverview(w http.ResponseWriter, r *http.Request) {
	st := s.store.Settings()
	writeJSON(w, 200, overview{
		Version:    s.version,
		StartedAt:  s.startedAt,
		BaseURL:    s.baseURL(r),
		ConsoleURL: s.baseURL(r) + "/mock/",
		Settings:   st,
		Platform:   s.store.Platform().Info(st.PlatformMode),
		Stats:      s.store.Stats(),
	})
}

func (s *Server) apiGetSettings(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"settings": s.store.Settings()})
}

func (s *Server) apiUpdateSettings(w http.ResponseWriter, r *http.Request) {
	body, e := readBody(w, r)
	if e != nil {
		writeAPIError(w, e)
		return
	}
	st, err := s.store.ApplySettings(body)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"settings": st})
}

func (s *Server) apiPlatform(w http.ResponseWriter, _ *http.Request) {
	st := s.store.Settings()
	writeJSON(w, 200, s.store.Platform().Info(st.PlatformMode))
}

func (s *Server) apiReset(w http.ResponseWriter, r *http.Request) {
	s.store.Reset()
	w.WriteHeader(http.StatusNoContent)
}

// ---------- 商户 ----------

type merchantRequest struct {
	MchID           string          `json:"mchid"`
	Label           string          `json:"label"`
	SerialNo        string          `json:"serial_no"`
	APIv3Key        string          `json:"apiv3_key"`
	AppIDs          json.RawMessage `json:"appids"`
	PublicKey       string          `json:"public_key"`
	Certificate     string          `json:"certificate"`
	RefundNotifyURL string          `json:"refund_notify_url"` // 相当于商户平台「退款配置」里的回调地址
}

func (s *Server) apiListMerchants(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"merchants": s.store.ListMerchants()})
}

// apiUpsertMerchant 登记一个已有商户：填入商户号与商户 API 证书（或公钥）、APIv3 密钥后即严格验签。
func (s *Server) apiUpsertMerchant(w http.ResponseWriter, r *http.Request) {
	var req merchantRequest
	if e := decodeBody(w, r, &req); e != nil {
		writeAPIError(w, e)
		return
	}
	appids, e := sim.ParseAppIDs(req.AppIDs)
	if e != nil {
		writeAPIError(w, e)
		return
	}
	publicKey := strings.TrimSpace(req.PublicKey + req.Certificate)
	m, err := s.store.UpsertMerchant(sim.MerchantParams{
		MchID:           req.MchID,
		Label:           req.Label,
		SerialNo:        req.SerialNo,
		APIv3Key:        req.APIv3Key,
		AppIDs:          appids,
		PublicKey:       publicKey,
		RefundNotifyURL: strings.TrimSpace(req.RefundNotifyURL),
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

// apiGenerateMerchant 生成一套完整的测试商户，返回值里带有私钥，仅此一次完整返回。
func (s *Server) apiGenerateMerchant(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MchID    string `json:"mchid"`
		APIv3Key string `json:"apiv3_key"`
		AppID    string `json:"appid"`
		Label    string `json:"label"`
	}
	if r.ContentLength != 0 {
		if e := decodeBody(w, r, &req); e != nil {
			writeAPIError(w, e)
			return
		}
	}
	m, err := s.store.GenerateMerchant(sim.GenerateMerchantParams{
		MchID:    req.MchID,
		APIv3Key: req.APIv3Key,
		AppID:    req.AppID,
		Label:    req.Label,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

func (s *Server) apiGetMerchant(w http.ResponseWriter, r *http.Request) {
	m, err := s.store.GetMerchant(r.PathValue("mchid"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 200, m)
}

func (s *Server) apiMerchantSecret(w http.ResponseWriter, r *http.Request) {
	m, err := s.store.MerchantSecret(r.PathValue("mchid"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 200, m)
}

func (s *Server) apiUpdateMerchant(w http.ResponseWriter, r *http.Request) {
	body, e := readBody(w, r)
	if e != nil {
		writeAPIError(w, e)
		return
	}
	m, err := s.store.UpdateMerchant(r.PathValue("mchid"), body)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 200, m)
}

func (s *Server) apiDeleteMerchant(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteMerchant(r.PathValue("mchid")); err != nil {
		writeAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- 订单 ----------

// orderView 是控制台使用的订单视图：内部状态、微信接口视角的交易对象与常用链接。
type orderView struct {
	Order         sim.Order       `json:"order"`
	Transaction   sim.Transaction `json:"transaction"`
	PayURL        string          `json:"pay_url"`
	CashierURL    string          `json:"cashier_url,omitempty"`
	CallbackState string          `json:"callback_state,omitempty"` // 订单相关通知中最需要关注的投递状态
	Refunded      int64           `json:"refunded"`                 // 已退款金额（分）
	Refundable    int64           `json:"refundable"`               // 剩余可退金额（分）
}

func (s *Server) newOrderView(o *sim.Order, r *http.Request) orderView {
	v := orderView{Order: *o, Transaction: o.Transaction()}
	refunded, held := s.store.RefundSummary(o.MchID, o.OutTradeNo)
	v.Refunded, v.Refundable = refunded, o.AmountTotal-refunded-held
	v.CallbackState = s.store.OrderCallbackState(o.MchID, o.OutTradeNo)
	switch o.Scene {
	case sim.SceneNative:
		v.PayURL = o.CodeURL
		v.CashierURL = s.baseURL(r) + "/wxpay/bizpayurl?pr=" + o.NativeCode
	case sim.SceneH5:
		v.PayURL = o.H5URL
		v.CashierURL = o.H5URL
	}
	return v
}

func (s *Server) apiListOrders(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	orders, total := s.store.ListOrders(sim.OrderFilter{
		MchID:   q.Get("mchid"),
		State:   q.Get("state"),
		Keyword: q.Get("q"),
		Limit:   queryInt(r, "limit", 100, 500),
		Offset:  queryOffset(r, "offset"),
	})
	views := make([]orderView, 0, len(orders))
	for _, o := range orders {
		views = append(views, s.newOrderView(o, r))
	}
	writeJSON(w, 200, map[string]any{"orders": views, "total": total})
}

func queryOffset(r *http.Request, key string) int {
	n, err := strconv.Atoi(r.URL.Query().Get(key))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

type orderDetail struct {
	orderView
	Refunds []refundDetail `json:"refunds"`
	Events  []*sim.Event   `json:"events"`
}

// refundDetail 同时给出内部退款单与微信接口视角的退款单。
type refundDetail struct {
	Refund sim.Refund `json:"refund"`
	Wechat refundView `json:"wechat"`
}

func (s *Server) apiGetOrder(w http.ResponseWriter, r *http.Request) {
	mchid, outTradeNo := r.PathValue("mchid"), r.PathValue("out_trade_no")
	o, err := s.store.GetOrder(mchid, outTradeNo, false, time.Now())
	if err != nil {
		writeAPIError(w, err)
		return
	}
	refunds := s.store.ListRefunds(mchid, outTradeNo)
	detail := orderDetail{
		orderView: s.newOrderView(o, r),
		Refunds:   make([]refundDetail, 0, len(refunds)),
		Events:    s.store.ListEvents(sim.EventFilter{MchID: mchid, OutTradeNo: outTradeNo}),
	}
	for _, rf := range refunds {
		detail.Refunds = append(detail.Refunds, refundDetail{Refund: *rf, Wechat: newRefundView(rf)})
	}
	writeJSON(w, 200, detail)
}

// apiPay 模拟用户支付成功。
func (s *Server) apiPay(w http.ResponseWriter, r *http.Request) {
	o, err := s.store.SimulatePay(r.PathValue("mchid"), r.PathValue("out_trade_no"), time.Now())
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 200, s.newOrderView(o, r))
}

// apiPayError 模拟用户支付失败（取消支付、余额不足、收款功能受限等），请求体里可以用
// {"reason": "..."} 说明失败原因。真实的微信支付不会为此通知商户：订单保持未支付，也没有回调。
func (s *Server) apiPayError(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 {
		if e := decodeBody(w, r, &req); e != nil {
			writeAPIError(w, e)
			return
		}
	}
	o, err := s.store.RecordPayFailure(r.PathValue("mchid"), r.PathValue("out_trade_no"), req.Reason, time.Now())
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 200, s.newOrderView(o, r))
}

// ---------- 退款单 ----------

func (s *Server) apiListRefunds(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	list := s.store.ListRefunds(q.Get("mchid"), q.Get("out_trade_no"))
	out := make([]refundDetail, 0, len(list))
	for i := len(list) - 1; i >= 0; i-- {
		out = append(out, refundDetail{Refund: *list[i], Wechat: newRefundView(list[i])})
	}
	writeJSON(w, 200, map[string]any{"refunds": out})
}

func (s *Server) apiGetRefund(w http.ResponseWriter, r *http.Request) {
	rf, err := s.store.GetRefund(r.PathValue("mchid"), r.PathValue("out_refund_no"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 200, refundDetail{Refund: *rf, Wechat: newRefundView(rf)})
}

func (s *Server) apiRefundSucceed(w http.ResponseWriter, r *http.Request) {
	rf, err := s.store.RefundSucceed(r.PathValue("mchid"), r.PathValue("out_refund_no"), time.Now())
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 200, refundDetail{Refund: *rf, Wechat: newRefundView(rf)})
}

func (s *Server) apiRefundClose(w http.ResponseWriter, r *http.Request) {
	rf, err := s.store.RefundClose(r.PathValue("mchid"), r.PathValue("out_refund_no"), time.Now())
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 200, refundDetail{Refund: *rf, Wechat: newRefundView(rf)})
}

// ---------- 回调通知 ----------

func (s *Server) apiListEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	events := s.store.ListEvents(sim.EventFilter{
		MchID:      q.Get("mchid"),
		Status:     q.Get("status"),
		EventType:  q.Get("event_type"),
		OutTradeNo: q.Get("out_trade_no"),
		Limit:      queryInt(r, "limit", 100, 500),
		Offset:     queryOffset(r, "offset"),
	})
	writeJSON(w, 200, map[string]any{"events": events})
}

func (s *Server) apiGetEvent(w http.ResponseWriter, r *http.Request) {
	ev, err := s.store.GetEvent(r.PathValue("id"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 200, ev)
}

// apiResendEvent 重发一条通知。请求体 {"probe": true} 表示用签名探测的错误签名重发。
func (s *Server) apiResendEvent(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Probe bool `json:"probe"`
	}
	if r.ContentLength != 0 {
		if e := decodeBody(w, r, &req); e != nil {
			writeAPIError(w, e)
			return
		}
	}
	ev, err := s.store.Resend(r.PathValue("id"), req.Probe)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 202, ev)
}

// ---------- 日志与故障注入 ----------

func (s *Server) apiLogs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"logs": s.store.Logs(queryInt(r, "limit", 200, 500))})
}

type faultRequest struct {
	Method         string `json:"method"`
	PathPrefix     string `json:"path_prefix"`
	HTTPStatus     int    `json:"http_status"`
	Code           string `json:"code"`
	Message        string `json:"message"`
	LatencyMS      int    `json:"latency_ms"`
	ProbeSignature bool   `json:"probe_signature"` // 用签名探测的错误签名应答
	Remaining      int    `json:"remaining"`
}

func (s *Server) apiListFaults(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"faults": s.store.Faults()})
}

func (s *Server) apiAddFault(w http.ResponseWriter, r *http.Request) {
	var req faultRequest
	if e := decodeBody(w, r, &req); e != nil {
		writeAPIError(w, e)
		return
	}
	problem := ""
	switch {
	case req.HTTPStatus == 0 && req.LatencyMS == 0 && !req.ProbeSignature:
		problem = "http_status、latency_ms、probe_signature 至少需要填写一个"
	case req.HTTPStatus != 0 && (req.HTTPStatus < 100 || req.HTTPStatus > 599):
		problem = "http_status 必须是 100-599 之间的状态码"
	case req.LatencyMS < 0 || req.LatencyMS > 600000:
		problem = "latency_ms 取值范围为 0-600000"
	case req.Remaining < 0:
		problem = "remaining 不能为负数"
	}
	if problem != "" {
		writeAPIError(w, sim.ErrParam(problem))
		return
	}
	fault := s.store.AddFault(sim.Fault{
		Method:         strings.ToUpper(strings.TrimSpace(req.Method)),
		PathPrefix:     strings.TrimSpace(req.PathPrefix),
		HTTPStatus:     req.HTTPStatus,
		Code:           strings.TrimSpace(req.Code),
		Message:        strings.TrimSpace(req.Message),
		LatencyMS:      req.LatencyMS,
		ProbeSignature: req.ProbeSignature,
		Remaining:      req.Remaining,
	})
	writeJSON(w, http.StatusCreated, fault)
}

func (s *Server) apiDeleteFault(w http.ResponseWriter, r *http.Request) {
	if !s.store.DeleteFault(r.PathValue("id")) {
		writeAPIError(w, sim.ErrNotExists("故障规则不存在"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- 模拟收银台 ----------

type cashierView struct {
	Found       bool   `json:"found"`
	Expired     bool   `json:"expired,omitempty"` // 已过支付结束时间，不能再支付
	MchID       string `json:"mchid"`
	OutTradeNo  string `json:"out_trade_no"`
	TradeType   string `json:"trade_type"`
	Description string `json:"description"`
	AmountYuan  string `json:"amount_yuan"`
	State       string `json:"state"`
	StateDesc   string `json:"state_desc"`
	PaidOpenid  string `json:"paid_openid,omitempty"`
	SuccessTime string `json:"success_time,omitempty"`
}

func yuan(fen int64) string { return fmt.Sprintf("%d.%02d", fen/100, fen%100) }

func newCashierView(o *sim.Order) cashierView {
	return cashierView{
		Found:       true,
		Expired:     o.Expired(time.Now()),
		MchID:       o.MchID,
		OutTradeNo:  o.OutTradeNo,
		TradeType:   o.TradeType,
		Description: o.Description,
		AmountYuan:  yuan(o.AmountTotal),
		State:       o.State,
		StateDesc:   sim.StateDesc(o.State),
		PaidOpenid:  o.PaidOpenid,
		SuccessTime: omitWxTime(o.SuccessTime),
	}
}

func omitWxTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return sim.FormatWxTime(t)
}

// apiCashier 供收银台页面读取订单：H5 链接带 prepay_id，Native 二维码带 pr。
func (s *Server) apiCashier(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	o, ok := s.store.FindOrder(q.Get("prepay_id"), q.Get("pr"))
	if !ok {
		writeJSON(w, 200, cashierView{Found: false})
		return
	}
	writeJSON(w, 200, newCashierView(o))
}

func (s *Server) apiCashierPay(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PrepayID string `json:"prepay_id"`
		Pr       string `json:"pr"`
	}
	if e := decodeBody(w, r, &req); e != nil {
		writeAPIError(w, e)
		return
	}
	o, ok := s.store.FindOrder(req.PrepayID, req.Pr)
	if !ok {
		writeAPIError(w, sim.ErrNotExists("订单不存在"))
		return
	}
	o, err := s.store.SimulatePay(o.MchID, o.OutTradeNo, time.Now())
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, 200, newCashierView(o))
}
