package sim

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newTestStore 创建一个只在内存里的模拟器。
func newTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

// newTestMerchant 生成一个测试商户。
func newTestMerchant(t *testing.T, st *Store) *Merchant {
	t.Helper()
	m, err := st.GenerateMerchant(GenerateMerchantParams{})
	if err != nil {
		t.Fatalf("GenerateMerchant: %v", err)
	}
	return m
}

func jsapiOrder(m *Merchant, outTradeNo string, now time.Time) CreateOrderParams {
	return CreateOrderParams{
		Scene: SceneJSAPI, MchID: m.MchID, AppID: m.AppIDs[0], Description: "单元测试订单",
		OutTradeNo: outTradeNo, NotifyURL: "https://example.com/order/notify",
		AmountTotal: 100, Currency: "CNY", Openid: "oX", Now: now,
	}
}

func wantNoError(t *testing.T, err *Error, what string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s 不应失败: %v", what, err)
	}
}

func wantGatewayError(t *testing.T, err *Error, status int, code, message string) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望返回 %d %s，实际没有出错", status, code)
	}
	if err.Status != status || err.Code != code || !strings.Contains(err.Message, message) {
		t.Fatalf("期望 %d %s 包含 %q，实际 %v", status, code, message, err)
	}
}

// ---------- 加密与签名 ----------

func TestAES256GCM(t *testing.T) {
	const key = "12345678901234567890123456789012"
	plaintext := `{"out_trade_no":"ORDER001","trade_state":"SUCCESS"}`

	nonce, ciphertext, err := EncryptAES256GCM(key, "transaction", plaintext)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	// 官方文档：随机串为 12 个十六进制字符，附加数据最长 16 个字符。
	if len(nonce) != 12 {
		t.Fatalf("nonce 长度 = %d，期望 12", len(nonce))
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		t.Fatalf("nonce 不是十六进制: %q", nonce)
	}
	got, err := DecryptAES256GCM(key, "transaction", nonce, ciphertext)
	if err != nil || got != plaintext {
		t.Fatalf("解密结果 = %q, err = %v", got, err)
	}

	// 密钥、附加数据、随机串任何一项不对都解不出来。
	if _, err := DecryptAES256GCM("00000000000000000000000000000000", "transaction", nonce, ciphertext); err == nil {
		t.Fatal("用错误的密钥不应解密成功")
	}
	if _, err := DecryptAES256GCM(key, "certificate", nonce, ciphertext); err == nil {
		t.Fatal("用错误的附加数据不应解密成功")
	}
	if _, err := DecryptAES256GCM(key, "transaction", "000000000000", ciphertext); err == nil {
		t.Fatal("用错误的随机串不应解密成功")
	}
	tampered := ciphertext[:len(ciphertext)-8] + "AAAAAAA="
	if _, err := DecryptAES256GCM(key, "transaction", nonce, tampered); err == nil {
		t.Fatal("被篡改的密文不应解密成功")
	}
	// 同样的明文加密两次，随机串与密文都不同。
	nonce2, ciphertext2, err := EncryptAES256GCM(key, "transaction", plaintext)
	if err != nil || nonce2 == nonce || ciphertext2 == ciphertext {
		t.Fatalf("每次加密应使用新的随机串: %v", err)
	}
	if _, _, err := EncryptAES256GCM("too-short", "transaction", "x"); err == nil {
		t.Fatal("密钥长度不是 32 字节时应报错")
	}
}

func TestSignAndVerify(t *testing.T) {
	key, err := GenerateRSAKey()
	if err != nil {
		t.Fatalf("生成密钥失败: %v", err)
	}
	parsed, err := ParsePrivateKeyPEM([]byte(EncodePrivateKeyPEM(key)))
	if err != nil || parsed.N.Cmp(key.N) != 0 {
		t.Fatalf("私钥 PEM 往返失败: %v", err)
	}
	message := "GET\n/v3/certificates\n1700000000\nabcdef\n\n"
	signature, err := SignSHA256WithRSA(key, message)
	if err != nil {
		t.Fatalf("签名失败: %v", err)
	}
	if _, _, err := ParsePublicKeyPEM([]byte("not a pem")); err == nil {
		t.Fatal("不合法的 PEM 应报错")
	}

	// 公钥 PEM、商户 API 证书都能解析出公钥；证书还会带出序列号。
	pub, serial, err := ParsePublicKeyPEM([]byte(EncodePublicKeyPEM(&key.PublicKey)))
	if err != nil || serial != "" {
		t.Fatalf("解析公钥失败: %v serial=%q", err, serial)
	}
	if err := VerifySHA256WithRSA(pub, message, signature); err != nil {
		t.Fatalf("验签失败: %v", err)
	}
	if err := VerifySHA256WithRSA(pub, message+"x", signature); err == nil {
		t.Fatal("报文被改动后不应验签通过")
	}
	if err := VerifySHA256WithRSA(pub, message, signature[:len(signature)-8]+"AAAAAAAA"); err == nil {
		t.Fatal("签名被改动后不应验签通过")
	}

	certPEM, certSerial, err := issueCertificate(key, pkix.Name{CommonName: "测试商户"}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("签发证书失败: %v", err)
	}
	if len(certSerial) != 40 || certSerial != strings.ToUpper(certSerial) {
		t.Fatalf("证书序列号应为 40 位大写十六进制: %q", certSerial)
	}
	certPub, gotSerial, err := ParsePublicKeyPEM([]byte(certPEM))
	if err != nil || gotSerial != certSerial {
		t.Fatalf("解析证书失败: %v serial=%q", err, gotSerial)
	}
	if err := VerifySHA256WithRSA(certPub, message, signature); err != nil {
		t.Fatalf("用证书里的公钥验签失败: %v", err)
	}
}

// ---------- 订单 ----------

func TestOrderTimeExpire(t *testing.T) {
	st := newTestStore(t)
	m := newTestMerchant(t, st)
	now := time.Now()

	// 没传支付结束时间：下单后 7 天。
	o, err := st.CreateOrder(jsapiOrder(m, "NO0001", now))
	wantNoError(t, err, "下单")
	if d := o.TimeExpire.Sub(now); d != 7*24*time.Hour {
		t.Fatalf("默认支付结束时间应为下单后 7 天，实际 %v", d)
	}
	// 早于下单后 1 分钟的按 1 分钟算，晚于 15 天的按 15 天算，其余原样保留。
	for _, tc := range []struct {
		name string
		set  time.Duration
		want time.Duration
	}{
		{"早于1分钟", -time.Hour, time.Minute},
		{"刚好30秒", 30 * time.Second, time.Minute},
		{"两小时", 2 * time.Hour, 2 * time.Hour},
		{"晚于15天", 40 * 24 * time.Hour, 15 * 24 * time.Hour},
	} {
		p := jsapiOrder(m, "NO-"+tc.name, now)
		p.TimeExpire = now.Add(tc.set)
		o, err := st.CreateOrder(p)
		wantNoError(t, err, tc.name)
		if d := o.TimeExpire.Sub(now); d != tc.want {
			t.Fatalf("%s: 支付结束时间 = %v，期望 %v", tc.name, d, tc.want)
		}
	}
}

