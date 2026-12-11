package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

func cstDate() string {
	return time.Now().In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
}

func (h *harness) orderPath(outTradeNo string) string {
	return "/mock/api/orders/" + h.merchant.MchID + "/" + outTradeNo
}

// payOrder 在控制台点击「模拟支付成功」。
func (h *harness) payOrder(t *testing.T, outTradeNo string) {
	t.Helper()
	if status, body := h.control(http.MethodPost, h.orderPath(outTradeNo)+"/pay", nil); status != http.StatusOK {
		t.Fatalf("模拟支付失败: %d %s", status, body)
	}
}

func (h *harness) events(outTradeNo string) []map[string]any {
	var out struct {
		Events []map[string]any `json:"events"`
	}
	h.controlJSON(http.MethodGet, "/mock/api/events?out_trade_no="+outTradeNo, nil, &out)
	return out.Events
}

// event 读取一条通知的当前状态。
func (h *harness) event(t *testing.T, id string) map[string]any {
	t.Helper()
	var ev map[string]any
	h.controlJSON(http.MethodGet, "/mock/api/events/"+id, nil, &ev)
	return ev
}

// waitEvent 等到指定类型的通知进入指定状态。
func (h *harness) waitEvent(t *testing.T, outTradeNo, eventType, status string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, ev := range h.events(outTradeNo) {
			if ev["event_type"] == eventType && ev["status"] == status {
				return ev
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待通知 %s 进入状态 %s 超时，当前通知: %+v", eventType, status, h.events(outTradeNo))
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func wantRFC3339(t *testing.T, value string) string {
	t.Helper()
	if _, err := time.Parse(time.RFC3339, value); err != nil || !strings.HasSuffix(value, "+08:00") {
		t.Fatalf("时间 %q 不是带 +08:00 时区的 RFC3339", value)
	}
	return value
}

// envelopeMap 把通知信封转成 map，便于复用 wantStr。
func envelopeMap(env notifyEnvelope) map[string]any {
	return map[string]any{
		"id": env.ID, "event_type": env.EventType, "summary": env.Summary,
		"resource_type": env.ResourceType, "original_type": env.Resource.OriginalType,
		"associated_data": env.Resource.AssociatedData, "algorithm": env.Resource.Algorithm,
		"ciphertext": env.Resource.Ciphertext,
	}
}

// wantSignedError 要求错误应答带正确的平台签名，并且 code / message 符合预期。
func (h *harness) wantSignedError(t *testing.T, res wxResponse, status int, code, message string) {
	t.Helper()
	if err := h.client.verify(res); err != nil {
		t.Fatalf("错误应答验签失败: %v", err)
	}
	if ct := res.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("错误应答 Content-Type = %q", ct)
	}
	wantError(t, res, status, code, message)
}

// ---------- 平台证书 ----------

func TestCertificatesDownload(t *testing.T) {
	h := newHarness(t, "")
	res := h.client.checkedDo(http.MethodGet, "/v3/certificates", nil)
	m := wantJSON(t, res, http.StatusOK)
	list, ok := m["data"].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("data 应只有一张证书: %s", res.body)
	}
	entry, _ := list[0].(map[string]any)
	p := h.store.Platform()
	wantStr(t, entry, "serial_no", p.CertSerial)
	wantRFC3339(t, fmt.Sprint(entry["effective_time"]))
	wantRFC3339(t, fmt.Sprint(entry["expire_time"]))

	enc := sub(t, entry, "encrypt_certificate")
	wantStr(t, enc, "algorithm", "AEAD_AES_256_GCM")
	wantStr(t, enc, "associated_data", "certificate")
	nonce, ciphertext := enc["nonce"].(string), enc["ciphertext"].(string)
	pemText, err := sim.DecryptAES256GCM(h.merchant.APIv3Key, "certificate", nonce, ciphertext)
	if err != nil {
		t.Fatalf("用 APIv3 密钥解密平台证书失败: %v", err)
	}
	if pemText != p.CertPEM {
		t.Fatalf("解密出的证书与平台证书不一致:\n%s", pemText)
	}
	if _, err := sim.DecryptAES256GCM("00000000000000000000000000000000", "certificate", nonce, ciphertext); err == nil {
		t.Fatal("用错误的 APIv3 密钥不应该解密成功")
	}
}

// ---------- 下单、支付、退款主流程 ----------

func TestJSAPIPayFlow(t *testing.T) {
	h := newHarness(t, "")
	out := nextOrder()
	h.prepay(out, 100)

	// 未支付时的查单应答。
	tx := h.queryOrder(out)
	wantStr(t, tx, "trade_state", "NOTPAY")
	wantStr(t, tx, "trade_state_desc", "订单未支付")
	wantStr(t, tx, "trade_type", "JSAPI")
	wantStr(t, tx, "appid", h.merchant.AppIDs[0])
	wantStr(t, tx, "mchid", h.merchant.MchID)
	wantStr(t, tx, "out_trade_no", out)
	wantAbsent(t, tx, "transaction_id", "payer", "success_time", "bank_type")
	wantNum(t, sub(t, tx, "amount"), "total", 100)
	wantAbsent(t, sub(t, tx, "amount"), "payer_total", "payer_currency")

	h.payOrder(t, out)
	got := h.recv.wait(t, 1)
	env, plain := h.client.parseNotify(got[0], h.merchant.APIv3Key)
	envelope := envelopeMap(env)
	if !strings.HasPrefix(env.ID, "EV-") {
		t.Fatalf("通知 id 格式不对: %q", env.ID)
	}
	wantStr(t, envelope, "event_type", "TRANSACTION.SUCCESS")
	wantStr(t, envelope, "summary", "支付成功")
	wantStr(t, envelope, "resource_type", "encrypt-resource")
	wantStr(t, envelope, "original_type", "transaction")
	wantStr(t, envelope, "associated_data", "transaction")
	wantRFC3339(t, env.CreateTime)

	notice := decode(t, plain)
	wantStr(t, notice, "trade_state", "SUCCESS")
	wantStr(t, notice, "trade_state_desc", "支付成功")
	wantStr(t, notice, "trade_type", "JSAPI")
	wantStr(t, notice, "out_trade_no", out)
	wantStr(t, notice, "mchid", h.merchant.MchID)
	wantStr(t, notice, "appid", h.merchant.AppIDs[0])
	wantStr(t, notice, "bank_type", "OTHERS")
	wantAbsent(t, notice, "attach", "refund_status", "out_refund_no")
	wantStr(t, sub(t, notice, "payer"), "openid", "oUpF8uMuAJO_M2pxb1Q9zNjWeS6")
	amount := sub(t, notice, "amount")
	wantNum(t, amount, "total", 100)
	wantNum(t, amount, "payer_total", 100)
	wantStr(t, amount, "currency", "CNY")
	wantStr(t, amount, "payer_currency", "CNY")
	wantRFC3339(t, fmt.Sprint(notice["success_time"]))
	txnID := notice["transaction_id"].(string)
	if !strings.HasPrefix(txnID, "420000") || len(txnID) != 28 {
		t.Fatalf("微信支付订单号格式不对: %q", txnID)
	}

	// 支付后的查单应答与通知明文一致。
	tx = h.queryOrder(out)
	wantStr(t, tx, "trade_state", "SUCCESS")
	wantStr(t, tx, "transaction_id", txnID)
	wantStr(t, tx, "success_time", notice["success_time"].(string))
	wantStr(t, sub(t, tx, "payer"), "openid", "oUpF8uMuAJO_M2pxb1Q9zNjWeS6")
	wantNum(t, sub(t, tx, "amount"), "payer_total", 100)

	res := h.client.checkedDo(http.MethodGet, "/v3/pay/transactions/id/"+txnID+"?mchid="+h.merchant.MchID, nil)
	wantStr(t, wantJSON(t, res, http.StatusOK), "out_trade_no", out)

	// 重复模拟支付不会产生第二条回调。
	h.payOrder(t, out)
	time.Sleep(200 * time.Millisecond)
	if n := h.recv.count(); n != 1 {
		t.Fatalf("重复支付后收到了 %d 条回调，期望仍是 1 条", n)
	}
	h.waitEvent(t, out, "TRANSACTION.SUCCESS", sim.EventSucceeded)

	// 退款 40 分。
	refundNo := "RF" + out
	res = h.client.checkedDo(http.MethodPost, "/v3/refund/domestic/refunds", refundBody(out, refundNo, 100, 40))
	rf := wantJSON(t, res, http.StatusOK)
	wantStr(t, rf, "status", "SUCCESS")
	wantStr(t, rf, "channel", "ORIGINAL")
	wantStr(t, rf, "out_refund_no", refundNo)
	wantStr(t, rf, "out_trade_no", out)
	wantStr(t, rf, "transaction_id", txnID)
	refundID := rf["refund_id"].(string)
	if !strings.HasPrefix(refundID, "50000000") {
		t.Fatalf("微信退款单号格式不对: %q", refundID)
	}
	wantRFC3339(t, fmt.Sprint(rf["create_time"]))
	wantRFC3339(t, fmt.Sprint(rf["success_time"]))
	// 订单是用零钱支付的，退款入账账户就是「支付用户零钱」。
	wantStr(t, rf, "user_received_account", "支付用户零钱")
	// 没有使用代金券：应结金额等于订单金额，应结退款金额等于退款金额，优惠退款金额为 0。
	wantStr(t, rf, "funds_account", "UNSETTLED")
	wantAbsent(t, rf, "reason", "notify_url", "mchid")
	amount = sub(t, rf, "amount")
	wantNum(t, amount, "total", 100)
	wantNum(t, amount, "refund", 40)
	wantNum(t, amount, "payer_total", 100)
	wantNum(t, amount, "payer_refund", 40)
	wantNum(t, amount, "settlement_refund", 40)
	wantNum(t, amount, "settlement_total", 100)
	wantNum(t, amount, "discount_refund", 0)
	wantStr(t, amount, "currency", "CNY")

	got = h.recv.wait(t, 2)
	env, plain = h.client.parseNotify(got[1], h.merchant.APIv3Key)
	envelope = envelopeMap(env)
	wantStr(t, envelope, "event_type", "REFUND.SUCCESS")
	wantStr(t, envelope, "summary", "退款成功")
	wantStr(t, envelope, "original_type", "refund")
	wantStr(t, envelope, "associated_data", "refund")
	notice = decode(t, plain)
	wantStr(t, notice, "refund_status", "SUCCESS")
	wantStr(t, notice, "out_refund_no", refundNo)
	wantStr(t, notice, "out_trade_no", out)
	wantStr(t, notice, "transaction_id", txnID)
	wantStr(t, notice, "refund_id", refundID)
	wantStr(t, notice, "mchid", h.merchant.MchID)
	wantStr(t, notice, "user_received_account", "支付用户零钱")
	wantAbsent(t, notice, "status", "channel", "create_time", "funds_account")
	wantNum(t, sub(t, notice, "amount"), "refund", 40)
	wantNum(t, sub(t, notice, "amount"), "payer_refund", 40)
	wantNum(t, sub(t, notice, "amount"), "total", 100)
	wantNum(t, sub(t, notice, "amount"), "payer_total", 100)
	// 通知明文里的金额只有这四个字段，币种与应结金额只在退款应答里返回。
	wantAbsent(t, sub(t, notice, "amount"), "currency", "settlement_refund", "settlement_total", "discount_refund")

	res = h.client.checkedDo(http.MethodGet, "/v3/refund/domestic/refunds/"+refundNo, nil)
	wantStr(t, wantJSON(t, res, http.StatusOK), "refund_id", refundID)

	tx = h.queryOrder(out)
	wantStr(t, tx, "trade_state", "REFUND")
	wantStr(t, tx, "trade_state_desc", "转入退款")
}

// 下单时传了 scene_info，查单应答与支付通知都要原样返回。
func TestSceneInfoEcho(t *testing.T) {
	h := newHarness(t, "")
	out := nextOrder()
	sceneInfo := map[string]any{
		"payer_client_ip": "14.23.150.211",
		"device_id":       "013467007045764",
		"store_info":      map[string]any{"id": "0001", "name": "形象店", "area_code": "440305"},
	}
	blob, _ := json.Marshal(map[string]any{
		"appid": h.merchant.AppIDs[0], "mchid": h.merchant.MchID, "description": "带场景信息的订单",
		"out_trade_no": out, "notify_url": h.recv.url(), "scene_info": sceneInfo,
		"amount": map[string]any{"total": 1}, "payer": map[string]any{"openid": "oX"},
		"attach": "自定义数据",
	})
	wantJSON(t, h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", blob), http.StatusOK)

	before := h.queryOrder(out)
	if fmt.Sprint(sub(t, before, "scene_info")) != fmt.Sprint(sceneInfo) {
		t.Fatalf("查单应原样返回 scene_info: %v", before["scene_info"])
	}

	h.payOrder(t, out)
	_, plain := h.client.parseNotify(h.recv.wait(t, 1)[0], h.merchant.APIv3Key)
	notice := decode(t, plain)
	if fmt.Sprint(sub(t, notice, "scene_info")) != fmt.Sprint(sceneInfo) {
		t.Fatalf("支付通知应原样返回 scene_info: %v", notice["scene_info"])
	}
	wantStr(t, notice, "attach", "自定义数据")
	if fmt.Sprint(sub(t, h.queryOrder(out), "scene_info")) != fmt.Sprint(sceneInfo) {
		t.Fatalf("支付后的查单也应返回 scene_info: %v", h.queryOrder(out)["scene_info"])
	}
}

// ---------- 验签 ----------

func TestSignatureRejection(t *testing.T) {
	h := newHarness(t, "")
	out := nextOrder()
	body := h.jsapiBody(out, 100)
	path := "/v3/pay/transactions/jsapi"

	res := h.client.do(http.MethodPost, path, body, &reqOpt{tamperBody: h.jsapiBody(out, 1)})
	h.wantSignedError(t, res, http.StatusUnauthorized, "SIGN_ERROR", "签名错误")

	res = h.client.do(http.MethodPost, path, body, &reqOpt{badSignature: true})
	h.wantSignedError(t, res, http.StatusUnauthorized, "SIGN_ERROR", "签名错误")

	res = h.client.do(http.MethodPost, path, body, &reqOpt{noAuth: true})
	h.wantSignedError(t, res, http.StatusUnauthorized, "SIGN_ERROR", "缺少Authorization请求头")

	res = h.client.do(http.MethodPost, path, body, &reqOpt{timestamp: time.Now().Add(-10 * time.Minute).Unix()})
	h.wantSignedError(t, res, http.StatusUnauthorized, "SIGN_ERROR", "时间戳")

	res = h.client.do(http.MethodPost, path, body, &reqOpt{serial: strings.Repeat("F", 40)})
	h.wantSignedError(t, res, http.StatusUnauthorized, "SIGN_ERROR", "证书序列号")

	// 签名头里的商户号与请求体里的不一致：官方 FAQ 给出的就是这条报文。
	res = h.client.do(http.MethodPost, path, body, &reqOpt{mchid: "1900000000"})
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "http header中的mchid与post payload中的mchid不匹配")

	// 签名后偷偷改掉请求体里的商户号。
	tampered := []byte(strings.Replace(string(body), `"mchid":"`+h.merchant.MchID+`"`, `"mchid":"1900009999"`, 1))
	res = h.client.do(http.MethodPost, path, body, &reqOpt{tamperBody: tampered})
	h.wantSignedError(t, res, http.StatusUnauthorized, "SIGN_ERROR", "签名错误")

	// 查询同样要求 mchid 与签名商户号一致。
	res = h.client.do(http.MethodGet, "/v3/pay/transactions/out-trade-no/"+out+"?mchid=1900000000", nil, &reqOpt{})
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "http header中的mchid与url参数中的mchid不匹配")
	res = h.client.checkedDo(http.MethodGet, "/v3/pay/transactions/out-trade-no/"+out, nil)
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "必须填写商户号mchid")
	wantDetail(t, res, "query", "mchid")
}

