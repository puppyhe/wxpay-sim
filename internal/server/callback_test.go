package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

func attempts(t *testing.T, ev map[string]any) []map[string]any {
	t.Helper()
	raw, ok := ev["attempts"].([]any)
	if !ok {
		t.Fatalf("attempts 不是数组: %v", ev["attempts"])
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		m, _ := item.(map[string]any)
		out = append(out, m)
	}
	return out
}

// 前两次回调项目返回 500，模拟器按重试节奏继续投递，第三次成功。
func TestCallbackRetry(t *testing.T) {
	h := newHarness(t, `{"callback_retry_speedup":2000,"callback_max_retries":5}`)
	h.recv.failNext(2, http.StatusInternalServerError)
	out := nextOrder()
	h.prepay(out, 100)
	h.payOrder(t, out)

	got := h.recv.wait(t, 3)
	envs := make([]notifyEnvelope, 0, 3)
	for _, rq := range got {
		env, plain := h.client.parseNotify(rq, h.merchant.APIv3Key)
		wantStr(t, envelopeMap(env), "event_type", "TRANSACTION.SUCCESS")
		wantStr(t, decode(t, plain), "out_trade_no", out)
		envs = append(envs, env)
	}
	// 重试的是同一条通知：事件 ID 与密文保持不变，时间戳与签名每次重新生成。
	for _, env := range envs[1:] {
		if env.ID != envs[0].ID || env.Resource.Ciphertext != envs[0].Resource.Ciphertext {
			t.Fatalf("重试的通知内容应保持不变:\n%+v\n%+v", envs[0], env)
		}
	}
	if got[0].header.Get("Wechatpay-Signature") == got[1].header.Get("Wechatpay-Signature") {
		t.Fatal("两次投递的签名不应相同")
	}

	ev := h.waitEvent(t, out, "TRANSACTION.SUCCESS", sim.EventSucceeded)
	att := attempts(t, ev)
	if len(att) != 3 {
		t.Fatalf("应记录 3 次投递，实际 %d 次: %+v", len(att), att)
	}
	wantNum(t, att[0], "seq", 1)
	if att[0]["accepted"] != false || att[0]["status_code"] != float64(http.StatusInternalServerError) {
		t.Fatalf("第一次投递应记录失败与 500: %+v", att[0])
	}
	if !strings.Contains(att[0]["response"].(string), "FAIL") {
		t.Fatalf("应记录项目返回的应答正文: %+v", att[0])
	}
	if att[2]["accepted"] != true || att[2]["status_code"] != float64(http.StatusOK) {
		t.Fatalf("第三次投递应记录成功: %+v", att[2])
	}
	wantAbsent(t, ev, "next_retry_at")
}

// 项目一直返回 503，重试次数用完后放弃；修好项目后可以手动重发。
func TestCallbackExhaustedThenResend(t *testing.T) {
	h := newHarness(t, `{"callback_retry_speedup":5000,"callback_max_retries":2}`)
	h.recv.failNext(1000, http.StatusServiceUnavailable)
	out := nextOrder()
	h.prepay(out, 100)
	h.payOrder(t, out)

	ev := h.waitEvent(t, out, "TRANSACTION.SUCCESS", sim.EventExhausted)
	if att := attempts(t, ev); len(att) != 3 {
		t.Fatalf("首次投递加重试 2 次共 3 次，实际 %d 次", len(att))
	}
	wantAbsent(t, ev, "next_retry_at")
	h.recv.wait(t, 3)
	time.Sleep(150 * time.Millisecond)
	if n := h.recv.count(); n != 3 {
		t.Fatalf("放弃后不应继续投递，实际收到 %d 次", n)
	}

	h.recv.failNext(0, http.StatusOK)
	if status, body := h.control(http.MethodPost, "/mock/api/events/"+ev["id"].(string)+"/resend", nil); status != http.StatusAccepted {
		t.Fatalf("重发失败: %d %s", status, body)
	}
	ev = h.waitEvent(t, out, "TRANSACTION.SUCCESS", sim.EventSucceeded)
	if att := attempts(t, ev); len(att) != 4 || att[3]["accepted"] != true {
		t.Fatalf("重发应记为第 4 次投递且成功: %+v", att)
	}
	h.recv.wait(t, 4)

	if status, body := h.control(http.MethodPost, "/mock/api/events/EV-NOPE/resend", nil); status != http.StatusNotFound {
		t.Fatalf("重发不存在的通知应返回 404: %d %s", status, body)
	}
}