func TestOrderLifecycle(t *testing.T) {
	st := newTestStore(t)
	m := newTestMerchant(t, st)
	var emitted []string
	st.SetEventSink(func(id string) { emitted = append(emitted, id) })
	now := time.Now()

	o, err := st.CreateOrder(jsapiOrder(m, "NO0001", now))
	wantNoError(t, err, "下单")
	if o.State != StateNotPay || o.Scene != SceneJSAPI || o.TradeType != "JSAPI" || !strings.HasPrefix(o.PrepayID, "wx") {
		t.Fatalf("新下单的订单不正确: %+v", o)
	}
	if o.Expired(now) {
		t.Fatal("新订单不应已过期")
	}

	// 同号同参数返回同一笔订单；换场景或换金额都是「商户订单号重复」。
	again, err := st.CreateOrder(jsapiOrder(m, "NO0001", now.Add(time.Second)))
	wantNoError(t, err, "重复下单")
	if again.TransactionID != o.TransactionID || again.PrepayID != o.PrepayID {
		t.Fatal("同号同参数再次下单应返回原订单")
	}
	p := jsapiOrder(m, "NO0001", now)
	p.AmountTotal = 200
	_, err = st.CreateOrder(p)
	wantGatewayError(t, err, 400, "INVALID_REQUEST", "201 商户订单号重复")
	p = jsapiOrder(m, "NO0001", now)
	p.Scene = SceneNative
	_, err = st.CreateOrder(p)
	wantGatewayError(t, err, 400, "INVALID_REQUEST", "201 商户订单号重复")

	// 过了支付结束时间的订单，即使参数一致也不能再当作同一笔订单继续支付。
	_, err = st.CreateOrder(jsapiOrder(m, "NO0001", now.Add(8*24*time.Hour)))
	wantGatewayError(t, err, 400, "INVALID_REQUEST", "201 商户订单号重复")

	// H5 的交易类型是 MWEB，支付链接指向收银台；Native 返回二维码链接，没有 prepay_id。
	p = jsapiOrder(m, "H0001", now)
	p.Scene, p.BaseURL = SceneH5, "http://127.0.0.1:9101"
	h5, err := st.CreateOrder(p)
	wantNoError(t, err, "H5 下单")
	if h5.TradeType != TradeTypeH5 || h5.Scene != SceneH5 ||
		!strings.HasPrefix(h5.H5URL, "http://127.0.0.1:9101/cgi-bin/mmpayweb-bin/checkmweb?prepay_id="+h5.PrepayID) {
		t.Fatalf("H5 订单不正确: %+v", h5)
	}
	p = jsapiOrder(m, "N0001", now)
	p.Scene = SceneNative
	native, err := st.CreateOrder(p)
	wantNoError(t, err, "Native 下单")
	if native.TradeType != SceneNative || !strings.HasPrefix(native.CodeURL, "weixin://wxpay/bizpayurl?pr=") || native.PrepayID != "" {
		t.Fatalf("Native 订单不正确: %+v", native)
	}

	// 支付成功后产生一条 TRANSACTION.SUCCESS 通知，明文就是查单看到的交易。
	paid, err := st.SimulatePay(m.MchID, "NO0001", now.Add(time.Second))
	wantNoError(t, err, "支付")
	if paid.State != StateSuccess || paid.BankType != BankTypeOthers || paid.PaidOpenid != "oX" || len(emitted) != 1 {
		t.Fatalf("支付后的订单不正确: %+v，产生的通知 %v", paid, emitted)
	}
	ev, err := st.GetEvent(emitted[0])
	wantNoError(t, err, "读取通知")
	if ev.EventType != EventTransactionSuccess || ev.Summary != "支付成功" || ev.NotifyURL != "https://example.com/order/notify" {
		t.Fatalf("支付通知不正确: %+v", ev)
	}
	var notice Transaction
	if err := json.Unmarshal([]byte(ev.Plaintext), &notice); err != nil || notice.TransactionID != paid.TransactionID || notice.TradeState != StateSuccess {
		t.Fatalf("支付通知明文不正确: %s (%v)", ev.Plaintext, err)
	}

	// 已支付的订单：不能关闭，不能记支付失败，重复支付不会再产生通知。
	err = st.CloseOrder(m.MchID, "NO0001", now)
	wantGatewayError(t, err, 403, "TRADE_ERROR", "订单已支付")
	_, err = st.RecordPayFailure(m.MchID, "NO0001", "", now)
	wantGatewayError(t, err, 400, "ORDER_PAID", "")
	if _, err := st.SimulatePay(m.MchID, "NO0001", now); err != nil || len(emitted) != 1 {
		t.Fatalf("重复支付不应再产生通知: %v %v", err, emitted)
	}

	// 未支付的订单可以关闭；关单可重入；已关闭的订单不能支付。
	_, err = st.CreateOrder(jsapiOrder(m, "N0002", now))
	wantNoError(t, err, "下单")
	wantNoError(t, st.CloseOrder(m.MchID, "N0002", now), "关单")
	wantNoError(t, st.CloseOrder(m.MchID, "N0002", now), "重复关单")
	_, err = st.SimulatePay(m.MchID, "N0002", now)
	wantGatewayError(t, err, 400, "ORDER_CLOSED", "")
	err = st.CloseOrder(m.MchID, "NOPE", now)
	wantGatewayError(t, err, 404, "ORDER_NOT_EXIST", "订单不存在")
	_, err = st.GetOrder(m.MchID, "NOPE", false, now)
	wantGatewayError(t, err, 404, "ORDER_NOT_EXIST", "订单不存在")
}

func TestOrderExpiryAndPayFailure(t *testing.T) {
	st := newTestStore(t)
	m := newTestMerchant(t, st)
	var emitted []string
	st.SetEventSink(func(id string) { emitted = append(emitted, id) })
	now := time.Now()

	p := jsapiOrder(m, "E0001", now)
	p.TimeExpire = now.Add(time.Minute)
	_, err := st.CreateOrder(p)
	wantNoError(t, err, "下单")

	// 过了支付结束时间：不能再支付，但状态仍是未支付。
	_, err = st.SimulatePay(m.MchID, "E0001", now.Add(2*time.Minute))
	wantGatewayError(t, err, 400, "ORDER_CLOSED", "支付结束时间")
	o, err := st.GetOrder(m.MchID, "E0001", false, now.Add(2*time.Minute))
	wantNoError(t, err, "查单")
	if o.State != StateNotPay || !o.Expired(now.Add(2*time.Minute)) {
		t.Fatalf("过了支付结束时间的订单应保持未支付: %+v", o)
	}
	// 没过期时可以支付。
	o, err = st.SimulatePay(m.MchID, "E0001", now.Add(30*time.Second))
	wantNoError(t, err, "支付")
	if o.State != StateSuccess {
		t.Fatalf("支付失败: %+v", o)
	}

	// 用户支付失败：订单保持未支付、不产生通知，只记下失败次数与原因。
	o, err = st.RecordPayFailure(m.MchID, "E0002", "", now)
	wantGatewayError(t, err, 404, "ORDER_NOT_EXIST", "")
	_, err = st.CreateOrder(jsapiOrder(m, "E0002", now))
	wantNoError(t, err, "下单")
	o, err = st.RecordPayFailure(m.MchID, "E0002", "  余额不足  ", now)
	wantNoError(t, err, "支付失败")
	o, err = st.RecordPayFailure(m.MchID, "E0002", "", now)
	wantNoError(t, err, "支付失败")
	if o.State != StateNotPay || o.PayFailures != 2 || o.LastPayFailReason != DefaultPayFailReason || o.LastPayFailTime.IsZero() {
		t.Fatalf("支付失败后的订单不正确: %+v", o)
	}
	if len(emitted) != 1 {
		t.Fatalf("支付失败不应产生通知，实际 %v", emitted)
	}
	// 关闭后不能再记支付失败。
	wantNoError(t, st.CloseOrder(m.MchID, "E0002", now), "关单")
	_, err = st.RecordPayFailure(m.MchID, "E0002", "", now)
	wantGatewayError(t, err, 400, "ORDER_CLOSED", "")
}

// ---------- 退款 ----------

