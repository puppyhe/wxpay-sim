package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

func TestRefundRules(t *testing.T) {
	h := newHarness(t, "")
	out := nextOrder()
	h.prepay(out, 100)
	refunds := "/v3/refund/domestic/refunds"

	res := h.client.checkedDo(http.MethodPost, refunds, refundBody(out, "RF1"+out, 100, 100))
	h.wantSignedError(t, res, http.StatusBadRequest, "INVALID_REQUEST", "订单未支付，不能发起退款")
	h.payOrder(t, out)
	txnID := h.queryOrder(out)["transaction_id"].(string)

	res = h.client.checkedDo(http.MethodPost, refunds, refundBody(out, "RF2"+out, 100, 0))
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "退款金额amount.refund必须大于0")
	res = h.client.checkedDo(http.MethodPost, refunds, refundBody(out, "RF3"+out, 99, 10))
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "与订单金额不一致")
	res = h.client.checkedDo(http.MethodPost, refunds, refundBody(out, "RF4"+out, 100, 101))
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "不能大于订单金额amount.total")
	blob, _ := json.Marshal(map[string]any{"out_trade_no": out, "out_refund_no": "RF5" + out, "amount": map[string]any{"refund": 1.5, "total": 100}})
	res = h.client.checkedDo(http.MethodPost, refunds, blob)
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "amount.refund必须为整数")
	res = h.client.checkedDo(http.MethodPost, refunds, refundBody("NOPE123456", "RF6"+out, 100, 1))
	h.wantSignedError(t, res, http.StatusNotFound, "RESOURCE_NOT_EXISTS", "订单号不存在")

	for i, body := range []map[string]any{
		{"out_trade_no": out, "amount": map[string]any{"refund": 1, "total": 100, "currency": "CNY"}},
		{"out_refund_no": "RF7" + out, "amount": map[string]any{"refund": 1, "total": 100, "currency": "CNY"}},
		{"out_refund_no": "RF7" + out, "out_trade_no": out},
		{"out_refund_no": "RF7" + out, "out_trade_no": out, "amount": map[string]any{"refund": 1, "total": 100}},
		{"out_refund_no": "RF7" + out, "out_trade_no": out, "amount": map[string]any{"refund": 1, "total": 100, "currency": "USD"}},
		{"out_refund_no": strings.Repeat("R", 65), "out_trade_no": out, "amount": map[string]any{"refund": 1, "total": 100, "currency": "CNY"}},
		{"out_refund_no": "RF7" + out, "out_trade_no": out, "funds_account": "BASIC", "amount": map[string]any{"refund": 1, "total": 100, "currency": "CNY"}},
	} {
		blob, _ := json.Marshal(body)
		res = h.client.checkedDo(http.MethodPost, refunds, blob)
		want := []string{"商户退款单号out_refund_no", "transaction_id或商户订单号out_trade_no", "amount.refund与订单金额amount.total",
			"必须填写退款币种amount.currency", "amount.currency仅支持CNY", "不能超过64个字节", "funds_account只能为"}[i]
		h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", want)
	}

	// 部分退款 30：同一退款单号重复申请返回同一退款单。
	res = h.client.checkedDo(http.MethodPost, refunds, refundBody(out, "RF8"+out, 100, 30))
	refundID := wantJSON(t, res, http.StatusOK)["refund_id"]
	res = h.client.checkedDo(http.MethodPost, refunds, refundBody(out, "RF8"+out, 100, 30))
	wantStr(t, wantJSON(t, res, http.StatusOK), "refund_id", refundID.(string))
	res = h.client.checkedDo(http.MethodPost, refunds, refundBody(out, "RF8"+out, 100, 40))
	h.wantSignedError(t, res, http.StatusBadRequest, "INVALID_REQUEST", "201 商户退款单号重复")

	// 剩余 70：退 80 超额，退 70 刚好。
	res = h.client.checkedDo(http.MethodPost, refunds, refundBody(out, "RF9"+out, 100, 80))
	h.wantSignedError(t, res, http.StatusBadRequest, "INVALID_REQUEST", "退款金额超过订单可退款金额")
	blob, _ = json.Marshal(map[string]any{
		"transaction_id": txnID, "out_refund_no": "RF10" + out,
		"amount": map[string]any{"refund": 70, "total": 100, "currency": "CNY"},
	})
	wantStr(t, wantJSON(t, h.client.checkedDo(http.MethodPost, refunds, blob), http.StatusOK), "status", "SUCCESS")
	res = h.client.checkedDo(http.MethodPost, refunds, refundBody(out, "RF11"+out, 100, 1))
	h.wantSignedError(t, res, http.StatusBadRequest, "INVALID_REQUEST", "退款金额超过订单可退款金额")

	res = h.client.checkedDo(http.MethodGet, "/v3/refund/domestic/refunds/NOPE123456", nil)
	h.wantSignedError(t, res, http.StatusNotFound, "RESOURCE_NOT_EXISTS", "退款单不存在")
}