// 已送达的通知可以重发，用来测试项目对重复回调的幂等处理。
func TestResendSucceededEvent(t *testing.T) {
	h := newHarness(t, "")
	out := nextOrder()
	h.prepay(out, 100)
	h.payOrder(t, out)
	first := h.recv.wait(t, 1)[0]
	env, _ := h.client.parseNotify(first, h.merchant.APIv3Key)
	h.waitEvent(t, out, "TRANSACTION.SUCCESS", sim.EventSucceeded)

	if status, body := h.control(http.MethodPost, "/mock/api/events/"+env.ID+"/resend", nil); status != http.StatusAccepted {
		t.Fatalf("重发失败: %d %s", status, body)
	}
	second := h.recv.wait(t, 2)[1]
	again, _ := h.client.parseNotify(second, h.merchant.APIv3Key)
	if again.ID != env.ID || again.EventType != env.EventType {
		t.Fatalf("重发的通知应是同一条: %+v vs %+v", again, env)
	}
	h.waitEvent(t, out, "TRANSACTION.SUCCESS", sim.EventSucceeded)
}

// 模拟用户支付失败：微信支付不会为此通知商户，订单保持未支付，也还能继续支付。
func TestPayFailure(t *testing.T) {
	h := newHarness(t, "")
	out := nextOrder()
	h.prepay(out, 100)

	var view orderView
	status := h.controlJSON(http.MethodPost, h.orderPath(out)+"/pay-error",
		map[string]any{"reason": "此商家的收款功能已被限制，暂无法支付。"}, &view)
	if status != http.StatusOK {
		t.Fatalf("模拟支付失败出错: %d", status)
	}
	if view.Order.State != sim.StateNotPay || view.Order.PayFailures != 1 || view.Order.LastPayFailReason != "此商家的收款功能已被限制，暂无法支付。" {
		t.Fatalf("支付失败后订单应保持未支付并记录失败原因: %+v", view.Order)
	}
	wantStr(t, h.queryOrder(out), "trade_state", "NOTPAY")
	wantAbsent(t, h.queryOrder(out), "transaction_id", "payer", "success_time")
	time.Sleep(200 * time.Millisecond)
	if n := h.recv.count(); n != 0 {
		t.Fatalf("支付失败不应产生回调，实际收到 %d 条", n)
	}
	if evs := h.events(out); len(evs) != 0 {
		t.Fatalf("支付失败不应产生通知: %+v", evs)
	}

	// 未说明原因时使用默认原因。
	h.controlJSON(http.MethodPost, h.orderPath(out)+"/pay-error", nil, &view)
	if view.Order.PayFailures != 2 || view.Order.LastPayFailReason != sim.DefaultPayFailReason {
		t.Fatalf("第二次支付失败应累加次数: %+v", view.Order)
	}

	// 用户之后仍然可以支付成功。
	h.payOrder(t, out)
	_, plain := h.client.parseNotify(h.recv.wait(t, 1)[0], h.merchant.APIv3Key)
	wantStr(t, decode(t, plain), "trade_state", "SUCCESS")
	wantStr(t, h.queryOrder(out), "trade_state", "SUCCESS")
	if status, _ := h.control(http.MethodPost, h.orderPath(out)+"/pay-error", nil); status != http.StatusBadRequest {
		t.Fatalf("已支付的订单不应能再记支付失败: %d", status)
	}
}