func TestRefundRules(t *testing.T) {
	st := newTestStore(t)
	m := newTestMerchant(t, st)
	other := newTestMerchant(t, st)
	now := time.Now()

	_, err := st.CreateOrder(jsapiOrder(m, "R0001", now))
	wantNoError(t, err, "下单")
	_, err = st.CreateRefund(RefundParams{MchID: m.MchID, OutTradeNo: "NOPE", OutRefundNo: "RF1", Total: 100, Refund: 1, Now: now})
	wantGatewayError(t, err, 404, "RESOURCE_NOT_EXISTS", "订单号不存在")
	_, err = st.CreateRefund(RefundParams{MchID: m.MchID, OutTradeNo: "R0001", OutRefundNo: "RF1", Total: 100, Refund: 1, Now: now})
	wantGatewayError(t, err, 400, "INVALID_REQUEST", "订单未支付")
	_, err = st.SimulatePay(m.MchID, "R0001", now)
	wantNoError(t, err, "支付")
	// 已支付的订单按微信支付订单号也能退。
	paid, _ := st.GetOrder(m.MchID, "R0001", false, now)
	_, err = st.CreateRefund(RefundParams{MchID: m.MchID, TransactionID: paid.TransactionID, OutRefundNo: "RF9", Total: 100, Refund: 1, Now: now})
	wantNoError(t, err, "按微信支付订单号退款")

	// 通知地址：申请退款时传的 > 商户平台上配置的退款回调地址 > 下单时的通知地址。
	_, err = st.UpdateMerchant(m.MchID, []byte(`{"refund_notify_url":"https://example.com/refund/configured"}`))
	wantNoError(t, err, "配置退款回调地址")
	r, err := st.CreateRefund(RefundParams{MchID: m.MchID, OutTradeNo: "R0001", OutRefundNo: "RF2", Total: 100, Refund: 1, Now: now})
	wantNoError(t, err, "退款")
	if r.NotifyURL != "https://example.com/refund/configured" {
		t.Fatalf("退款通知地址 = %q，期望使用商户平台配置的地址", r.NotifyURL)
	}
	r, err = st.CreateRefund(RefundParams{MchID: m.MchID, OutTradeNo: "R0001", OutRefundNo: "RF3",
		NotifyURL: "https://example.com/refund/request", FundsAccount: "AVAILABLE", Total: 100, Refund: 20, Now: now})
	wantNoError(t, err, "退款")
	if r.NotifyURL != "https://example.com/refund/request" || r.FundsAccount != "AVAILABLE" {
		t.Fatalf("退款单不正确: %+v", r)
	}
	// 应答里的必返字段。
	if r.Status != RefundSuccess || r.Channel != "ORIGINAL" || r.UserReceivedAccount != "支付用户零钱" || r.SuccessTime.IsZero() {
		t.Fatalf("退款成功的退款单不正确: %+v", r)
	}
	if a := r.Amount; a.Total != 100 || a.Refund != 20 || a.PayerTotal != 100 || a.PayerRefund != 20 || a.Currency != "CNY" {
		t.Fatalf("退款金额不正确: %+v", a)
	}
	// 没有配置退款回调地址的商户，退款通知发到下单时的通知地址。
	_, err = st.CreateOrder(jsapiOrder(other, "R0002", now))
	wantNoError(t, err, "下单")
	_, err = st.SimulatePay(other.MchID, "R0002", now)
	wantNoError(t, err, "支付")
	r, err = st.CreateRefund(RefundParams{MchID: other.MchID, OutTradeNo: "R0002", OutRefundNo: "RF1", Total: 100, Refund: 1, Now: now})
	wantNoError(t, err, "退款")
	if r.NotifyURL != "https://example.com/order/notify" || r.FundsAccount != FundsAccountUnsettled {
		t.Fatalf("退款单不正确: %+v", r)
	}
}

func TestRefundAmountsAndStatus(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.ApplySettings([]byte(`{"refund_result":"ABNORMAL"}`)); err != nil {
		t.Fatalf("设置退款结果: %v", err)
	}
	m := newTestMerchant(t, st)
	now := time.Now()
	_, err := st.CreateOrder(jsapiOrder(m, "R0001", now))
	wantNoError(t, err, "下单")
	_, err = st.SimulatePay(m.MchID, "R0001", now)
	wantNoError(t, err, "支付")

	create := func(no string, refund int64) (*Refund, *Error) {
		return st.CreateRefund(RefundParams{MchID: m.MchID, OutTradeNo: "R0001", OutRefundNo: no, Total: 100, Refund: refund, Now: now})
	}
	_, err = create("RF1", 0)
	wantGatewayError(t, err, 400, "PARAM_ERROR", "必须大于0")
	_, err = create("RF1", 101)
	wantGatewayError(t, err, 400, "PARAM_ERROR", "不能大于订单金额")
	_, err = st.CreateRefund(RefundParams{MchID: m.MchID, OutTradeNo: "R0001", OutRefundNo: "RF1", Total: 99, Refund: 1, Now: now})
	wantGatewayError(t, err, 400, "PARAM_ERROR", "与订单金额不一致")

	// 异常退款占用金额；关闭后金额释放，可以重新退。
	r, err := create("RF1", 100)
	wantNoError(t, err, "退款")
	if r.Status != RefundAbnormal || !r.SuccessTime.IsZero() || r.UserReceivedAccount != "" {
		t.Fatalf("异常退款单不正确: %+v", r)
	}
	_, err = create("RF2", 1)
	wantGatewayError(t, err, 400, "INVALID_REQUEST", "超过订单可退款金额")
	// 同一退款单号、相同参数是幂等的；换了金额就是重复单号。
	again, err := create("RF1", 100)
	wantNoError(t, err, "重复申请")
	if again.RefundID != r.RefundID {
		t.Fatal("同一退款单号重复申请应返回同一笔退款")
	}
	_, err = create("RF1", 99)
	wantGatewayError(t, err, 400, "INVALID_REQUEST", "201 商户退款单号重复")
	if refunded, held := st.RefundSummary(m.MchID, "R0001"); refunded != 0 || held != 100 {
		t.Fatalf("异常退款应占用全部金额: refunded=%d held=%d", refunded, held)
	}

	r, err = st.RefundClose(m.MchID, "RF1", now)
	wantNoError(t, err, "关闭退款")
	if r.Status != RefundClosed {
		t.Fatalf("退款单应已关闭: %+v", r)
	}
	// 已完结的退款单不能再变更。
	_, err = st.RefundSucceed(m.MchID, "RF1", now)
	wantGatewayError(t, err, 400, "STATE_ERROR", "已完结")
	_, err = st.RefundSucceed(m.MchID, "NOPE", now)
	wantGatewayError(t, err, 404, "RESOURCE_NOT_EXISTS", "退款单不存在")

	// 部分退款：退 30 后订单仍是 SUCCESS（转入退款以是否有成功退款为准），退满 100 后变为 REFUND。
	r, err = create("RF3", 30)
	wantNoError(t, err, "退款")
	r, err = st.RefundSucceed(m.MchID, "RF3", now)
	wantNoError(t, err, "退款成功")
	o, _ := st.GetOrder(m.MchID, "R0001", false, now)
	if o.State != StateRefund {
		t.Fatalf("有成功退款后订单状态应为 REFUND: %+v", o)
	}
	if refunded, held := st.RefundSummary(m.MchID, "R0001"); refunded != 30 || held != 0 {
		t.Fatalf("已退 30: refunded=%d held=%d", refunded, held)
	}
	_, err = create("RF4", 71)
	wantGatewayError(t, err, 400, "INVALID_REQUEST", "超过订单可退款金额")
	r, err = create("RF4", 70)
	wantNoError(t, err, "退款")
	r, err = st.RefundSucceed(m.MchID, "RF4", now)
	wantNoError(t, err, "退款成功")
	if refunded, _ := st.RefundSummary(m.MchID, "R0001"); refunded != 100 {
		t.Fatalf("应已退满 100: %d", refunded)
	}
	_, err = create("RF5", 1)
	wantGatewayError(t, err, 400, "INVALID_REQUEST", "超过订单可退款金额")
	// RF1（已关闭）、RF3、RF4；申请失败的 RF2 不占退款单号。
	if list := st.ListRefunds(m.MchID, "R0001"); len(list) != 3 {
		t.Fatalf("订单下应有 3 笔退款单，实际 %d", len(list))
	}
}

