package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

func TestPrepayValidation(t *testing.T) {
	h := newHarness(t, "")
	base := func() map[string]any {
		return map[string]any{
			"appid": h.merchant.AppIDs[0], "mchid": h.merchant.MchID, "description": "测试商品",
			"out_trade_no": nextOrder(), "notify_url": h.recv.url(),
			"amount": map[string]any{"total": 100}, "payer": map[string]any{"openid": "oX"},
		}
	}
	cases := []struct {
		name, code, message string
		mutate              func(m map[string]any)
	}{
		{"缺少商户号", "PARAM_ERROR", "必须填写商户号mchid", func(m map[string]any) { delete(m, "mchid") }},
		{"缺少appid", "PARAM_ERROR", "必须填写应用ID appid", func(m map[string]any) { delete(m, "appid") }},
		{"缺少商品描述", "PARAM_ERROR", "必须填写商品描述description", func(m map[string]any) { delete(m, "description") }},
		{"缺少商户订单号", "PARAM_ERROR", "必须填写商户订单号out_trade_no", func(m map[string]any) { delete(m, "out_trade_no") }},
		{"订单号过短", "PARAM_ERROR", "out_trade_no长度必须在6到32个字符之间", func(m map[string]any) { m["out_trade_no"] = "a1" }},
		{"订单号过长", "PARAM_ERROR", "out_trade_no长度必须在6到32个字符之间", func(m map[string]any) { m["out_trade_no"] = "123456789012345678901234567890123" }},
		{"订单号含非法字符", "PARAM_ERROR", "out_trade_no长度必须在6到32个字符之间", func(m map[string]any) { m["out_trade_no"] = "abc def" }},
		{"缺少通知地址", "PARAM_ERROR", "必须填写通知地址notify_url", func(m map[string]any) { delete(m, "notify_url") }},
		{"通知地址不合法", "PARAM_ERROR", "通知地址notify_url不合法", func(m map[string]any) { m["notify_url"] = "ftp://x/y" }},
		{"缺少金额", "PARAM_ERROR", "必须填写订单总金额amount.total", func(m map[string]any) { delete(m, "amount") }},
		{"缺少订单总金额", "PARAM_ERROR", "必须填写订单总金额amount.total", func(m map[string]any) { m["amount"] = map[string]any{"currency": "CNY"} }},
		// amount.total 传 0 时的报文取自官方 FAQ。
		{"金额为0", "PARAM_ERROR", "值低于最小值 1", func(m map[string]any) { m["amount"] = map[string]any{"total": 0} }},
		{"金额为负", "PARAM_ERROR", "值低于最小值 1", func(m map[string]any) { m["amount"] = map[string]any{"total": -1} }},
		{"金额是小数", "PARAM_ERROR", "amount.total必须为整数", func(m map[string]any) { m["amount"] = map[string]any{"total": 1.5} }},
		{"金额是字符串", "PARAM_ERROR", "amount.total必须为整数", func(m map[string]any) { m["amount"] = map[string]any{"total": "100"} }},
		{"币种不支持", "PARAM_ERROR", "订单金额currency仅支持CNY", func(m map[string]any) { m["amount"] = map[string]any{"total": 1, "currency": "USD"} }},
		{"JSAPI缺少openid", "PARAM_ERROR", "必须填写用户标识payer.openid", func(m map[string]any) { delete(m, "payer") }},
		{"失效时间格式错误", "PARAM_ERROR", "time_expire时间格式不正确", func(m map[string]any) { m["time_expire"] = "2020-01-01 00:00:00" }},
		{"订单号含@", "PARAM_ERROR", "out_trade_no长度必须在6到32个字符之间", func(m map[string]any) { m["out_trade_no"] = "abc@def" }},
		{"scene_info缺终端IP", "PARAM_ERROR", "必须填写用户终端IP scene_info.payer_client_ip", func(m map[string]any) {
			m["scene_info"] = map[string]any{"device_id": "1"}
		}},
		{"商品描述过长", "PARAM_ERROR", "商品描述description长度不能超过127个字符", func(m map[string]any) { m["description"] = string(make([]byte, 200)) }},
		{"appid与商户号不匹配", "APPID_MCHID_NOT_MATCH", "AppID和mch_id不匹配", func(m map[string]any) { m["appid"] = "wx0000000000000000" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := base()
			tc.mutate(body)
			blob, _ := json.Marshal(body)
			res := h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", blob)
			h.wantSignedError(t, res, http.StatusBadRequest, tc.code, tc.message)
		})
	}
	// 参数位置在错误应答的 detail 里给出，格式与真实应答一致。
	res := h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", func() []byte {
		body := base()
		body["amount"] = map[string]any{"total": "100"}
		blob, _ := json.Marshal(body)
		return blob
	}())
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "amount.total必须为整数")
	wantDetail(t, res, "body", "/amount/total")

	for _, raw := range []string{"{not json", "", `[1,2]`} {
		res := h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", []byte(raw))
		h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "请求参数")
	}
	if n := h.store.CountOrders(); n != 0 {
		t.Fatalf("校验失败的请求不应留下订单，实际留下 %d 笔", n)
	}

	// 支付结束时间早于当前时间不会被拒绝：微信支付会把它调整为下单时间后 1 分钟。
	past := base()
	past["time_expire"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	blob, _ := json.Marshal(past)
	wantJSON(t, h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", blob), http.StatusOK)

	// 官方要求 notify_url 必须是 https 且不能带查询串；本地联调常用 http，所以只在严格模式下检查。
	body := base()
	body["notify_url"] = "http://127.0.0.1:9000/notify"
	blob, _ = json.Marshal(body)
	wantJSON(t, h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", blob), http.StatusOK)
	h.control(http.MethodPatch, "/mock/api/settings", map[string]any{"strict_notify_url": true})
	blob, _ = json.Marshal(body)
	res = h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", blob)
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "notify_url必须为https地址")
	wantDetail(t, res, "body", "/notify_url")
	body["notify_url"] = "https://www.example.com/notify?token=abc"
	blob, _ = json.Marshal(body)
	h.wantSignedError(t, h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", blob), http.StatusBadRequest, "PARAM_ERROR", "notify_url不能携带查询串")
}

func TestDuplicateOutTradeNo(t *testing.T) {
	h := newHarness(t, "")
	out := nextOrder()
	first := h.prepay(out, 100)

	res := h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", h.jsapiBody(out, 100))
	wantStr(t, wantJSON(t, res, http.StatusOK), "prepay_id", first)

	// notify_url 不参与「同号同参数」的比较。
	body := string(h.jsapiBody(out, 100))
	res = h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi",
		[]byte(strings.Replace(body, "/wechat/notify", "/another/notify", 1)))
	wantStr(t, wantJSON(t, res, http.StatusOK), "prepay_id", first)

	res = h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", h.jsapiBody(out, 200))
	h.wantSignedError(t, res, http.StatusBadRequest, "INVALID_REQUEST", "201 商户订单号重复")

	h.payOrder(t, out)
	res = h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", h.jsapiBody(out, 100))
	h.wantSignedError(t, res, http.StatusBadRequest, "INVALID_REQUEST", "201 商户订单号重复")

	// 已关闭的订单同样占着这个订单号。
	closed := nextOrder()
	h.prepay(closed, 100)
	h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/out-trade-no/"+closed+"/close", mchidBody(h.merchant.MchID))
	res = h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", h.jsapiBody(closed, 100))
	h.wantSignedError(t, res, http.StatusBadRequest, "INVALID_REQUEST", "201 商户订单号重复")
}

func mchidBody(mchid string) []byte { return []byte(`{"mchid":"` + mchid + `"}`) }

func TestCloseOrder(t *testing.T) {
	h := newHarness(t, "")
	out := nextOrder()
	h.prepay(out, 100)
	closePath := "/v3/pay/transactions/out-trade-no/" + out + "/close"
	closeBody := mchidBody(h.merchant.MchID)

	res := h.client.checkedDo(http.MethodPost, closePath, []byte(`{}`))
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "必须填写商户号mchid")
	res = h.client.checkedDo(http.MethodPost, closePath, []byte(`{"mchid":"1900000000"}`))
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "http header中的mchid与post payload中的mchid不匹配")

	res = h.client.checkedDo(http.MethodPost, closePath, closeBody)
	if res.status != http.StatusNoContent || len(res.body) != 0 {
		t.Fatalf("关单应返回 204 且无正文，实际 %d %q", res.status, res.body)
	}
	// checkedDo 已对空正文验签，这里再确认签名头齐全。
	for _, key := range []string{"Wechatpay-Serial", "Wechatpay-Nonce", "Wechatpay-Timestamp", "Wechatpay-Signature"} {
		if res.header.Get(key) == "" {
			t.Fatalf("204 应答缺少 %s", key)
		}
	}
	wantStr(t, h.queryOrder(out), "trade_state", "CLOSED")

	res = h.client.checkedDo(http.MethodPost, closePath, closeBody) // 重复关单幂等
	if res.status != http.StatusNoContent {
		t.Fatalf("重复关单应返回 204，实际 %d", res.status)
	}
	if status, body := h.control(http.MethodPost, h.orderPath(out)+"/pay", nil); status != http.StatusBadRequest {
		t.Fatalf("已关闭的订单不应能支付: %d %s", status, body)
	}

	res = h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/out-trade-no/NOPE123456/close", closeBody)
	h.wantSignedError(t, res, http.StatusNotFound, "ORDER_NOT_EXIST", "订单不存在")

	paid := nextOrder()
	h.prepay(paid, 100)
	h.payOrder(t, paid)
	res = h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/out-trade-no/"+paid+"/close", closeBody)
	h.wantSignedError(t, res, http.StatusForbidden, "TRADE_ERROR", "订单已支付")

	// 查询不存在的订单、按未暴露的微信支付订单号查询。
	res = h.client.checkedDo(http.MethodGet, "/v3/pay/transactions/out-trade-no/NOPE123456?mchid="+h.merchant.MchID, nil)
	h.wantSignedError(t, res, http.StatusNotFound, "ORDER_NOT_EXIST", "订单不存在")
	res = h.client.checkedDo(http.MethodGet, "/v3/pay/transactions/id/4200000000000000000000000000?mchid="+h.merchant.MchID, nil)
	h.wantSignedError(t, res, http.StatusNotFound, "ORDER_NOT_EXIST", "订单不存在")

	// 未支付的订单用微信支付订单号查不到：下单接口从不暴露它。
	unpaid := nextOrder()
	h.prepay(unpaid, 1)
	o, err := h.store.GetOrder(h.merchant.MchID, unpaid, false, time.Now())
	if err != nil {
		t.Fatalf("取订单失败: %v", err)
	}
	res = h.client.checkedDo(http.MethodGet, "/v3/pay/transactions/id/"+o.TransactionID+"?mchid="+h.merchant.MchID, nil)
	h.wantSignedError(t, res, http.StatusNotFound, "ORDER_NOT_EXIST", "订单不存在")
}