func TestStrictAndLenientModes(t *testing.T) {
	strict := newHarness(t, `{"strict_sign":true}`)
	otherKey, _ := sim.GenerateRSAKey()
	res := strict.newClient("1900000000", "DEADBEEF", otherKey).do(http.MethodGet, "/v3/certificates", nil, nil)
	wantError(t, res, http.StatusUnauthorized, "SIGN_ERROR", "未在模拟器登记")

	if status, body := strict.control(http.MethodPost, "/mock/api/merchants", map[string]any{
		"mchid": "1900000001", "apiv3_key": strict.merchant.APIv3Key,
	}); status != http.StatusCreated {
		t.Fatalf("登记商户失败: %d %s", status, body)
	}
	res = strict.newClient("1900000001", "DEADBEEF", otherKey).do(http.MethodGet, "/v3/certificates", nil, nil)
	wantError(t, res, http.StatusUnauthorized, "SIGN_ERROR", "未登记 API 证书")
	strict.client.checkedDo(http.MethodGet, "/v3/certificates", nil) // 已登记证书的商户不受影响

	// 严格模式还要求请求带 User-Agent，微信支付很可能会拒绝没有它的请求。
	res = strict.client.do(http.MethodGet, "/v3/certificates", nil, &reqOpt{noUserAgent: true})
	wantError(t, res, http.StatusBadRequest, "INVALID_REQUEST", "User-Agent")

	lenient := newHarness(t, "")
	stranger := lenient.newClient("1900000002", "DEADBEEF", otherKey)
	wantJSON(t, stranger.checkedDo(http.MethodGet, "/v3/certificates", nil), http.StatusOK)
	wantJSON(t, stranger.do(http.MethodGet, "/v3/certificates", nil, &reqOpt{noUserAgent: true}), http.StatusOK) // 宽松模式不要求 User-Agent

	var overview struct {
		Stats sim.Stats `json:"stats"`
	}
	lenient.controlJSON(http.MethodGet, "/mock/api/overview", nil, &overview)
	if overview.Stats.Merchants != 2 {
		t.Fatalf("自动登记后应有 2 个商户，实际 %d", overview.Stats.Merchants)
	}

	// 自动登记的商户用默认 APIv3 密钥加密回调，请求日志标记为跳过验签。
	out := nextOrder()
	blob, _ := json.Marshal(map[string]any{
		"appid": "wxabcdefabcdef", "mchid": "1900000002", "description": "未登记商户的订单",
		"out_trade_no": out, "notify_url": lenient.recv.url(),
		"amount": map[string]any{"total": 1}, "payer": map[string]any{"openid": "oX"},
	})
	wantJSON(t, stranger.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", blob), http.StatusOK)
	if status, body := lenient.control(http.MethodPost, "/mock/api/orders/1900000002/"+out+"/pay", nil); status != http.StatusOK {
		t.Fatalf("模拟支付失败: %d %s", status, body)
	}
	got := lenient.recv.wait(t, 1)
	_, plain := stranger.parseNotify(got[0], sim.DefaultAPIv3Key)
	wantStr(t, decode(t, plain), "mchid", "1900000002")

	var logs struct {
		Logs []sim.RequestLog `json:"logs"`
	}
	lenient.controlJSON(http.MethodGet, "/mock/api/logs?limit=500", nil, &logs)
	var sawSkipped bool
	for _, l := range logs.Logs {
		if l.MchID == "1900000002" && l.SignState == sim.SignSkipped {
			sawSkipped = true
		}
	}
	if !sawSkipped {
		t.Fatal("未登记商户的请求日志应标记为跳过验签")
	}
}