// ---------- 回调通知 ----------

func TestRetrySchedule(t *testing.T) {
	st := newTestStore(t)
	// 与官方文档一致：15s/15s/30s/3m/10m/20m/30m/30m/30m/60m/3h/3h/3h/6h/6h。
	want := []time.Duration{
		15 * time.Second, 15 * time.Second, 30 * time.Second, 3 * time.Minute, 10 * time.Minute,
		20 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute, 60 * time.Minute,
		3 * time.Hour, 3 * time.Hour, 3 * time.Hour, 6 * time.Hour, 6 * time.Hour,
	}
	if len(RetryIntervals) != len(want) {
		t.Fatalf("重试间隔应有 %d 档，实际 %d", len(want), len(RetryIntervals))
	}
	st.mu.Lock()
	for i, d := range want {
		if got := st.retryDelayLocked(i + 1); got != d {
			t.Errorf("第 %d 次失败后的等待 = %v，期望 %v", i+1, got, d)
		}
	}
	// 超出档位后保持最后一档；加速倍数把等待按比例缩短，但不短于 20 毫秒。
	if st.retryDelayLocked(len(want)+3) != 6*time.Hour {
		t.Errorf("超出档位后应保持 6h")
	}
	st.mu.Unlock()
	if _, err := st.ApplySettings([]byte(`{"callback_retry_speedup":1000}`)); err != nil {
		t.Fatalf("加速失败: %v", err)
	}
	st.mu.Lock()
	if st.retryDelayLocked(1) != 20*time.Millisecond || st.retryDelayLocked(4) != 180*time.Millisecond {
		t.Errorf("加速后的等待 = %v / %v，期望 20ms / 180ms", st.retryDelayLocked(1), st.retryDelayLocked(4))
	}
	st.mu.Unlock()

	// 首次投递加上 15 次重试，全部失败后放弃；应答成功后不再重试。
	m := newTestMerchant(t, st)
	var sinked []string
	st.SetEventSink(func(id string) { sinked = append(sinked, id) })
	now := time.Now()
	_, err := st.CreateOrder(jsapiOrder(m, "EV0001", now))
	wantNoError(t, err, "下单")
	_, err = st.SimulatePay(m.MchID, "EV0001", now)
	wantNoError(t, err, "支付")
	if len(sinked) != 1 {
		t.Fatalf("应产生 1 条通知: %v", sinked)
	}
	id := sinked[0]
	for i := 1; i <= len(want); i++ {
		if more := st.RecordAttempt(id, Attempt{Seq: i, Time: now, Error: "connection refused"}); !more {
			t.Fatalf("第 %d 次失败后应继续重试", i)
		}
	}
	if more := st.RecordAttempt(id, Attempt{Seq: 16, Time: now, Error: "connection refused"}); more {
		t.Fatal("重试次数用完后应放弃")
	}
	ev, err := st.GetEvent(id)
	wantNoError(t, err, "读取通知")
	if ev.Status != EventExhausted || len(ev.Attempts) != 16 || !ev.NextRetryAt.IsZero() {
		t.Fatalf("通知状态不正确: %+v", ev)
	}
	// 放弃后可以重发，这次应答成功。
	_, err = st.Resend(id, false)
	wantNoError(t, err, "重发")
	if more := st.RecordAttempt(id, Attempt{Seq: 17, Time: now, Accepted: true}); more {
		t.Fatal("应答成功后不应再重试")
	}
	ev, _ = st.GetEvent(id)
	if ev.Status != EventSucceeded || len(ev.Attempts) != 17 {
		t.Fatalf("通知状态不正确: %+v", ev)
	}
	if ids := st.PendingEvents(); len(ids) != 0 {
		t.Fatalf("已送达的通知不应再待投递: %v", ids)
	}
}

func TestSignatureProbeEvent(t *testing.T) {
	st := newTestStore(t)
	m := newTestMerchant(t, st)
	now := time.Now()
	_, err := st.CreateOrder(jsapiOrder(m, "EV0001", now))
	wantNoError(t, err, "下单")
	_, err = st.SimulatePay(m.MchID, "EV0001", now)
	wantNoError(t, err, "支付")
	list := st.ListEvents(EventFilter{MchID: m.MchID})
	if len(list) != 1 {
		t.Fatalf("应有 1 条通知: %+v", list)
	}
	id := list[0].ID

	// 标记签名探测后，下一次投递带错误签名，再下一次恢复正常。
	_, err = st.Resend(id, true)
	wantNoError(t, err, "重发")
	d, ok := st.PrepareDelivery(id)
	if !ok || !d.Probe || len(d.Body) == 0 || d.EventType != EventTransactionSuccess {
		t.Fatalf("下一次投递应是签名探测: %+v", d)
	}
	// 投递出去的信封是正常的通知，只是签名是错的。
	var envelope struct {
		ID        string `json:"id"`
		EventType string `json:"event_type"`
		Resource  struct {
			AssociatedData string `json:"associated_data"`
			Nonce          string `json:"nonce"`
			Ciphertext     string `json:"ciphertext"`
		} `json:"resource"`
	}
	if err := json.Unmarshal(d.Body, &envelope); err != nil || envelope.ID != id || envelope.EventType != EventTransactionSuccess {
		t.Fatalf("通知信封不正确: %s (%v)", d.Body, err)
	}
	plain, decErr := DecryptAES256GCM(m.APIv3Key, envelope.Resource.AssociatedData, envelope.Resource.Nonce, envelope.Resource.Ciphertext)
	if decErr != nil || !strings.Contains(plain, `"out_trade_no":"EV0001"`) {
		t.Fatalf("通知明文不正确: %q (%v)", plain, decErr)
	}
	if d2, _ := st.PrepareDelivery(id); d2.Probe {
		t.Fatal("签名探测只作用于一次投递")
	}

	// 商户对探测通知应答失败：继续重试，不记为未验签。
	if !st.RecordAttempt(id, Attempt{Seq: 1, Time: now, Probe: true, StatusCode: 401}) {
		t.Fatal("探测被拒绝后应继续重试")
	}
	if ev, _ := st.GetEvent(id); ev.ProbeAccepted || ev.Status != EventFailed {
		t.Fatalf("探测被拒绝后不应记为未验签: %+v", ev)
	}
	// 商户对探测通知也应答成功：说明没有验签，记下来并视为送达。
	if st.RecordAttempt(id, Attempt{Seq: 2, Time: now, Probe: true, Accepted: true}) {
		t.Fatal("探测被接受后不应再重试")
	}
	if ev, _ := st.GetEvent(id); !ev.ProbeAccepted || ev.Status != EventSucceeded || !ev.Attempts[1].Probe || len(ev.Attempts) != 2 {
		t.Fatalf("应记下商户未验签: %+v", ev)
	}
	if _, err := st.Resend("EV-NOPE", false); err == nil {
		t.Fatal("重发不存在的通知应报错")
	}
}

// ---------- 验签 ----------