// 微信支付会用错误的签名（WECHATPAY/SIGNTEST/ 开头）探测商户是否验签。
// 商户对探测回调应应答失败，之后带正确签名的通知会再投递一次。
func TestSignatureProbeCallback(t *testing.T) {
	h := newHarness(t, `{"callback_retry_speedup":2000}`)
	out := nextOrder()
	h.prepay(out, 100)
	h.payOrder(t, out)
	h.recv.wait(t, 1)
	ev := h.waitEvent(t, out, "TRANSACTION.SUCCESS", sim.EventSucceeded)

	// 假商户这次正确地拒绝了验签失败的通知。
	h.recv.failNext(1, http.StatusUnauthorized)
	if status, body := h.control(http.MethodPost, "/mock/api/events/"+ev["id"].(string)+"/resend", map[string]any{"probe": true}); status != http.StatusAccepted {
		t.Fatalf("探测重发失败: %d %s", status, body)
	}
	got := h.recv.wait(t, 3)
	probe := got[1]
	sig := probe.header.Get("Wechatpay-Signature")
	if !strings.HasPrefix(sig, sim.SignTestPrefix) {
		t.Fatalf("探测通知的签名应以 %q 开头，实际 %q", sim.SignTestPrefix, sig)
	}
	message := fmt.Sprintf("%s\n%s\n%s\n", probe.header.Get("Wechatpay-Timestamp"), probe.header.Get("Wechatpay-Nonce"), probe.body)
	if err := sim.VerifySHA256WithRSA(h.client.platKey, message, sig); err == nil {
		t.Fatal("探测通知的签名不应通过验签")
	}
	// 同一条通知随后带着正确的签名重新投递。
	_, plain := h.client.parseNotify(got[2], h.merchant.APIv3Key)
	wantStr(t, decode(t, plain), "out_trade_no", out)

	ev = h.waitEvent(t, out, "TRANSACTION.SUCCESS", sim.EventSucceeded)
	att := attempts(t, ev)
	if len(att) != 3 || att[1]["probe"] != true || att[1]["accepted"] != false || att[1]["status_code"] != float64(http.StatusUnauthorized) || att[2]["accepted"] != true {
		t.Fatalf("投递记录应依次为：成功、被拒绝的探测、成功: %+v", att)
	}
	wantAbsent(t, ev, "probe_accepted")

	// 如果商户没有验签、对探测通知也应答成功，模拟器会记下这个问题。
	h.recv.failNext(0, http.StatusOK)
	h.control(http.MethodPost, "/mock/api/events/"+ev["id"].(string)+"/resend", map[string]any{"probe": true})
	h.recv.wait(t, 4)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ev = h.event(t, ev["id"].(string))
		if ev["probe_accepted"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("商户错误地接受了探测通知，应记为未验签: %+v", ev)
		}
		time.Sleep(15 * time.Millisecond)
	}
	att = attempts(t, ev)
	if att[3]["probe"] != true || att[3]["accepted"] != true || ev["status"] != sim.EventSucceeded {
		t.Fatalf("被错误接受的探测通知: %+v", att[3])
	}
}

// 应答的签名探测：检验商户是否会舍弃验签失败的应答。
func TestSignatureProbeResponse(t *testing.T) {
	h := newHarness(t, "")
	out := nextOrder()
	h.prepay(out, 100)
	if status, body := h.control(http.MethodPost, "/mock/api/faults", map[string]any{
		"path_prefix": "/v3/pay/transactions/out-trade-no/", "probe_signature": true, "remaining": 1,
	}); status != http.StatusCreated {
		t.Fatalf("添加签名探测规则失败: %d %s", status, body)
	}
	res := h.client.do(http.MethodGet, "/v3/pay/transactions/out-trade-no/"+out+"?mchid="+h.merchant.MchID, nil, nil)
	sig := res.header.Get("Wechatpay-Signature")
	if res.status != http.StatusOK || !strings.HasPrefix(sig, sim.SignTestPrefix) {
		t.Fatalf("应答应正常返回但签名是探测签名: status=%d signature=%q", res.status, sig)
	}
	if err := h.client.verify(res); err == nil {
		t.Fatal("探测应答的签名不应通过验签")
	}
	if res.header.Get("Wechatpay-Serial") != h.store.Platform().CertSerial {
		t.Fatal("探测应答的 Wechatpay-Serial 应与正常应答一致")
	}
	// 规则只生效一次，之后的应答恢复正常签名。
	wantStr(t, h.queryOrder(out), "trade_state", "NOTPAY")

	var logs struct {
		Logs []sim.RequestLog `json:"logs"`
	}
	h.controlJSON(http.MethodGet, "/mock/api/logs", nil, &logs)
	var sawProbe bool
	for _, l := range logs.Logs {
		if strings.HasPrefix(l.Path, "/v3/pay/transactions/out-trade-no/"+out) && l.Probe {
			sawProbe = true
		}
	}
	if !sawProbe {
		t.Fatal("请求日志应标记出签名探测的应答")
	}
}

func TestAutoPay(t *testing.T) {
	h := newHarness(t, `{"auto_pay":true,"auto_pay_delay_ms":100}`)
	out := nextOrder()
	h.prepay(out, 88)

	env, plain := h.client.parseNotify(h.recv.wait(t, 1)[0], h.merchant.APIv3Key)
	wantStr(t, envelopeMap(env), "event_type", "TRANSACTION.SUCCESS")
	wantNum(t, sub(t, decode(t, plain), "amount"), "total", 88)
	wantStr(t, h.queryOrder(out), "trade_state", "SUCCESS")
}
