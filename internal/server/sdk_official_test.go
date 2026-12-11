package server

import (
	"bytes"
	"context"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/wechatpay-apiv3/wechatpay-go/core"
	"github.com/wechatpay-apiv3/wechatpay-go/core/auth/verifiers"
	"github.com/wechatpay-apiv3/wechatpay-go/core/downloader"
	"github.com/wechatpay-apiv3/wechatpay-go/core/notify"
	"github.com/wechatpay-apiv3/wechatpay-go/core/option"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments/h5"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments/jsapi"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments/native"
	"github.com/wechatpay-apiv3/wechatpay-go/services/refunddomestic"
	"github.com/wechatpay-apiv3/wechatpay-go/utils"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

// redirectTransport 把 SDK 发往 api.mch.weixin.qq.com 的请求改发到模拟器，SDK 的接入代码不需要任何改动。
type redirectTransport struct {
	target *url.URL
}

func (t *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	u := *req.URL
	u.Scheme, u.Host = t.target.Scheme, t.target.Host
	clone.URL, clone.Host = &u, t.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func sdkHTTPClient(t *testing.T, base string) *http.Client {
	t.Helper()
	target, err := url.Parse(base)
	if err != nil {
		t.Fatalf("解析模拟器地址失败: %v", err)
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &redirectTransport{target: target}}
}

// toHTTPRequest 把收到的回调还原成 *http.Request，交给 SDK 的通知处理器。
func toHTTPRequest(rq receivedNotify) *http.Request {
	req, _ := http.NewRequest(http.MethodPost, "/wechat/notify", bytes.NewReader(rq.body))
	for key, values := range rq.header {
		req.Header[key] = values
	}
	return req
}

// officialCertClient 按官方文档「自动更新平台证书」的写法初始化 SDK：平台证书由 SDK 自己从模拟器下载。
func officialCertClient(t *testing.T, h *harness, key *rsa.PrivateKey) (*core.Client, *notify.Handler) {
	t.Helper()
	ctx := context.Background()
	httpClient := sdkHTTPClient(t, h.simURL)
	bootstrap, err := core.NewClient(ctx,
		option.WithMerchantCredential(h.merchant.MchID, h.merchant.SerialNo, key),
		option.WithoutValidator(),
		option.WithHTTPClient(httpClient),
	)
	if err != nil {
		t.Fatalf("初始化 SDK 失败: %v", err)
	}
	mgr := downloader.NewCertificateDownloaderMgr(ctx)
	t.Cleanup(mgr.Stop)
	if err := mgr.RegisterDownloaderWithClient(ctx, bootstrap, h.merchant.MchID, h.merchant.APIv3Key); err != nil {
		t.Fatalf("SDK 下载平台证书失败: %v", err)
	}
	client, err := core.NewClient(ctx,
		option.WithWechatPayAutoAuthCipherUsingDownloaderMgr(h.merchant.MchID, h.merchant.SerialNo, key, mgr),
		option.WithHTTPClient(httpClient),
	)
	if err != nil {
		t.Fatalf("初始化 SDK 失败: %v", err)
	}
	handler := notify.NewNotifyHandler(h.merchant.APIv3Key, verifiers.NewSHA256WithRSAVerifier(mgr.GetCertificateVisitor(h.merchant.MchID)))
	return client, handler
}

// 用官方 SDK（github.com/wechatpay-apiv3/wechatpay-go）走一遍平台证书模式下的完整流程。
func TestOfficialSDKCertModeFlow(t *testing.T) {
	h := newHarness(t, "")
	client, notifyHandler := officialCertClient(t, h, h.key)
	ctx := context.Background()
	svc := jsapi.JsapiApiService{Client: client}

	// 下单：SDK 会校验模拟器应答头里的平台签名。
	out := nextOrder()
	resp, result, err := svc.Prepay(ctx, jsapi.PrepayRequest{
		Appid:       core.String(h.merchant.AppIDs[0]),
		Mchid:       core.String(h.merchant.MchID),
		Description: core.String("Image形象店-深圳腾大-QQ公仔"),
		OutTradeNo:  core.String(out),
		NotifyUrl:   core.String(h.recv.url()),
		Amount:      &jsapi.Amount{Total: core.Int64(100)},
		Payer:       &jsapi.Payer{Openid: core.String("oUpF8uMuAJO_M2pxb1Q9zNjWeS6")},
	})
	if err != nil || resp.PrepayId == nil || result.Response.StatusCode != http.StatusOK {
		t.Fatalf("SDK 下单失败: err=%v resp=%+v", err, resp)
	}

	order, _, err := svc.QueryOrderByOutTradeNo(ctx, jsapi.QueryOrderByOutTradeNoRequest{OutTradeNo: core.String(out), Mchid: core.String(h.merchant.MchID)})
	if err != nil || *order.TradeState != "NOTPAY" || order.TransactionId != nil {
		t.Fatalf("SDK 查单失败: err=%v order=%+v", err, order)
	}

	// 模拟支付后，SDK 验签并解密回调。
	h.payOrder(t, out)
	received := h.recv.wait(t, 1)[0]
	transaction := new(payments.Transaction)
	nreq, err := notifyHandler.ParseNotifyRequest(ctx, toHTTPRequest(received), transaction)
	if err != nil || nreq.EventType != "TRANSACTION.SUCCESS" {
		t.Fatalf("SDK 解析支付通知失败: err=%v req=%+v", err, nreq)
	}
	if *transaction.TradeState != "SUCCESS" || *transaction.OutTradeNo != out || *transaction.Amount.Total != 100 ||
		*transaction.Payer.Openid != "oUpF8uMuAJO_M2pxb1Q9zNjWeS6" || *transaction.TransactionId == "" {
		t.Fatalf("SDK 解析出的交易不正确: %+v", transaction)
	}
	// 同一条通知重复处理（微信可能重复推送）同样能通过校验。
	if _, err := notifyHandler.ParseNotifyRequest(ctx, toHTTPRequest(received), new(payments.Transaction)); err != nil {
		t.Fatalf("重复解析同一条通知不应失败: %v", err)
	}

	order, _, err = svc.QueryOrderByOutTradeNo(ctx, jsapi.QueryOrderByOutTradeNoRequest{OutTradeNo: core.String(out), Mchid: core.String(h.merchant.MchID)})
	if err != nil || *order.TradeState != "SUCCESS" || *order.TransactionId != *transaction.TransactionId {
		t.Fatalf("支付后 SDK 查单不正确: err=%v order=%+v", err, order)
	}
	byID, _, err := svc.QueryOrderById(ctx, jsapi.QueryOrderByIdRequest{TransactionId: transaction.TransactionId, Mchid: core.String(h.merchant.MchID)})
	if err != nil || *byID.OutTradeNo != out {
		t.Fatalf("按微信支付订单号查单失败: err=%v order=%+v", err, byID)
	}

	// 退款。
	refundSvc := refunddomestic.RefundsApiService{Client: client}
	refundNo := "RF" + out
	refund, result, err := refundSvc.Create(ctx, refunddomestic.CreateRequest{
		TransactionId: transaction.TransactionId,
		OutRefundNo:   core.String(refundNo),
		Reason:        core.String("商品已售完"),
		NotifyUrl:     core.String(h.recv.url()),
		Amount:        &refunddomestic.AmountReq{Refund: core.Int64(100), Total: core.Int64(100), Currency: core.String("CNY")},
	})
	if err != nil || *refund.Status != "SUCCESS" || result.Response.StatusCode != http.StatusOK {
		t.Fatalf("SDK 退款失败: err=%v refund=%+v", err, refund)
	}
	if *refund.OutRefundNo != refundNo || *refund.Amount.Refund != 100 || *refund.RefundId == "" {
		t.Fatalf("SDK 解析出的退款单不正确: %+v", refund)
	}
	refundNotice := new(refunddomestic.Refund)
	nreq, err = notifyHandler.ParseNotifyRequest(ctx, toHTTPRequest(h.recv.wait(t, 2)[1]), refundNotice)
	if err != nil || nreq.EventType != "REFUND.SUCCESS" {
		t.Fatalf("SDK 解析退款通知失败: err=%v req=%+v", err, nreq)
	}
	if *refundNotice.OutRefundNo != refundNo || *refundNotice.RefundId != *refund.RefundId {
		t.Fatalf("SDK 解析出的退款通知不正确: %+v", refundNotice)
	}
	got, _, err := refundSvc.QueryByOutRefundNo(ctx, refunddomestic.QueryByOutRefundNoRequest{OutRefundNo: core.String(refundNo)})
	if err != nil || *got.Status != "SUCCESS" || *got.RefundId != *refund.RefundId {
		t.Fatalf("SDK 查询退款失败: err=%v refund=%+v", err, got)
	}

	// 关单。
	closed := nextOrder()
	if _, _, err := svc.Prepay(ctx, jsapi.PrepayRequest{
		Appid: core.String(h.merchant.AppIDs[0]), Mchid: core.String(h.merchant.MchID), Description: core.String("待关闭"),
		OutTradeNo: core.String(closed), NotifyUrl: core.String(h.recv.url()),
		Amount: &jsapi.Amount{Total: core.Int64(1)}, Payer: &jsapi.Payer{Openid: core.String("oX")},
	}); err != nil {
		t.Fatalf("SDK 下单失败: %v", err)
	}
	result, err = svc.CloseOrder(ctx, jsapi.CloseOrderRequest{OutTradeNo: core.String(closed), Mchid: core.String(h.merchant.MchID)})
	if err != nil || result.Response.StatusCode != http.StatusNoContent {
		t.Fatalf("SDK 关单失败: err=%v status=%v", err, result.Response.StatusCode)
	}
	order, _, err = svc.QueryOrderByOutTradeNo(ctx, jsapi.QueryOrderByOutTradeNoRequest{OutTradeNo: core.String(closed), Mchid: core.String(h.merchant.MchID)})
	if err != nil || *order.TradeState != "CLOSED" {
		t.Fatalf("关单后 SDK 查单不正确: err=%v order=%+v", err, order)
	}

	// Native 与 H5。
	nativeSvc := native.NativeApiService{Client: client}
	nativeResp, _, err := nativeSvc.Prepay(ctx, native.PrepayRequest{
		Appid: core.String(h.merchant.AppIDs[0]), Mchid: core.String(h.merchant.MchID), Description: core.String("扫码"),
		OutTradeNo: core.String(nextOrder()), NotifyUrl: core.String(h.recv.url()), Amount: &native.Amount{Total: core.Int64(2)},
	})
	if err != nil || *nativeResp.CodeUrl == "" {
		t.Fatalf("SDK Native 下单失败: err=%v resp=%+v", err, nativeResp)
	}
	h5Svc := h5.H5ApiService{Client: client}
	h5Resp, _, err := h5Svc.Prepay(ctx, h5.PrepayRequest{
		Appid: core.String(h.merchant.AppIDs[0]), Mchid: core.String(h.merchant.MchID), Description: core.String("H5"),
		OutTradeNo: core.String(nextOrder()), NotifyUrl: core.String(h.recv.url()), Amount: &h5.Amount{Total: core.Int64(3)},
		SceneInfo: &h5.SceneInfo{PayerClientIp: core.String("127.0.0.1"), H5Info: &h5.H5Info{Type: core.String("Wap")}},
	})
	if err != nil || *h5Resp.H5Url == "" {
		t.Fatalf("SDK H5 下单失败: err=%v resp=%+v", err, h5Resp)
	}

	// 模拟器的错误应答会被 SDK 解析成 APIError。
	_, _, err = svc.QueryOrderByOutTradeNo(ctx, jsapi.QueryOrderByOutTradeNoRequest{OutTradeNo: core.String("NOPE123456"), Mchid: core.String(h.merchant.MchID)})
	assertAPIError(t, err, http.StatusNotFound, "ORDER_NOT_EXIST")
	_, _, err = svc.Prepay(ctx, jsapi.PrepayRequest{
		Appid: core.String(h.merchant.AppIDs[0]), Mchid: core.String(h.merchant.MchID), Description: core.String("重复下单"),
		OutTradeNo: core.String(out), NotifyUrl: core.String(h.recv.url()),
		Amount: &jsapi.Amount{Total: core.Int64(999)}, Payer: &jsapi.Payer{Openid: core.String("oX")},
	})
	assertAPIError(t, err, http.StatusBadRequest, "INVALID_REQUEST")
	_, _, err = refundSvc.QueryByOutRefundNo(ctx, refunddomestic.QueryByOutRefundNoRequest{OutRefundNo: core.String("NOPE123456")})
	assertAPIError(t, err, http.StatusNotFound, "RESOURCE_NOT_EXISTS")

	// 应答的签名探测：SDK 默认校验应答签名，会舍弃这个应答，业务代码不会把它当成成功。
	if status, body := h.control(http.MethodPost, "/mock/api/faults", map[string]any{
		"path_prefix": "/v3/pay/transactions/out-trade-no/", "probe_signature": true, "remaining": 1,
	}); status != http.StatusCreated {
		t.Fatalf("添加签名探测规则失败: %d %s", status, body)
	}
	probeReq := jsapi.QueryOrderByOutTradeNoRequest{OutTradeNo: core.String(closed), Mchid: core.String(h.merchant.MchID)}
	_, _, err = svc.QueryOrderByOutTradeNo(ctx, probeReq)
	var apiErr *core.APIError
	if err == nil || errors.As(err, &apiErr) {
		t.Fatalf("SDK 应因验签失败舍弃签名探测的应答，实际 err=%v", err)
	}
	if order, _, err := svc.QueryOrderByOutTradeNo(ctx, probeReq); err != nil || *order.TradeState != "CLOSED" {
		t.Fatalf("探测只生效一次，之后的应答应恢复正常: err=%v order=%+v", err, order)
	}

	// 用了错误的商户私钥：模拟器拒绝，SDK 收到 SIGN_ERROR。
	// 这样的客户端下载不到平台证书，所以关掉应答校验来构造。
	otherKey, err := sim.GenerateRSAKey()
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	badClient, err := core.NewClient(ctx,
		option.WithMerchantCredential(h.merchant.MchID, h.merchant.SerialNo, otherKey),
		option.WithoutValidator(),
		option.WithHTTPClient(sdkHTTPClient(t, h.simURL)),
	)
	if err != nil {
		t.Fatalf("初始化 SDK 失败: %v", err)
	}
	badSvc := jsapi.JsapiApiService{Client: badClient}
	_, _, err = badSvc.QueryOrderByOutTradeNo(ctx, jsapi.QueryOrderByOutTradeNoRequest{OutTradeNo: core.String(out), Mchid: core.String(h.merchant.MchID)})
	assertAPIError(t, err, http.StatusUnauthorized, "SIGN_ERROR")
}

// 用官方 SDK 走一遍微信支付公钥模式。
func TestOfficialSDKPublicKeyModeFlow(t *testing.T) {
	h := newHarness(t, `{"platform_mode":"public_key"}`)
	p := h.store.Platform()
	pub, err := utils.LoadPublicKey(p.PublicKeyValuePEM)
	if err != nil {
		t.Fatalf("解析微信支付公钥失败: %v", err)
	}
	ctx := context.Background()
	client, err := core.NewClient(ctx,
		option.WithWechatPayPublicKeyAuthCipher(h.merchant.MchID, h.merchant.SerialNo, h.key, p.PublicKeyID, pub),
		option.WithHTTPClient(sdkHTTPClient(t, h.simURL)),
	)
	if err != nil {
		t.Fatalf("初始化 SDK 失败: %v", err)
	}
	notifyHandler := notify.NewNotifyHandler(h.merchant.APIv3Key, verifiers.NewSHA256WithRSAPubkeyVerifier(p.PublicKeyID, *pub))

	out := nextOrder()
	svc := jsapi.JsapiApiService{Client: client}
	resp, _, err := svc.Prepay(ctx, jsapi.PrepayRequest{
		Appid: core.String(h.merchant.AppIDs[0]), Mchid: core.String(h.merchant.MchID), Description: core.String("公钥模式"),
		OutTradeNo: core.String(out), NotifyUrl: core.String(h.recv.url()),
		Amount: &jsapi.Amount{Total: core.Int64(66)}, Payer: &jsapi.Payer{Openid: core.String("oX")},
	})
	if err != nil || resp.PrepayId == nil {
		t.Fatalf("公钥模式下 SDK 下单失败: err=%v resp=%+v", err, resp)
	}
	h.payOrder(t, out)
	transaction := new(payments.Transaction)
	nreq, err := notifyHandler.ParseNotifyRequest(ctx, toHTTPRequest(h.recv.wait(t, 1)[0]), transaction)
	if err != nil || nreq.EventType != "TRANSACTION.SUCCESS" || *transaction.TradeState != "SUCCESS" || *transaction.Amount.Total != 66 {
		t.Fatalf("公钥模式下 SDK 解析支付通知失败: err=%v req=%+v tx=%+v", err, nreq, transaction)
	}
}

func assertAPIError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var apiErr *core.APIError
	if !errors.As(err, &apiErr) || !core.IsAPIError(err, code) || apiErr.StatusCode != status {
		t.Fatalf("期望 SDK 返回 %d %s，实际: %v", status, code, err)
	}
	if apiErr.Header.Get("Wechatpay-Signature") == "" {
		t.Fatal("错误应答也应带平台签名")
	}
}