func TestAuthenticate(t *testing.T) {
	st := newTestStore(t)
	m := newTestMerchant(t, st)
	key, err := ParsePrivateKeyPEM([]byte(m.PrivateKeyPEM))
	if err != nil {
		t.Fatalf("解析私钥失败: %v", err)
	}
	now := time.Now()
	body := []byte(`{"mchid":"` + m.MchID + `"}`)
	path := "/v3/pay/transactions/jsapi"

	sign := func(ts string) AuthInfo {
		t.Helper()
		nonce := NewNonce(32)
		message := "POST\n" + path + "\n" + ts + "\n" + nonce + "\n" + string(body) + "\n"
		signature, err := SignSHA256WithRSA(key, message)
		if err != nil {
			t.Fatalf("签名失败: %v", err)
		}
		return AuthInfo{MchID: m.MchID, Nonce: nonce, Signature: signature, Timestamp: ts, SerialNo: m.SerialNo}
	}
	check := func(a AuthInfo, at time.Time) (*Merchant, string, *Error) {
		return st.Authenticate(a, "POST", path, body, at)
	}

	_, state, aerr := check(sign(strconv.FormatInt(now.Unix(), 10)), now)
	if err != nil || state != SignVerified {
		t.Fatalf("正确的签名应通过: state=%s err=%v", state, aerr)
	}
	// 时间戳与服务器时间相差不足 5 分钟可以通过，达到 5 分钟不行。
	for ts, ok := range map[int64]bool{299: true, 300: false, -299: true, -300: false} {
		at := now.Add(time.Duration(ts) * time.Second)
		_, _, err := check(sign(strconv.FormatInt(at.Unix(), 10)), now)
		if (err == nil) != ok {
			t.Fatalf("时间戳偏差 %d 秒: 通过=%v，期望 %v (%v)", ts, aerr == nil, ok, aerr)
		}
	}
	_, _, aerr = check(sign("not-a-number"), now)
	wantGatewayError(t, aerr, 401, "SIGN_ERROR", "时间戳")
	// 商户证书序列号与登记的不符；报文被改动则验签失败。
	a := sign(strconv.FormatInt(now.Unix(), 10))
	a.SerialNo = strings.Repeat("F", 40)
	_, state, aerr = check(a, now)
	if state != SignFailed {
		t.Fatalf("序列号不符时验签状态 = %s", state)
	}
	wantGatewayError(t, aerr, 401, "SIGN_ERROR", "商户证书序列号有误")
	a = sign(strconv.FormatInt(now.Unix(), 10))
	body = append(body, ' ')
	_, _, aerr = check(a, now)
	wantGatewayError(t, aerr, 401, "SIGN_ERROR", "签名错误")
	body = body[:len(body)-1]

	// 登记了公钥的商户必须验签；没登记的商户在宽松模式下自动登记并跳过验签，在严格模式下拒绝。
	_, state, aerr = check(AuthInfo{MchID: "1900009999", Timestamp: strconv.FormatInt(now.Unix(), 10)}, now)
	if err != nil || state != SignSkipped {
		t.Fatalf("宽松模式下未登记的商户应自动登记: state=%s err=%v", state, aerr)
	}
	if st.Settings().StrictSign {
		t.Fatal("默认应是宽松模式")
	}
	if _, err := st.ApplySettings([]byte(`{"strict_sign":true}`)); err != nil {
		t.Fatalf("开启严格模式失败: %v", err)
	}
	_, state, aerr = check(AuthInfo{MchID: "1900009998"}, now)
	if state != SignNone {
		t.Fatalf("严格模式下未登记商户的验签状态 = %s", state)
	}
	wantGatewayError(t, aerr, 401, "SIGN_ERROR", "未在模拟器登记")
	_, state, aerr = check(AuthInfo{MchID: "1900009999", Timestamp: strconv.FormatInt(now.Unix(), 10)}, now)
	wantGatewayError(t, aerr, 401, "SIGN_ERROR", "未登记 API 证书")
}

// ---------- 设置 ----------

func TestApplySettings(t *testing.T) {
	st := newTestStore(t)
	// 只覆盖 JSON 里出现的字段。
	got, err := st.ApplySettings([]byte(`{"auto_pay":true,"fee_rate":0.38}`))
	if err != nil {
		t.Fatalf("更新设置失败: %v", err)
	}
	if !got.AutoPay || got.FeeRate != 0.38 || got.AutoPayDelayMS != DefaultSettings().AutoPayDelayMS || got.PlatformMode != ModeCert {
		t.Fatalf("设置不正确: %+v", got)
	}
	for raw, want := range map[string]string{
		`{"auto-pay":true}`:            "未知的设置项",
		`{"platform_mode":"nope"}`:     "platform_mode",
		`{"refund_result":"NOPE"}`:     "refund_result",
		`{"fee_rate":101}`:             "fee_rate",
		`{"callback_max_retries":16}`:  "callback_max_retries",
		`{"callback_retry_speedup":0}`: "callback_retry_speedup",
		`{not json`:                    "解析失败",
	} {
		_, err := st.ApplySettings([]byte(raw))
		if err == nil || err.Status != 400 || !strings.Contains(err.Message, want) {
			t.Errorf("%s 应被拒绝（%s），实际 %v", raw, want, err)
		}
	}
	// 被拒绝的设置不会生效。
	if cur := st.Settings(); !cur.AutoPay || cur.PlatformMode != ModeCert || cur.FeeRate != 0.38 {
		t.Fatalf("非法设置不应生效: %+v", cur)
	}
	// 每个设置项都能通过 JSON 键设置。
	for _, key := range []string{"platform_mode", "strict_sign", "default_apiv3_key", "auto_pay", "auto_pay_delay_ms",
		"refund_result", "callback_retry_speedup", "callback_max_retries", "callback_timeout_ms", "latency_ms",
		"mock_openid", "strict_notify_url", "public_base_url", "fee_rate"} {
		if unknown := unknownSettingKeys([]byte(fmt.Sprintf(`{%q:0}`, key))); len(unknown) != 0 {
			t.Errorf("设置项 %q 被当成未知项: %v", key, unknown)
		}
	}
	if unknown := unknownSettingKeys([]byte(`{"auto_pay":true,"nope":1,"zzz":2}`)); len(unknown) != 2 || unknown[0] != "nope" || unknown[1] != "zzz" {
		t.Fatalf("未知设置项 = %v", unknown)
	}
	// 默认设置自身必须合法，默认的回调重试次数等于重试档数。
	def := DefaultSettings()
	if err := def.Validate(); err != nil || def.CallbackMaxRetries != len(RetryIntervals) {
		t.Fatalf("默认设置不合法: %v", err)
	}
}

// ---------- 商户 ----------