func TestRefundAbnormal(t *testing.T) {
	h := newHarness(t, `{"refund_result":"ABNORMAL"}`)
	out := nextOrder()
	h.prepay(out, 100)
	h.payOrder(t, out)
	txnID := h.queryOrder(out)["transaction_id"].(string)

	first := "RF1" + out
	res := h.client.checkedDo(http.MethodPost, "/v3/refund/domestic/refunds", refundBody(out, first, 100, 100))
	rf := wantJSON(t, res, http.StatusOK)
	wantStr(t, rf, "status", "ABNORMAL")
	wantStr(t, rf, "transaction_id", txnID)
	wantAbsent(t, rf, "success_time", "user_received_account")
	// 即使退款异常，funds_account 与应结金额这些必返字段也在。
	wantStr(t, rf, "funds_account", "UNSETTLED")
	wantNum(t, sub(t, rf, "amount"), "settlement_refund", 100)
	// 退款异常期间订单仍是已支付状态。
	wantStr(t, h.queryOrder(out), "trade_state", "SUCCESS")

	env, plain := h.client.parseNotify(h.recv.wait(t, 2)[1], h.merchant.APIv3Key)
	wantStr(t, envelopeMap(env), "event_type", "REFUND.ABNORMAL")
	wantStr(t, envelopeMap(env), "original_type", "refund")
	notice := decode(t, plain)
	wantStr(t, notice, "refund_status", "ABNORMAL")
	wantStr(t, notice, "out_refund_no", first)
	wantAbsent(t, notice, "success_time", "user_received_account", "funds_account")
	// 异常退款占用了金额，不能再退。
	res = h.client.checkedDo(http.MethodPost, "/v3/refund/domestic/refunds", refundBody(out, "RF2"+out, 100, 1))
	h.wantSignedError(t, res, http.StatusBadRequest, "INVALID_REQUEST", "退款金额超过订单可退款金额")

	// 关闭这笔异常退款，金额被释放。
	if status, body := h.control(http.MethodPost, "/mock/api/refunds/"+h.merchant.MchID+"/"+first+"/close", nil); status != http.StatusOK {
		t.Fatalf("关闭退款失败: %d %s", status, body)
	}
	env, plain = h.client.parseNotify(h.recv.wait(t, 3)[2], h.merchant.APIv3Key)
	wantStr(t, envelopeMap(env), "event_type", "REFUND.CLOSED")
	wantStr(t, decode(t, plain), "refund_status", "CLOSED")
	res = h.client.checkedDo(http.MethodGet, "/v3/refund/domestic/refunds/"+first, nil)
	wantStr(t, wantJSON(t, res, http.StatusOK), "status", "CLOSED")
	wantAbsent(t, decode(t, res.body), "success_time")
	if status, body := h.control(http.MethodPost, "/mock/api/refunds/"+h.merchant.MchID+"/"+first+"/succeed", nil); status != http.StatusBadRequest {
		t.Fatalf("已关闭的退款单不应能再变更: %d %s", status, body)
	}

	// 重新全额退款，异常后重试成功。
	second := "RF3" + out
	wantStr(t, wantJSON(t, h.client.checkedDo(http.MethodPost, "/v3/refund/domestic/refunds", refundBody(out, second, 100, 100)), http.StatusOK), "status", "ABNORMAL")
	if status, body := h.control(http.MethodPost, "/mock/api/refunds/"+h.merchant.MchID+"/"+second+"/succeed", nil); status != http.StatusOK {
		t.Fatalf("重试退款失败: %d %s", status, body)
	}
	env, plain = h.client.parseNotify(h.recv.wait(t, 5)[4], h.merchant.APIv3Key)
	wantStr(t, envelopeMap(env), "event_type", "REFUND.SUCCESS")
	wantStr(t, decode(t, plain), "refund_status", "SUCCESS")
	wantStr(t, h.queryOrder(out), "trade_state", "REFUND")

	var detail struct {
		Refunds []struct {
			Refund sim.Refund `json:"refund"`
			Wechat refundView `json:"wechat"`
		} `json:"refunds"`
		Events []*sim.Event `json:"events"`
	}
	h.controlJSON(http.MethodGet, h.orderPath(out), nil, &detail)
	if len(detail.Refunds) != 2 || len(detail.Events) != 5 {
		t.Fatalf("订单详情应有 2 笔退款与 5 条通知（1 条支付结果 + 4 条退款结果），实际 %d 与 %d", len(detail.Refunds), len(detail.Events))
	}
}
