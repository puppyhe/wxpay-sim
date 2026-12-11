package server

import (
	"context"
	"testing"

	"github.com/go-pay/gopay"
	"github.com/go-pay/gopay/wechat/v3"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

// gopayClient 用 go-pay/gopay 初始化客户端：SetProxyHost 把请求直接指向模拟器。
func gopayClient(t *testing.T, h *harness, privateKeyPEM string) *wechat.ClientV3 {
	t.Helper()
	client, err := wechat.NewClientV3(h.merchant.MchID, h.merchant.SerialNo, h.merchant.APIv3Key, privateKeyPEM)
	if err != nil {
		t.Fatalf("gopay 初始化失败: %v", err)
	}
	client.SetProxyHost(h.simURL)
	return client
}

func gopayPrepayBody(h *harness, outTradeNo string, total int64) gopay.BodyMap {
	bm := make(gopay.BodyMap)
	bm.Set("appid", h.merchant.AppIDs[0]).
		Set("mchid", h.merchant.MchID).
		Set("description", "gopay 测试订单").
		Set("out_trade_no", outTradeNo).
		Set("notify_url", h.recv.url()).
		SetBodyMap("amount", func(bm gopay.BodyMap) {
			bm.Set("total", total).Set("currency", "CNY")
		})
	return bm
}

// 用 gopay 走一遍平台证书模式：平台证书由 gopay 自己从模拟器下载，应答与回调由 gopay 自动验签。
func TestGopaySDKCertModeFlow(t *testing.T) {
	h := newHarness(t, "")
	client := gopayClient(t, h, h.merchant.PrivateKeyPEM)
	if err := client.AutoVerifySign(false); err != nil {
		t.Fatalf("gopay 下载平台证书失败: %v", err)
	}
	ctx := context.Background()
	keys := client.WxPublicKeyMap()

	out := nextOrder()
	bm := gopayPrepayBody(h, out, 100)
	bm.SetBodyMap("payer", func(bm gopay.BodyMap) { bm.Set("openid", "oUpF8uMuAJO_M2pxb1Q9zNjWeS6") })
	resp, err := client.V3TransactionJsapi(ctx, bm)
	if err != nil || resp.Code != wechat.Success || resp.Response.PrepayId == "" {
		t.Fatalf("gopay 下单失败: err=%v code=%d error=%s %+v", err, resp.Code, resp.Error, resp.ErrResponse)
	}

	query, err := client.V3TransactionQueryOrder(ctx, wechat.OutTradeNo, out)
	if err != nil || query.Code != wechat.Success || query.Response.TradeState != "NOTPAY" {
		t.Fatalf("gopay 查单失败: err=%v code=%d error=%s %+v", err, query.Code, query.Error, query.ErrResponse)
	}

	// 回调：gopay 验签并解密。
	h.payOrder(t, out)
	notifyReq, err := wechat.V3ParseNotify(toHTTPRequest(h.recv.wait(t, 1)[0]))
	if err != nil {
		t.Fatalf("gopay 解析通知失败: %v", err)
	}
	if err := notifyReq.VerifySignByPKMap(keys); err != nil {
		t.Fatalf("gopay 回调验签失败: %v", err)
	}
	payResult, err := notifyReq.DecryptPayCipherText(h.merchant.APIv3Key)
	if err != nil || payResult.TradeState != "SUCCESS" || payResult.OutTradeNo != out ||
		payResult.TransactionId == "" || payResult.Amount.Total != 100 || payResult.Payer.Openid != "oUpF8uMuAJO_M2pxb1Q9zNjWeS6" {
		t.Fatalf("gopay 解密的支付通知不正确: err=%v result=%+v", err, payResult)
	}

	query, err = client.V3TransactionQueryOrder(ctx, wechat.OutTradeNo, out)
	if err != nil || query.Response.TradeState != "SUCCESS" || query.Response.TransactionId != payResult.TransactionId {
		t.Fatalf("支付后 gopay 查单不正确: err=%v code=%d response=%+v", err, query.Code, query.Response)
	}
	byID, err := client.V3TransactionQueryOrder(ctx, wechat.TransactionId, payResult.TransactionId)
	if err != nil || byID.Code != wechat.Success || byID.Response.OutTradeNo != out {
		t.Fatalf("gopay 按微信支付订单号查单失败: err=%v code=%d", err, byID.Code)
	}

	// 退款与退款通知。
	refundNo := "RF" + out
	refundBM := make(gopay.BodyMap)
	refundBM.Set("out_trade_no", out).Set("out_refund_no", refundNo).Set("reason", "gopay 测试退款").
		SetBodyMap("amount", func(bm gopay.BodyMap) {
			bm.Set("refund", 100).Set("total", 100).Set("currency", "CNY")
		})
	refund, err := client.V3Refund(ctx, refundBM)
	if err != nil || refund.Code != wechat.Success || refund.Response.Status != "SUCCESS" {
		t.Fatalf("gopay 退款失败: err=%v code=%d error=%s %+v", err, refund.Code, refund.Error, refund.ErrResponse)
	}
	refundReq, err := wechat.V3ParseNotify(toHTTPRequest(h.recv.wait(t, 2)[1]))
	if err != nil {
		t.Fatalf("gopay 解析退款通知失败: %v", err)
	}
	if err := refundReq.VerifySignByPKMap(keys); err != nil {
		t.Fatalf("gopay 退款通知验签失败: %v", err)
	}
	refundResult, err := refundReq.DecryptRefundCipherText(h.merchant.APIv3Key)
	if err != nil || refundResult.RefundStatus != "SUCCESS" || refundResult.OutRefundNo != refundNo ||
		refundResult.RefundId != refund.Response.RefundId {
		t.Fatalf("gopay 解密的退款通知不正确: err=%v result=%+v", err, refundResult)
	}
	// 这里必须传 nil：gopay 收到空的 BodyMap 时会在签名串末尾多拼一个「?」，
	// 与实际发出的请求不一致，真实的微信支付同样会以 SIGN_ERROR 拒绝。
	refundQuery, err := client.V3RefundQuery(ctx, refundNo, nil)
	if err != nil || refundQuery.Code != wechat.Success || refundQuery.Response.RefundId != refund.Response.RefundId {
		t.Fatalf("gopay 查询退款失败: err=%v code=%d error=%s %+v", err, refundQuery.Code, refundQuery.Error, refundQuery.ErrResponse)
	}

	// Native、H5 与关单。
	nativeResp, err := client.V3TransactionNative(ctx, gopayPrepayBody(h, nextOrder(), 2))
	if err != nil || nativeResp.Code != wechat.Success || nativeResp.Response.CodeUrl == "" {
		t.Fatalf("gopay Native 下单失败: err=%v code=%d error=%s %+v", err, nativeResp.Code, nativeResp.Error, nativeResp.ErrResponse)
	}
	h5BM := gopayPrepayBody(h, nextOrder(), 3)
	h5BM.SetBodyMap("scene_info", func(bm gopay.BodyMap) {
		bm.Set("payer_client_ip", "127.0.0.1")
		bm.SetBodyMap("h5_info", func(bm gopay.BodyMap) { bm.Set("type", "Wap") })
	})
	h5Resp, err := client.V3TransactionH5(ctx, h5BM)
	if err != nil || h5Resp.Code != wechat.Success || h5Resp.Response.H5Url == "" {
		t.Fatalf("gopay H5 下单失败: err=%v code=%d error=%s %+v", err, h5Resp.Code, h5Resp.Error, h5Resp.ErrResponse)
	}
	closed := nextOrder()
	closedBM := gopayPrepayBody(h, closed, 1)
	closedBM.SetBodyMap("payer", func(bm gopay.BodyMap) { bm.Set("openid", "oUpF8uMuAJO_M2pxb1Q9zNjWeS6") })
	if resp, err := client.V3TransactionJsapi(ctx, closedBM); err != nil || resp.Code != wechat.Success {
		t.Fatalf("gopay 下单失败: err=%v code=%d", err, resp.Code)
	}
	empty, err := client.V3TransactionCloseOrder(ctx, closed)
	if err != nil || empty.Code != wechat.Success {
		t.Fatalf("gopay 关单失败: err=%v code=%d error=%s %+v", err, empty.Code, empty.Error, empty.ErrResponse)
	}

	// 错误应答：gopay 把状态码放进 Code，并把 code / message 解析到 ErrResponse。
	query, err = client.V3TransactionQueryOrder(ctx, wechat.OutTradeNo, "NOPE123456")
	if err != nil || query.Code != 404 || query.ErrResponse.Code != "ORDER_NOT_EXIST" {
		t.Fatalf("查不到订单时 gopay 应收到 404 ORDER_NOT_EXIST: err=%v code=%d %+v", err, query.Code, query.ErrResponse)
	}

	// 用了不匹配的商户私钥：模拟器拒绝。
	otherKey, err := sim.GenerateRSAKey()
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	stranger := gopayClient(t, h, sim.EncodePrivateKeyPEM(otherKey))
	query, err = stranger.V3TransactionQueryOrder(ctx, wechat.OutTradeNo, out)
	if err != nil || query.Code != 401 || query.ErrResponse.Code != "SIGN_ERROR" {
		t.Fatalf("私钥不匹配时应收到 401 SIGN_ERROR: err=%v code=%d %+v", err, query.Code, query.ErrResponse)
	}
}

// 用 gopay 走一遍微信支付公钥模式。
func TestGopaySDKPublicKeyModeFlow(t *testing.T) {
	h := newHarness(t, `{"platform_mode":"public_key"}`)
	p := h.store.Platform()
	client := gopayClient(t, h, h.merchant.PrivateKeyPEM)
	if err := client.AutoVerifySignByPublicKey([]byte(p.PublicKeyValuePEM), p.PublicKeyID); err != nil {
		t.Fatalf("gopay 设置微信支付公钥失败: %v", err)
	}
	ctx := context.Background()

	out := nextOrder()
	bm := gopayPrepayBody(h, out, 66)
	bm.SetBodyMap("payer", func(bm gopay.BodyMap) { bm.Set("openid", "oUpF8uMuAJO_M2pxb1Q9zNjWeS6") })
	resp, err := client.V3TransactionJsapi(ctx, bm)
	if err != nil || resp.Code != wechat.Success || resp.Response.PrepayId == "" {
		t.Fatalf("公钥模式下 gopay 下单失败: err=%v code=%d error=%s %+v", err, resp.Code, resp.Error, resp.ErrResponse)
	}
	h.payOrder(t, out)
	notifyReq, err := wechat.V3ParseNotify(toHTTPRequest(h.recv.wait(t, 1)[0]))
	if err != nil {
		t.Fatalf("gopay 解析通知失败: %v", err)
	}
	if err := notifyReq.VerifySignByPK(client.WxPublicKey()); err != nil {
		t.Fatalf("公钥模式下 gopay 回调验签失败: %v", err)
	}
	payResult, err := notifyReq.DecryptPayCipherText(h.merchant.APIv3Key)
	if err != nil || payResult.TradeState != "SUCCESS" || payResult.Amount.Total != 66 {
		t.Fatalf("公钥模式下 gopay 解密的支付通知不正确: err=%v result=%+v", err, payResult)
	}
}