func TestMerchants(t *testing.T) {
	st := newTestStore(t)
	key, _ := GenerateRSAKey()
	m, err := st.UpsertMerchant(MerchantParams{MchID: " 1900000001 ", APIv3Key: strings.Repeat("k", 32),
		AppIDs: []string{"wx1"}, PublicKey: EncodePublicKeyPEM(&key.PublicKey), RefundNotifyURL: " https://example.com/r "})
	if err != nil {
		t.Fatalf("登记商户失败: %v", err)
	}
	if m.MchID != "1900000001" || m.Label != m.MchID || !m.CanVerify() || m.PrivateKeyPEM != "" || m.RefundNotifyURL != "https://example.com/r" {
		t.Fatalf("登记的商户不正确: %+v", m)
	}
	_, err = st.UpsertMerchant(MerchantParams{MchID: ""})
	wantGatewayError(t, err, 400, "PARAM_ERROR", "mchid")
	_, err = st.UpsertMerchant(MerchantParams{MchID: "1900000002", APIv3Key: "short"})
	wantGatewayError(t, err, 400, "PARAM_ERROR", "32 字节")
	_, err = st.UpsertMerchant(MerchantParams{MchID: "1900000002", PublicKey: "not pem"})
	wantGatewayError(t, err, 400, "PARAM_ERROR", "公钥")

	// 登记了 appid 的商户，用没绑定的 appid 下单会被拒绝。
	if _, err := st.CreateOrder(jsapiOrder(m, "M0001", time.Now())); err != nil {
		t.Fatalf("用绑定的 appid 下单失败: %v", err)
	}
	p := jsapiOrder(m, "M0002", time.Now())
	p.AppID = "wx-other"
	_, err = st.CreateOrder(p)
	wantGatewayError(t, err, 400, "APPID_MCHID_NOT_MATCH", "AppID和mch_id不匹配")

	// 补丁更新只改动出现的字段，并保留私钥与证书。
	generated, err := st.GenerateMerchant(GenerateMerchantParams{MchID: "1900000003", Label: "测试"})
	wantNoError(t, err, "生成商户")
	originAppID := generated.AppIDs[0]
	updated, err := st.UpdateMerchant(generated.MchID, []byte(`{"label":"新名字","appids":["wx9"],"apiv3_key":"`+strings.Repeat("j", 32)+`"}`))
	wantNoError(t, err, "更新商户")
	if updated.Label != "新名字" || len(updated.AppIDs) != 1 || updated.APIv3Key != strings.Repeat("j", 32) ||
		updated.PrivateKeyPEM != "" || updated.CertificatePEM != generated.CertificatePEM || !updated.CanVerify() {
		t.Fatalf("更新后的商户不正确: label=%q appids=%v apiv3_key 长度=%d canVerify=%v 证书未变=%v",
			updated.Label, updated.AppIDs, len(updated.APIv3Key), updated.CanVerify(), updated.CertificatePEM == generated.CertificatePEM)
	}
	// 补丁里的 appids 也可以写成逗号分隔的字符串（控制台表单提交的就是这种），空字符串表示清空。
	updated, err = st.UpdateMerchant(generated.MchID, []byte(`{"appids":"wx11, wx12"}`))
	wantNoError(t, err, "用字符串更新 appids")
	if len(updated.AppIDs) != 2 || updated.AppIDs[0] != "wx11" || updated.AppIDs[1] != "wx12" || updated.Label != "新名字" {
		t.Fatalf("字符串形式的 appids 解析不正确: %v label=%q", updated.AppIDs, updated.Label)
	}
	updated, err = st.UpdateMerchant(generated.MchID, []byte(`{"appids":""}`))
	wantNoError(t, err, "清空 appids")
	if len(updated.AppIDs) != 0 {
		t.Fatalf("空字符串应清空 appids: %v", updated.AppIDs)
	}
	_, err = st.UpdateMerchant(generated.MchID, []byte(`{"appids":["wx9"]}`))
	wantNoError(t, err, "恢复 appids")
	_, err = st.UpdateMerchant(generated.MchID, []byte(`{"appids":123}`))
	wantGatewayError(t, err, 400, "PARAM_ERROR", "appids")
	// 更新不能顺带改掉此前返回出去的商户对象（appids 不能与旧对象共用底层数组）。
	if generated.AppIDs[0] != originAppID {
		t.Fatalf("更新商户不应改动此前返回的对象: %v", generated.AppIDs)
	}
	// 更新不会丢失生成的私钥；私钥只在「查看口令」里返回。
	secret, err := st.MerchantSecret(generated.MchID)
	wantNoError(t, err, "取私钥")
	if secret.PrivateKeyPEM != generated.PrivateKeyPEM {
		t.Fatal("生成的商户口令应能取回私钥")
	}
	_, err = st.UpdateMerchant("190000404", []byte(`{}`))
	wantGatewayError(t, err, 404, "RESOURCE_NOT_EXISTS", "商户不存在")
	_, err = st.GenerateMerchant(GenerateMerchantParams{MchID: generated.MchID})
	wantGatewayError(t, err, 400, "PARAM_ERROR", "已存在")

	if list := st.ListMerchants(); len(list) != 2 || list[0].MchID != "1900000001" || list[0].PrivateKeyPEM != "" || list[1].MchID != generated.MchID {
		t.Fatalf("商户列表不正确: %+v", list)
	}
	// 删除商户后，它的历史订单仍然保留。
	current, err := st.GetMerchant(generated.MchID)
	wantNoError(t, err, "取更新后的商户")
	_, err = st.CreateOrder(jsapiOrder(current, "G0001", time.Now()))
	wantNoError(t, err, "下单")
	wantNoError(t, st.DeleteMerchant(generated.MchID), "删除商户")
	if o, err := st.GetOrder(generated.MchID, "G0001", false, time.Now()); err != nil || o.MchID != generated.MchID {
		t.Fatalf("删除商户后订单应保留: %v", err)
	}
	wantGatewayError(t, st.DeleteMerchant(generated.MchID), 404, "RESOURCE_NOT_EXISTS", "商户不存在")

	// 清空只动业务数据。
	st.Reset()
	if stats := st.Stats(); stats.Orders != 0 || stats.Merchants != 1 {
		t.Fatalf("清空后的统计不正确: %+v", stats)
	}
}

// ---------- 账单 ----------

func TestEscapeBillField(t *testing.T) {
	source := "a,b'c\"d\\e`f\n\r\t\ue000\x1a"
	want := map[bool]string{
		false: "a\\ b\\'c\\\"d\\\\e\\`f\\n\\r\\t\\ \x1a",
		true:  "a\\ b'c\\\"d\\\\e\\140f\\n\\r\\t\\ \x1a",
	}
	for refundRow, want := range want {
		if got := escapeBillField(source, refundRow); got != want {
			t.Errorf("退款行=%v:\n得到 %q\n期望 %q", refundRow, got, want)
		}
	}
	if got := escapeBillField("普通文字 123", false); got != "普通文字 123" {
		t.Errorf("不含特殊字符时不应改变: %q", got)
	}
}

func sha1Of(b []byte) string {
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:])
}

// billCells 拆开账单的一行，并去掉每个字段前的反引号。
func billCells(line string) []string {
	cells := strings.Split(line, ",")
	for i := range cells {
		cells[i] = strings.TrimPrefix(cells[i], "`")
	}
	return cells
}