func TestOrderExpiry(t *testing.T) {
	h := newHarness(t, "")
	out := nextOrder()

	// 接口上最早只能把支付结束时间设到下单后 1 分钟，所以直接在模拟器里造一笔已经过期的订单。
	if _, err := h.store.CreateOrder(sim.CreateOrderParams{
		Scene: sim.SceneJSAPI, MchID: h.merchant.MchID, AppID: h.merchant.AppIDs[0],
		Description: "会过期的订单", OutTradeNo: out, NotifyURL: h.recv.url(),
		AmountTotal: 100, Currency: "CNY", Openid: "oX",
		Now: time.Now().Add(-3 * time.Minute), TimeExpire: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("造订单失败: %v", err)
	}

	// 过了支付结束时间：不能再支付，但订单不会自动关闭，状态仍是未支付，也没有回调。
	wantStr(t, h.queryOrder(out), "trade_state", "NOTPAY")
	if status, body := h.control(http.MethodPost, h.orderPath(out)+"/pay", nil); status != http.StatusBadRequest || !strings.Contains(string(body), "支付结束时间") {
		t.Fatalf("过了支付结束时间不应还能支付: %d %s", status, body)
	}
	time.Sleep(150 * time.Millisecond)
	if n := h.recv.count(); n != 0 {
		t.Fatalf("支付未成功不应产生回调，实际收到 %d 条", n)
	}
	// 这个订单号已经用过，再下单只会得到「商户订单号重复」。
	res := h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", h.jsapiBody(out, 100))
	h.wantSignedError(t, res, http.StatusBadRequest, "INVALID_REQUEST", "201 商户订单号重复")

	// 官方建议：超时后先关单，再换一个新的商户订单号重新下单。
	res = h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/out-trade-no/"+out+"/close", mchidBody(h.merchant.MchID))
	if res.status != http.StatusNoContent {
		t.Fatalf("关闭过期订单失败: %d %s", res.status, res.body)
	}
	wantStr(t, h.queryOrder(out), "trade_state", "CLOSED")

	// 通过接口下单时，早于下单后 1 分钟的支付结束时间会被调整为下单后 1 分钟。
	early := nextOrder()
	blob, _ := json.Marshal(map[string]any{
		"appid": h.merchant.AppIDs[0], "mchid": h.merchant.MchID, "description": "支付结束时间很早的订单",
		"out_trade_no": early, "notify_url": h.recv.url(),
		"amount": map[string]any{"total": 100}, "payer": map[string]any{"openid": "oX"},
		"time_expire": time.Now().Add(-time.Hour).Format(time.RFC3339),
	})
	wantJSON(t, h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", blob), http.StatusOK)
	o, err := h.store.GetOrder(h.merchant.MchID, early, false, time.Now())
	if err != nil {
		t.Fatalf("取订单失败: %v", err)
	}
	if valid := o.TimeExpire.Sub(o.CreateTime); valid < 59*time.Second || valid > 61*time.Second {
		t.Fatalf("支付结束时间应被调整为下单后 1 分钟，实际 %v", valid)
	}
}

func TestUnknownRoutes(t *testing.T) {
	h := newHarness(t, "")
	res := h.client.checkedDo(http.MethodGet, "/v3/pay/transactions/unknown", nil)
	h.wantSignedError(t, res, http.StatusNotFound, "NOT_FOUND", "接口不存在")
	res = h.client.checkedDo(http.MethodGet, "/v3/combine-transactions/out-trade-no/NOPE123456", nil)
	h.wantSignedError(t, res, http.StatusNotFound, "NOT_FOUND", "模拟器尚未实现")
	res = h.client.checkedDo(http.MethodGet, "/v3/pay/transactions/jsapi", nil)
	h.wantSignedError(t, res, http.StatusMethodNotAllowed, "INVALID_REQUEST", "不支持的请求方法")
	res = h.client.checkedDo(http.MethodDelete, "/v3/certificates", nil)
	h.wantSignedError(t, res, http.StatusMethodNotAllowed, "INVALID_REQUEST", "不支持的请求方法")
}