func TestTradeBill(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.ApplySettings([]byte(`{"refund_result":"ABNORMAL"}`)); err != nil {
		t.Fatalf("设置退款结果: %v", err)
	}
	m := newTestMerchant(t, st)
	other := newTestMerchant(t, st)
	// 固定在中午，避免用例在零点前后运行时落到不同的日期。
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, cstZone)

	p := jsapiOrder(m, "B0001", now.Add(-time.Hour))
	p.Description, p.Attach, p.DeviceID = `可乐,330ml "冰镇"`, `备注'一`, "收银,台"
	_, err := st.CreateOrder(p)
	wantNoError(t, err, "下单")
	_, err = st.SimulatePay(m.MchID, "B0001", now.Add(-50*time.Minute))
	wantNoError(t, err, "支付")
	paid, err := st.GetOrder(m.MchID, "B0001", false, now)
	wantNoError(t, err, "查单")
	// 第二天支付的订单不会出现在今天的账单里。
	_, err = st.CreateOrder(jsapiOrder(m, "B0002", now.Add(-time.Hour)))
	wantNoError(t, err, "下单")
	_, err = st.SimulatePay(m.MchID, "B0002", now.Add(24*time.Hour))
	wantNoError(t, err, "支付")
	r, err := st.CreateRefund(RefundParams{MchID: m.MchID, OutTradeNo: "B0001", OutRefundNo: "RF1",
		Total: 100, Refund: 100, Now: now.Add(-40 * time.Minute)})
	wantNoError(t, err, "退款")

	billDate := now.Format("2006-01-02")
	info, err := st.TradeBill(billDate, BillTypeAll, "", m.MchID, "http://127.0.0.1:9101", now)
	wantNoError(t, err, "申请账单")
	if info.HashType != "SHA1" {
		t.Fatalf("hash_type = %q", info.HashType)
	}
	u, parseErr := url.Parse(info.DownloadURL)
	if parseErr != nil || u.Path != "/v3/billdownload/file" || len(u.Query().Get("token")) != 64 {
		t.Fatalf("download_url 不正确: %s (%v)", info.DownloadURL, parseErr)
	}
	token := u.Query().Get("token")

	dl, status := st.BillDownload(token, m.MchID, now)
	if status != BillStatusOK || dl.GZIP {
		t.Fatalf("下载账单: status=%s gzip=%v", status, dl.GZIP)
	}
	plain := string(dl.Content)
	if sum := sha1Of(dl.Content); sum != info.HashValue {
		t.Fatalf("hash_value = %s，文件摘要 = %s", info.HashValue, sum)
	}
	lines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
	// ALL 类型：明细表头、支付记录、退款记录、汇总表头、汇总数据。
	if len(lines) != 5 {
		t.Fatalf("账单应有 5 行，实际 %d 行:\n%s", len(lines), plain)
	}
	if lines[0] != strings.Join(billDetailHeader(BillTypeAll), ",") {
		t.Fatalf("明细表头不正确: %s", lines[0])
	}
	// 商户自定义字段里的逗号、引号等被转义，不会破坏列结构；行尾的空字段也带着反引号。
	// 退款类型、退款状态这两个空字段各只有一个反引号。
	empty := "\x60"
	wantOrderRow := "`2026-12-11 11:10:00,`" + m.AppIDs[0] + ",`" + m.MchID + ",`0,`收银\\ 台,`" + paid.TransactionID +
		",`B0001,`oX,`JSAPI,`SUCCESS,`OTHERS,`CNY,`1.00,`0.00,`0,`0,`0.00,`0.00," + empty + "," + empty + "," +
		"`可乐\\ 330ml \\\"冰镇\\\",`备注\\'一,`0.00600,`0.60%,`1.00,`0.00,`"
	if lines[1] != wantOrderRow {
		t.Fatalf("支付记录不正确:\n得到 %s\n期望 %s", lines[1], wantOrderRow)
	}
	if cells := billCells(lines[1]); len(cells) != 27 || cells[14] != "0" || cells[15] != "0" || cells[18] != "" || cells[19] != "" {
		t.Fatalf("支付记录应有 27 列: %q", cells)
	}
	// 退款记录的交易时间是发起退款的时间；退款异常在账单里写作 CHANGE；订单金额填 0.00。
	wantRefundRow := "`2026-12-11 11:20:00,`" + m.AppIDs[0] + ",`" + m.MchID + ",`0,`收银\\ 台,`" + paid.TransactionID +
		",`B0001,`oX,`JSAPI,`REFUND,`OTHERS,`CNY,`0.00,`0.00,`" + r.RefundID + ",`RF1,`1.00,`0.00,`ORIGINAL,`CHANGE," +
		"`可乐\\ 330ml \\\"冰镇\\\",`备注'一,`-0.00600,`0.60%,`0.00,`1.00,`"
	if lines[2] != wantRefundRow {
		t.Fatalf("退款记录不正确:\n得到 %s\n期望 %s", lines[2], wantRefundRow)
	}
	if lines[3] != strings.Join(billSummaryHeader(BillTypeAll), ",") {
		t.Fatalf("汇总表头不正确: %s", lines[3])
	}
	if lines[4] != "`2,`1.00,`1.00,`0.00,`0.00000,`1.00,`1.00" {
		t.Fatalf("汇总数据不正确: %s", lines[4])
	}

	// REFUND 类型多出退款申请时间与退款成功时间；退款还没成功，成功时间为空。
	_, err = st.TradeBill(billDate, BillTypeRefund, "", m.MchID, "http://127.0.0.1:9101", now)
	wantNoError(t, err, "申请 REFUND 账单")
	dl, _ = st.BillDownload(tokenOf(t, st, billDate, BillTypeRefund, "", m.MchID, now), m.MchID, now)
	refundLines := strings.Split(strings.TrimSuffix(string(dl.Content), "\n"), "\n")
	if len(refundLines) != 4 || len(billCells(refundLines[0])) != 29 {
		t.Fatalf("REFUND 账单不正确:\n%s", dl.Content)
	}
	cells := billCells(refundLines[1])
	// 第 15、16 列是退款申请时间与退款成功时间。
	if len(cells) != 29 || cells[14] != "2026-12-11 11:20:00" || cells[15] != "" || cells[17] != "RF1" || cells[21] != "CHANGE" {
		t.Fatalf("REFUND 账单的退款记录不正确: %q", cells)
	}
	// 关闭这笔退款后它不再出账，当天的退款账单也就不存在了。
	_, err = st.RefundClose(m.MchID, "RF1", now)
	wantNoError(t, err, "关闭退款")
	_, err = st.TradeBill(billDate, BillTypeRefund, "", m.MchID, "http://127.0.0.1:9101", now)
	wantGatewayError(t, err, 400, "NO_STATEMENT_EXIST", "账单文件不存在")

	// 下载地址 5 分钟内有效，只能被申请账单的商户使用。
	if _, status := st.BillDownload("nope", m.MchID, now); status != BillStatusInvalid {
		t.Fatalf("无效的 token: %s", status)
	}
	if _, status := st.BillDownload(token, other.MchID, now); status != BillStatusNoAuth {
		t.Fatalf("换了商户下载: %s", status)
	}
	if _, status := st.BillDownload(token, m.MchID, now.Add(billTokenTTL)); status != BillStatusOK {
		t.Fatalf("有效期内下载: %s", status)
	}
	if _, status := st.BillDownload(token, m.MchID, now.Add(billTokenTTL+time.Second)); status != BillStatusInvalid {
		t.Fatalf("过了有效期下载: %s", status)
	}

	// tar_type=GZIP：下载到的是压缩后的账单，hash_value 仍是压缩前文本的摘要。
	gzInfo, err := st.TradeBill(billDate, BillTypeAll, "GZIP", m.MchID, "http://127.0.0.1:9101", now)
	wantNoError(t, err, "申请 GZIP 账单")
	dl, status = st.BillDownload(tokenOf(t, st, billDate, BillTypeAll, "GZIP", m.MchID, now), m.MchID, now)
	if status != BillStatusOK || !dl.GZIP || sha1Of(dl.Content) == gzInfo.HashValue {
		t.Fatalf("GZIP 账单应是压缩后的内容: status=%s gzip=%v", status, dl.GZIP)
	}
	zr, gzErr := gzip.NewReader(bytes.NewReader(dl.Content))
	if gzErr != nil {
		t.Fatalf("解压失败: %v", gzErr)
	}
	got, readErr := io.ReadAll(zr)
	if readErr != nil || sha1Of(got) != gzInfo.HashValue {
		t.Fatalf("解压后的账单不正确: %v", readErr)
	}
	// 退款已关闭，这时账单里只剩 1 条支付记录。
	gzLines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if len(gzLines) != 4 || gzLines[0] != lines[0] || gzLines[3] != "`1,`1.00,`0.00,`0.00,`0.00600,`1.00,`0.00" {
		t.Fatalf("GZIP 账单解压后不正确:\n%s", got)
	}

	// 只能申请三个月内的账单；没有交易的日期返回 NO_STATEMENT_EXIST。
	_, err = st.TradeBill("20261211", BillTypeAll, "", m.MchID, "http://127.0.0.1:9101", now)
	wantGatewayError(t, err, 400, "PARAM_ERROR", "格式不正确")
	if err.Detail == nil || err.Detail.Field != "bill_date" || err.Detail.Location != "query" {
		t.Fatalf("参数错误应指出是哪个参数: %+v", err.Detail)
	}
	_, err = st.TradeBill("2026-09-10", BillTypeAll, "", m.MchID, "http://127.0.0.1:9101", now)
	wantGatewayError(t, err, 400, "PARAM_ERROR", "三个月")
	_, err = st.TradeBill("2026-09-11", BillTypeAll, "", m.MchID, "http://127.0.0.1:9101", now)
	wantGatewayError(t, err, 400, "NO_STATEMENT_EXIST", "账单文件不存在")
	// 第二天支付的那笔订单出现在第二天的账单里；再往后的日期没有交易。
	tomorrow := now.AddDate(0, 0, 1).Format("2006-01-02")
	dl, status = st.BillDownload(tokenOf(t, st, tomorrow, BillTypeAll, "", m.MchID, now.AddDate(0, 0, 1)), m.MchID, now.AddDate(0, 0, 1))
	if status != BillStatusOK || !strings.Contains(string(dl.Content), "`B0002,") || strings.Contains(string(dl.Content), "`B0001,") {
		t.Fatalf("第二天的账单应只有 B0002:\n%s", dl.Content)
	}
	_, err = st.TradeBill(now.AddDate(0, 0, 2).Format("2006-01-02"), BillTypeAll, "", m.MchID, "http://127.0.0.1:9101", now)
	wantGatewayError(t, err, 400, "NO_STATEMENT_EXIST", "账单文件不存在")
	_, err = st.TradeBill(billDate, BillTypeAll, "", other.MchID, "http://127.0.0.1:9101", now)
	wantGatewayError(t, err, 400, "NO_STATEMENT_EXIST", "账单文件不存在")
	_, err = st.TradeBill(billDate, "X", "", m.MchID, "http://127.0.0.1:9101", now)
	wantGatewayError(t, err, 400, "PARAM_ERROR", "bill_type")
	_, err = st.TradeBill(billDate, BillTypeAll, "ZIP", m.MchID, "http://127.0.0.1:9101", now)
	wantGatewayError(t, err, 400, "PARAM_ERROR", "tar_type")
}

// tokenOf 申请一张账单并取出下载地址里的 token。
func tokenOf(t *testing.T, st *Store, billDate, billType, tarType, mchid string, now time.Time) string {
	t.Helper()
	info, err := st.TradeBill(billDate, billType, tarType, mchid, "http://127.0.0.1:9101", now)
	wantNoError(t, err, "申请账单 "+billType)
	u, parseErr := url.Parse(info.DownloadURL)
	if parseErr != nil {
		t.Fatalf("download_url 不正确: %s", info.DownloadURL)
	}
	return u.Query().Get("token")
}

// ---------- 持久化 ----------

func TestPersistence(t *testing.T) {
	dir := t.TempDir()
	st, err := New(Options{DataDir: dir, SettingsJSON: []byte(`{"platform_mode":"public_key","auto_pay":true}`)})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	m := newTestMerchant(t, st)
	now := time.Now()
	_, gerr := st.CreateOrder(jsapiOrder(m, "P0001", now))
	wantNoError(t, gerr, "下单")
	_, gerr = st.SimulatePay(m.MchID, "P0001", now)
	wantNoError(t, gerr, "支付")
	_, gerr = st.CreateOrder(jsapiOrder(m, "P0002", now))
	wantNoError(t, gerr, "下单")
	_, gerr = st.RecordPayFailure(m.MchID, "P0002", "余额不足", now)
	wantNoError(t, gerr, "支付失败")
	refund, gerr := st.CreateRefund(RefundParams{MchID: m.MchID, OutTradeNo: "P0001", OutRefundNo: "RF1", Total: 100, Refund: 100, Now: now})
	wantNoError(t, gerr, "退款")
	certSerial, publicKeyID, certPEM := st.Platform().CertSerial, st.Platform().PublicKeyID, st.Platform().CertPEM
	st.Close()

	again, err := New(Options{DataDir: dir})
	if err != nil {
		t.Fatalf("重新打开: %v", err)
	}
	defer again.Close()
	// 平台证书、公钥 ID 与平台私钥都保持不变，项目里已下载的平台证书还能继续验签。
	if again.Platform().CertSerial != certSerial || again.Platform().PublicKeyID != publicKeyID {
		t.Fatalf("平台密钥没有保持: %s / %s", again.Platform().CertSerial, again.Platform().PublicKeyID)
	}
	signature, err := SignSHA256WithRSA(again.Platform().SigningKey("", ModeCert).Key, "hello")
	if err != nil {
		t.Fatalf("签名失败: %v", err)
	}
	certPub, _, err := ParsePublicKeyPEM([]byte(certPEM))
	if err != nil {
		t.Fatalf("解析平台证书失败: %v", err)
	}
	if err := VerifySHA256WithRSA(certPub, "hello", signature); err != nil {
		t.Fatalf("重启后的应答签名应能用之前的平台证书验签: %v", err)
	}
	// 设置不随数据目录保存：每次启动都是「默认值 ← 启动参数」，上次的启动参数不会残留到下一次运行。
	if cur := again.Settings(); cur.PlatformMode != ModeCert || cur.AutoPay {
		t.Fatalf("设置不应随数据目录保存: %+v", cur)
	}
	m2, gerr := again.GetMerchant(m.MchID)
	wantNoError(t, gerr, "读取商户")
	secret, gerr := again.MerchantSecret(m.MchID)
	wantNoError(t, gerr, "读取私钥")
	if m2.APIv3Key != m.APIv3Key || secret.PrivateKeyPEM != m.PrivateKeyPEM || !m2.CanVerify() {
		t.Fatalf("商户没有保持: apikey 相同=%v 私钥相同=%v 可验签=%v",
			m2.APIv3Key == m.APIv3Key, secret.PrivateKeyPEM == m.PrivateKeyPEM, m2.CanVerify())
	}
	o, gerr := again.GetOrder(m.MchID, "P0001", false, now)
	wantNoError(t, gerr, "读取订单")
	r, gerr := again.GetRefund(m.MchID, "RF1")
	wantNoError(t, gerr, "读取退款单")
	if o.State != StateRefund || r.RefundID != refund.RefundID || r.UserReceivedAccount != "支付用户零钱" || r.NotifyURL != refund.NotifyURL {
		t.Fatalf("订单与退款单没有保持: %+v %+v", o, r)
	}
	o, gerr = again.GetOrder(m.MchID, "P0002", false, now)
	wantNoError(t, gerr, "读取订单")
	if o.State != StateNotPay || o.PayFailures != 1 || o.LastPayFailReason != "余额不足" || o.TimeExpire.IsZero() {
		t.Fatalf("订单没有保持: %+v", o)
	}
	// 上次没有投递成功的通知会在重启后继续投递。
	if ids := again.PendingEvents(); len(ids) != 2 {
		t.Fatalf("应有 2 条待投递的通知，实际 %v", ids)
	}
	if _, gerr := again.SimulatePay(m.MchID, "P0002", now); gerr != nil {
		t.Fatalf("重启后应能继续支付: %v", gerr)
	}

	// 控制台里改的设置同样只对本次运行有效；启动参数则每次启动都会生效。
	if _, gerr := again.ApplySettings([]byte(`{"auto_pay":true}`)); gerr != nil {
		t.Fatalf("修改设置失败: %v", gerr)
	}
	again.Close()
	third, err := New(Options{DataDir: dir})
	if err != nil {
		t.Fatalf("第三次打开: %v", err)
	}
	defer third.Close()
	if cur := third.Settings(); cur.AutoPay {
		t.Fatalf("控制台里改的设置不应被保存: %+v", cur)
	}
	fourth, err := New(Options{DataDir: dir, SettingsJSON: []byte(`{"auto_pay":true,"auto_pay_delay_ms":1500}`)})
	if err != nil {
		t.Fatalf("第四次打开: %v", err)
	}
	defer fourth.Close()
	if cur := fourth.Settings(); !cur.AutoPay || cur.AutoPayDelayMS != 1500 {
		t.Fatalf("启动参数应每次启动都生效: %+v", cur)
	}
}
