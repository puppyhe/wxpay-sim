package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

// fetch 请求模拟器的页面并返回状态码、响应头与正文。
func fetch(t *testing.T, rawURL string) (int, http.Header, string) {
	t.Helper()
	res, err := http.Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, string(body)
}

func TestScenesAndCashier(t *testing.T) {
	h := newHarness(t, "")
	base := func(scene string) map[string]any {
		m := map[string]any{
			"appid": h.merchant.AppIDs[0], "mchid": h.merchant.MchID, "description": "扫码支付测试",
			"out_trade_no": nextOrder(), "notify_url": h.recv.url(), "amount": map[string]any{"total": 123},
		}
		switch scene {
		case "app":
			m["scene_info"] = map[string]any{"payer_client_ip": "14.23.150.211"}
		case "h5":
			m["scene_info"] = map[string]any{
				"payer_client_ip": "14.23.150.211",
				"h5_info":         map[string]any{"type": "Wap"},
			}
		}
		return m
	}
	post := func(scene string, m map[string]any) map[string]any {
		t.Helper()
		blob, _ := json.Marshal(m)
		return wantJSON(t, h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/"+scene, blob), http.StatusOK)
	}

	native := base("native")
	m := post("native", native)
	codeURL := m["code_url"].(string)
	if len(m) != 1 || !strings.HasPrefix(codeURL, "weixin://wxpay/bizpayurl?pr=") {
		t.Fatalf("Native 下单应答不正确: %v", m)
	}

	// APP 下单的 scene_info 是可选的，H5 下单才是必填。
	app := base("app")
	delete(app, "scene_info")
	m = post("app", app)
	if _, ok := m["prepay_id"]; !ok || len(m) != 1 {
		t.Fatalf("APP 下单应答不正确: %v", m)
	}

	h5NoType := base("h5")
	h5NoType["scene_info"] = map[string]any{"payer_client_ip": "14.23.150.211"}
	blob, _ := json.Marshal(h5NoType)
	res := h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/h5", blob)
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "场景类型scene_info.h5_info.type")
	h5 := base("h5")
	m = post("h5", h5)
	// H5 的支付链接在应答顶层，不在 h5_info 里；跳回商户页面的 redirect_url 由商户自己拼接。
	h5URL, _ := m["h5_url"].(string)
	if len(m) != 1 || !strings.HasPrefix(h5URL, h.simURL+"/cgi-bin/mmpayweb-bin/checkmweb?prepay_id=") ||
		strings.Contains(h5URL, "redirect_url") {
		t.Fatalf("H5 下单应答不正确: %v", m)
	}
	// H5 支付的交易类型是 MWEB。
	wantStr(t, h.queryOrder(h5["out_trade_no"].(string)), "trade_type", "MWEB")

	// H5 支付链接打开的是模拟收银台。
	link, _ := url.Parse(h5URL)
	prepayID := link.Query().Get("prepay_id")
	status, header, page := fetch(t, h.simURL+link.RequestURI())
	if status != http.StatusOK || !strings.HasPrefix(header.Get("Content-Type"), "text/html") || !strings.Contains(page, "模拟收银台") {
		t.Fatalf("H5 收银台页面异常: status=%d content-type=%q", status, header.Get("Content-Type"))
	}
	var view cashierView
	h.controlJSON(http.MethodGet, "/mock/api/cashier?prepay_id="+prepayID, nil, &view)
	if !view.Found || view.AmountYuan != "1.23" || view.State != sim.StateNotPay || view.TradeType != "MWEB" {
		t.Fatalf("收银台读到的 H5 订单不正确: %+v", view)
	}

	// Native 二维码里的 pr 参数同样定位到收银台。
	code := strings.TrimPrefix(codeURL, "weixin://wxpay/bizpayurl?pr=")
	h.controlJSON(http.MethodGet, "/mock/api/cashier?pr="+code, nil, &view)
	if !view.Found || view.OutTradeNo != native["out_trade_no"] || view.TradeType != sim.SceneNative {
		t.Fatalf("收银台读到的 Native 订单不正确: %+v", view)
	}
	if status, _, page := fetch(t, h.simURL+"/wxpay/bizpayurl?pr="+code); status != http.StatusOK || !strings.Contains(page, "模拟收银台") {
		t.Fatalf("Native 收银台页面异常: status=%d", status)
	}

	// 在收银台支付。
	statusCode, body := h.control(http.MethodPost, "/mock/api/cashier/pay", map[string]any{"pr": code})
	if statusCode != http.StatusOK {
		t.Fatalf("收银台支付失败: %d %s", statusCode, body)
	}
	env, plain := h.client.parseNotify(h.recv.wait(t, 1)[0], h.merchant.APIv3Key)
	wantStr(t, envelopeMap(env), "event_type", "TRANSACTION.SUCCESS")
	notice := decode(t, plain)
	wantStr(t, notice, "trade_type", "NATIVE")
	wantStr(t, sub(t, notice, "payer"), "openid", h.store.Settings().MockOpenid)
	wantNum(t, sub(t, notice, "amount"), "total", 123)
	h.waitEvent(t, native["out_trade_no"].(string), "TRANSACTION.SUCCESS", sim.EventSucceeded)

	var unknown cashierView
	h.controlJSON(http.MethodGet, "/mock/api/cashier?pr=nope", nil, &unknown)
	if unknown.Found {
		t.Fatal("不存在的码不应找到订单")
	}
	if status, _ := h.control(http.MethodPost, "/mock/api/cashier/pay", map[string]any{"prepay_id": "wxnope"}); status != http.StatusNotFound {
		t.Fatalf("为不存在的订单支付应返回 404: %d", status)
	}

	// 控制台的订单视图带上支付链接与收银台地址。
	var list struct {
		Orders []orderView `json:"orders"`
	}
	h.controlJSON(http.MethodGet, "/mock/api/orders", nil, &list)
	byOutTradeNo := map[string]orderView{}
	for _, o := range list.Orders {
		byOutTradeNo[o.Order.OutTradeNo] = o
	}
	if n := byOutTradeNo[native["out_trade_no"].(string)]; n.PayURL != codeURL || n.CashierURL != h.simURL+"/wxpay/bizpayurl?pr="+code || n.CallbackState != sim.EventSucceeded {
		t.Fatalf("Native 订单视图不正确: %+v", n)
	}
	if hv := byOutTradeNo[h5["out_trade_no"].(string)]; hv.PayURL != h5URL || hv.CashierURL != h5URL {
		t.Fatalf("H5 订单视图不正确: %+v", hv)
	}
	if av := byOutTradeNo[app["out_trade_no"].(string)]; av.PayURL != "" || av.CashierURL != "" || av.CallbackState != "" {
		t.Fatalf("APP 订单视图不正确: %+v", av)
	}
}

func TestPublicKeyMode(t *testing.T) {
	h := newHarness(t, `{"platform_mode":"public_key"}`)
	p := h.store.Platform()
	if !strings.HasPrefix(p.PublicKeyID, "PUB_KEY_ID_") {
		t.Fatalf("公钥 ID 格式不对: %q", p.PublicKeyID)
	}
	pub, _, err := sim.ParsePublicKeyPEM([]byte(p.PublicKeyValuePEM))
	if err != nil {
		t.Fatalf("解析微信支付公钥失败: %v", err)
	}
	h.client.platSerial, h.client.platKey = p.PublicKeyID, pub

	out := nextOrder()
	h.prepay(out, 66) // checkedDo 用微信支付公钥与公钥 ID 校验应答
	wantJSON(t, h.client.checkedDo(http.MethodGet, "/v3/certificates", nil), http.StatusOK)
	h.payOrder(t, out)
	env, plain := h.client.parseNotify(h.recv.wait(t, 1)[0], h.merchant.APIv3Key)
	wantStr(t, envelopeMap(env), "event_type", "TRANSACTION.SUCCESS")
	wantStr(t, decode(t, plain), "trade_state", "SUCCESS")

	// 请求头声明只接受平台证书时，应答改用平台证书的私钥签名。
	certClient := h.newClient(h.merchant.MchID, h.merchant.SerialNo, h.key)
	res := certClient.do(http.MethodGet, "/v3/pay/transactions/out-trade-no/"+out+"?mchid="+h.merchant.MchID, nil,
		&reqOpt{headers: map[string]string{"Wechatpay-Serial": p.CertSerial}})
	if err := certClient.verify(res); err != nil {
		t.Fatalf("按请求头选择平台证书签名失败: %v", err)
	}

	// 运行时切回平台证书模式。
	h.control(http.MethodPatch, "/mock/api/settings", map[string]any{"platform_mode": "cert"})
	res = h.client.do(http.MethodGet, "/v3/pay/transactions/out-trade-no/"+out+"?mchid="+h.merchant.MchID, nil, &reqOpt{})
	if res.header.Get("Wechatpay-Serial") != p.CertSerial {
		t.Fatalf("切回证书模式后应答仍由 %q 签名", res.header.Get("Wechatpay-Serial"))
	}
}

// tradeBillHeader 是 ALL 类型交易账单的明细表头，取自官方文档。
const tradeBillHeader = "交易时间,公众账号ID,商户号,特约商户号,设备号,微信订单号,商户订单号,用户标识,交易类型,交易状态,付款银行,货币种类,应结订单金额,代金券金额,微信退款单号,商户退款单号,退款金额,充值券退款金额,退款类型,退款状态,商品名称,商户数据包,手续费,费率,订单金额,申请退款金额,费率备注"

// billRows 按真实账单的格式拆行：字段用逗号分隔，除表头（明细表头与汇总表头）外，
// 每个字段前面都有一个反引号。账单因此不是标准的 CSV，项目里如果有直接用 CSV 库解析账单的代码，
// 在这里就能暴露出来。headers 是表头所在行的序号（从 0 开始）。
func billRows(t *testing.T, content []byte, headers ...int) [][]string {
	t.Helper()
	text := strings.TrimSuffix(string(content), "\n")
	if strings.HasPrefix(text, "\xef\xbb\xbf") {
		t.Fatal("账单不应带 UTF-8 BOM")
	}
	isHeader := map[int]bool{0: true}
	for _, n := range headers {
		isHeader[n] = true
	}
	var rows [][]string
	for n, line := range strings.Split(text, "\n") {
		cols := strings.Split(line, ",")
		if !isHeader[n] && (strings.Count(line, "`") != len(cols) || strings.HasPrefix(line, "`") == false) {
			t.Fatalf("账单第 %d 行的每个字段前都应有一个反引号: %q", n+1, line)
		}
		if isHeader[n] && strings.Contains(line, "`") {
			t.Fatalf("账单表头不应带反引号: %q", line)
		}
		for i := range cols {
			cols[i] = strings.TrimPrefix(cols[i], "`")
		}
		rows = append(rows, cols)
	}
	return rows
}

func TestTradeBill(t *testing.T) {
	h := newHarness(t, "")
	out1, out2 := nextOrder(), nextOrder()
	h.prepay(out1, 100)
	h.prepay(out2, 250)
	h.payOrder(t, out1)
	h.payOrder(t, out2)
	refundNo := "RF" + out1
	h.client.checkedDo(http.MethodPost, "/v3/refund/domestic/refunds", refundBody(out1, refundNo, 100, 30))

	type bill struct {
		token string
		rows  [][]string
	}
	// download 申请并下载账单，解压后按行拆好；headerRows 是表头所在行的序号。
	download := func(query string, gz bool, headerRows ...int) bill {
		t.Helper()
		res := h.client.checkedDo(http.MethodGet, "/v3/bill/tradebill?"+query, nil)
		m := wantJSON(t, res, http.StatusOK)
		wantStr(t, m, "hash_type", "SHA1")
		downloadURL := m["download_url"].(string)
		if !strings.HasPrefix(downloadURL, h.simURL+"/v3/billdownload/file?token=") {
			t.Fatalf("download_url 不正确: %q", downloadURL)
		}
		u, _ := url.Parse(downloadURL)
		// 下载账单的应答没有签名头，所以不走会验签的 checkedDo。
		file := h.client.do(http.MethodGet, u.RequestURI(), nil, nil)
		if file.status != http.StatusOK || file.header.Get("Wechatpay-Signature") != "" {
			t.Fatalf("下载账单应返回 200 且不带签名头: %d %v", file.status, file.header)
		}
		content := file.body
		if gz {
			if ct := file.header.Get("Content-Type"); ct != "application/x-gzip" {
				t.Fatalf("GZIP 账单的 Content-Type = %q", ct)
			}
			zr, err := gzip.NewReader(bytes.NewReader(file.body))
			if err != nil {
				t.Fatalf("解压账单失败: %v", err)
			}
			if content, err = io.ReadAll(zr); err != nil {
				t.Fatalf("解压账单失败: %v", err)
			}
		} else if ct := file.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Fatalf("账单的 Content-Type = %q", ct)
		}
		// hash_value 始终是压缩前文本的 SHA1。
		sum := sha1.Sum(content)
		if hex.EncodeToString(sum[:]) != m["hash_value"] {
			t.Fatal("账单内容的 SHA1 与 hash_value 不一致")
		}
		rows := billRows(t, content, headerRows...)
		return bill{token: u.Query().Get("token"), rows: rows}
	}
	// wantRow 按列号（从 1 开始，与官方文档的字段顺序一致）核对一行里的若干列。
	wantRow := func(row []string, want map[int]string) {
		t.Helper()
		for n, value := range want {
			if row[n-1] != value {
				t.Fatalf("第 %d 列 = %q，期望 %q，整行: %q", n, row[n-1], value, row)
			}
		}
	}

	// ALL：两笔支付、一笔退款，外加汇总表头与汇总数据。
	all := download("bill_date="+cstDate(), false, 4) // bill_type 不传时默认为 ALL
	if got := strings.Join(all.rows[0], ","); got != tradeBillHeader {
		t.Fatalf("ALL 账单表头不正确:\n%s\n%s", got, tradeBillHeader)
	}
	if len(all.rows) != 6 {
		t.Fatalf("ALL 账单应有 6 行（表头、3 行明细、汇总表头、汇总数据），实际 %d 行: %q", len(all.rows), all.rows)
	}
	for _, row := range all.rows[:4] {
		if len(row) != 27 {
			t.Fatalf("ALL 账单的表头与明细应有 27 列，实际 %d: %q", len(row), row)
		}
	}
	if len(all.rows[5]) != 7 {
		t.Fatalf("ALL 账单的汇总数据应有 7 列，实际 %d: %q", len(all.rows[5]), all.rows[5])
	}
	if all.rows[4][0] != "总交易单数" || all.rows[4][6] != "申请退款总金额" {
		t.Fatalf("ALL 账单的汇总表头不正确: %q", all.rows[4])
	}
	if got := strings.Join(all.rows[5], ","); got != "3,3.50,0.30,0.00,0.01920,3.50,0.30" {
		t.Fatalf("ALL 账单的汇总数据不正确: %s", got)
	}
	wantRow(all.rows[1], map[int]string{
		2: h.merchant.AppIDs[0], 3: h.merchant.MchID, 4: "0", 5: "", 7: out1, 8: "oUpF8uMuAJO_M2pxb1Q9zNjWeS6",
		9: "JSAPI", 10: "SUCCESS", 11: "OTHERS", 12: "CNY", 13: "1.00", 14: "0.00", 15: "0", 16: "0",
		17: "0.00", 18: "0.00", 19: "", 20: "", 21: "Image形象店-深圳腾大-QQ公仔", 22: "", 23: "0.00600",
		24: "0.60%", 25: "1.00", 26: "0.00", 27: "",
	})
	wantRow(all.rows[2], map[int]string{7: out2, 10: "SUCCESS", 13: "2.50", 23: "0.01500", 25: "2.50"})
	wantRow(all.rows[3], map[int]string{
		7: out1, 9: "JSAPI", 10: "REFUND", 13: "0.00", 16: refundNo, 17: "0.30", 18: "0.00", 19: "ORIGINAL",
		20: "SUCCESS", 23: "-0.00180", 24: "0.60%", 25: "0.00", 26: "0.30",
	})
	if !strings.HasPrefix(all.rows[3][14], "50000000") {
		t.Fatalf("退款记录的微信退款单号不正确: %q", all.rows[3][14])
	}

	// SUCCESS：只有支付记录，表头 20 列，汇总数据 4 列。
	success := download("bill_date="+cstDate()+"&bill_type=SUCCESS", false, 3)
	if n := len(success.rows[0]); n != 20 || success.rows[0][14] != "商品名称" || success.rows[0][19] != "费率备注" {
		t.Fatalf("SUCCESS 账单表头不正确: %d 列 %q", n, success.rows[0])
	}
	if len(success.rows) != 5 || len(success.rows[1]) != 20 || len(success.rows[2]) != 20 {
		t.Fatalf("SUCCESS 账单应有表头、2 条 20 列的支付记录、汇总表头与汇总数据: %q", success.rows)
	}
	wantRow(success.rows[1], map[int]string{10: "SUCCESS", 15: "Image形象店-深圳腾大-QQ公仔", 18: "0.60%", 19: "1.00", 20: ""})
	wantRow(success.rows[2], map[int]string{10: "SUCCESS", 19: "2.50"})
	if got := strings.Join(success.rows[4], ","); got != "2,3.50,0.02100,3.50" {
		t.Fatalf("SUCCESS 账单的汇总数据不正确: %s", got)
	}

	// REFUND：只有退款记录，表头 29 列，多出退款申请时间与退款成功时间。
	refundBill := download("bill_date="+cstDate()+"&bill_type=REFUND", false, 2)
	if n := len(refundBill.rows[0]); n != 29 || refundBill.rows[0][14] != "退款申请时间" || refundBill.rows[0][15] != "退款成功时间" {
		t.Fatalf("REFUND 账单表头不正确: %d 列 %q", n, refundBill.rows[0])
	}
	if len(refundBill.rows) != 4 || len(refundBill.rows[1]) != 29 {
		t.Fatalf("REFUND 账单应有 1 条 29 列的退款记录: %q", refundBill.rows)
	}
	wantRow(refundBill.rows[1], map[int]string{
		18: refundNo, 19: "0.30", 21: "ORIGINAL", 22: "SUCCESS", 25: "-0.00180", 27: "0.00", 28: "0.30",
	})
	if refundBill.rows[1][13] == "" || refundBill.rows[1][14] == "" || refundBill.rows[1][1] != h.merchant.AppIDs[0] {
		t.Fatalf("REFUND 账单应带退款申请时间、退款成功时间与公众账号 ID: %q", refundBill.rows[1])
	}
	wantRow(refundBill.rows[2], map[int]string{1: "总交易单数", 7: "申请退款总金额"})

	// tar_type=GZIP：下载到的是压缩后的账单。
	if gz := download("bill_date="+cstDate()+"&tar_type=GZIP", true, 4); strings.Join(gz.rows[0], ",") != tradeBillHeader {
		t.Fatalf("GZIP 账单解压后表头不正确: %q", gz.rows[0])
	}

	res := h.client.checkedDo(http.MethodGet, "/v3/bill/tradebill?bill_type=ALL", nil)
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "必须填写账单日期bill_date")
	wantDetail(t, res, "query", "bill_date")
	res = h.client.checkedDo(http.MethodGet, "/v3/bill/tradebill?bill_date=20260101&bill_type=ALL", nil)
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "账单日期bill_date格式不正确")
	res = h.client.checkedDo(http.MethodGet, "/v3/bill/tradebill?bill_date=2000-01-01&bill_type=ALL", nil)
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "仅支持申请三个月内的账单")
	res = h.client.checkedDo(http.MethodGet, "/v3/bill/tradebill?bill_date="+cstDate()+"&bill_type=X", nil)
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "账单类型bill_type只能为")
	res = h.client.checkedDo(http.MethodGet, "/v3/bill/tradebill?bill_date="+cstDate()+"&tar_type=ZIP", nil)
	h.wantSignedError(t, res, http.StatusBadRequest, "PARAM_ERROR", "tar_type")
	yesterday := time.Now().In(time.FixedZone("CST", 8*3600)).AddDate(0, 0, -1).Format("2006-01-02")
	res = h.client.checkedDo(http.MethodGet, "/v3/bill/tradebill?bill_date="+yesterday+"&bill_type=ALL", nil)
	h.wantSignedError(t, res, http.StatusBadRequest, "NO_STATEMENT_EXIST", "账单文件不存在")

	res = h.client.checkedDo(http.MethodGet, "/v3/billdownload/file?token=deadbeef", nil)
	h.wantSignedError(t, res, http.StatusBadRequest, "INVALID_REQUEST", "参数错误")

	// 账单只能被申请它的商户下载，换了商户返回 403 NO_AUTH。
	other, err := h.store.GenerateMerchant(sim.GenerateMerchantParams{MchID: "1900003333"})
	if err != nil {
		t.Fatalf("生成商户失败: %v", err)
	}
	otherKey, _ := sim.ParsePrivateKeyPEM([]byte(other.PrivateKeyPEM))
	res = h.newClient(other.MchID, other.SerialNo, otherKey).checkedDo(http.MethodGet, "/v3/billdownload/file?token="+all.token, nil)
	h.wantSignedError(t, res, http.StatusForbidden, "NO_AUTH", "权限异常")
}

func TestFaultInjection(t *testing.T) {
	h := newHarness(t, "")
	status, body := h.control(http.MethodPost, "/mock/api/faults", map[string]any{
		"method": "POST", "path_prefix": "/v3/pay/transactions/jsapi",
		"http_status": 500, "code": "SYSTEM_ERROR", "message": "系统繁忙，请稍后重试", "remaining": 1,
	})
	if status != http.StatusCreated {
		t.Fatalf("添加故障规则失败: %d %s", status, body)
	}
	out := nextOrder()
	res := h.client.do(http.MethodPost, "/v3/pay/transactions/jsapi", h.jsapiBody(out, 100), nil)
	h.wantSignedError(t, res, http.StatusInternalServerError, "SYSTEM_ERROR", "系统繁忙")
	wantJSON(t, h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", h.jsapiBody(out, 100)), http.StatusOK) // 规则只生效一次

	var faults struct {
		Faults []sim.Fault `json:"faults"`
	}
	h.controlJSON(http.MethodGet, "/mock/api/faults", nil, &faults)
	if len(faults.Faults) != 0 {
		t.Fatalf("用完的规则应被移除: %+v", faults.Faults)
	}

	h.control(http.MethodPost, "/mock/api/faults", map[string]any{"latency_ms": 150, "remaining": 1})
	start := time.Now()
	h.client.checkedDo(http.MethodGet, "/v3/certificates", nil)
	if elapsed := time.Since(start); elapsed < 140*time.Millisecond {
		t.Fatalf("延迟规则没有生效，耗时 %v", elapsed)
	}
	if status, body := h.control(http.MethodPost, "/mock/api/faults", map[string]any{}); status != http.StatusBadRequest || !strings.Contains(string(body), "至少需要填写一个") {
		t.Fatalf("没有效果的规则应被拒绝: %d %s", status, body)
	}
	if status, _ := h.control(http.MethodDelete, "/mock/api/faults/nope", nil); status != http.StatusNotFound {
		t.Fatalf("删除不存在的规则应返回 404: %d", status)
	}
}

func TestControlAPI(t *testing.T) {
	h := newHarness(t, "")
	var ov overview
	if status := h.controlJSON(http.MethodGet, "/mock/api/overview", nil, &ov); status != http.StatusOK {
		t.Fatalf("overview: %d", status)
	}
	if ov.Version != "test" || ov.BaseURL != h.simURL || ov.Platform.CertSerial != h.store.Platform().CertSerial ||
		ov.Settings.PlatformMode != sim.ModeCert || ov.ConsoleURL != h.simURL+"/mock/" {
		t.Fatalf("overview 不正确: %+v", ov)
	}
	out := nextOrder()
	h.prepay(out, 5)
	h.controlJSON(http.MethodGet, "/mock/api/overview", nil, &ov)
	if ov.Stats.Orders != 1 || ov.Stats.OrdersByState[sim.StateNotPay] != 1 {
		t.Fatalf("overview 统计不正确: %+v", ov.Stats)
	}

	var got struct {
		Settings sim.Settings `json:"settings"`
	}
	if status := h.controlJSON(http.MethodPatch, "/mock/api/settings", map[string]any{"auto_pay": true, "refund_result": "ABNORMAL"}, &got); status != http.StatusOK || !got.Settings.AutoPay || got.Settings.RefundResult != "ABNORMAL" {
		t.Fatalf("更新设置失败: %+v", got.Settings)
	}
	if status, body := h.control(http.MethodPut, "/mock/api/settings", map[string]any{"refund_result": "NOPE"}); status != http.StatusBadRequest || !strings.Contains(string(body), "refund_result") {
		t.Fatalf("非法设置应被拒绝: %d %s", status, body)
	}
	if status, body := h.control(http.MethodPatch, "/mock/api/settings", map[string]any{"auto-pay": true}); status != http.StatusBadRequest || !strings.Contains(string(body), "未知的设置项") {
		t.Fatalf("未知设置项应被拒绝: %d %s", status, body)
	}

	var merchants struct {
		Merchants []sim.Merchant `json:"merchants"`
	}
	h.controlJSON(http.MethodGet, "/mock/api/merchants", nil, &merchants)
	if len(merchants.Merchants) != 1 || merchants.Merchants[0].PrivateKeyPEM != "" {
		t.Fatalf("商户列表不应带私钥: %+v", merchants.Merchants)
	}
	var secret sim.Merchant
	h.controlJSON(http.MethodGet, "/mock/api/merchants/"+h.merchant.MchID+"/secret", nil, &secret)
	if secret.PrivateKeyPEM == "" || secret.CertificatePEM == "" {
		t.Fatal("生成的测试商户口令应能取回私钥与证书")
	}
	var generated sim.Merchant
	if status := h.controlJSON(http.MethodPost, "/mock/api/merchants/generate", map[string]any{"mchid": "1900007777"}, &generated); status != http.StatusCreated {
		t.Fatalf("生成商户失败: %d", status)
	}
	if len(generated.APIv3Key) != 32 || len(generated.SerialNo) != 40 || len(generated.AppIDs) != 1 || !generated.Generated {
		t.Fatalf("生成的商户信息不完整: %+v", generated)
	}
	if status, _ := h.control(http.MethodPost, "/mock/api/merchants/generate", map[string]any{"mchid": "1900007777"}); status != http.StatusBadRequest {
		t.Fatalf("重复生成同一商户应失败: %d", status)
	}
	// 生成的商户可以立即签名调用接口。
	genKey, _ := sim.ParsePrivateKeyPEM([]byte(generated.PrivateKeyPEM))
	wantJSON(t, h.newClient(generated.MchID, generated.SerialNo, genKey).checkedDo(http.MethodGet, "/v3/certificates", nil), http.StatusOK)

	var updated sim.Merchant
	h.controlJSON(http.MethodPut, "/mock/api/merchants/1900007777", map[string]any{"label": "新名字", "appids": []string{"wx1"}}, &updated)
	if updated.Label != "新名字" || len(updated.AppIDs) != 1 || updated.AppIDs[0] != "wx1" {
		t.Fatalf("更新商户失败: %+v", updated)
	}
	// 控制台表单把 appids 作为逗号分隔的字符串提交，登记与更新两个接口都要接受。
	if status, body := h.control(http.MethodPut, "/mock/api/merchants/1900007777", map[string]any{"appids": "wx2,wx3", "refund_notify_url": "https://example.com/refund"}); status != http.StatusOK {
		t.Fatalf("用字符串更新 appids 失败: %d %s", status, body)
	}
	h.controlJSON(http.MethodGet, "/mock/api/merchants/1900007777", nil, &updated)
	if len(updated.AppIDs) != 2 || updated.AppIDs[1] != "wx3" || updated.RefundNotifyURL != "https://example.com/refund" {
		t.Fatalf("更新后的商户不正确: %+v", updated)
	}
	if status, body := h.control(http.MethodPut, "/mock/api/merchants/1900007777", map[string]any{"appids": 123}); status != http.StatusBadRequest || !strings.Contains(string(body), "appids") {
		t.Fatalf("appids 类型错误应被拒绝: %d %s", status, body)
	}
	if status, body := h.control(http.MethodPost, "/mock/api/merchants", map[string]any{"mchid": "1900008888", "appids": 123}); status != http.StatusBadRequest || !strings.Contains(string(body), "appids 必须是") {
		t.Fatalf("登记商户时 appids 类型错误应被拒绝: %d %s", status, body)
	}
	h.controlJSON(http.MethodGet, "/mock/api/merchants/1900007777/secret", nil, &updated)
	if updated.PrivateKeyPEM != generated.PrivateKeyPEM || updated.CertificatePEM != generated.CertificatePEM {
		t.Fatal("更新商户不应丢失私钥与证书")
	}
	if status, _ := h.control(http.MethodDelete, "/mock/api/merchants/1900007777", nil); status != http.StatusNoContent {
		t.Fatalf("删除商户失败: %d", status)
	}
	if status, _ := h.control(http.MethodGet, "/mock/api/merchants/1900007777", nil); status != http.StatusNotFound {
		t.Fatalf("删除后不应再查到商户: %d", status)
	}

	// 控制台与静态资源。
	status, header, page := fetch(t, h.simURL+"/mock/")
	if status != http.StatusOK || !strings.HasPrefix(header.Get("Content-Type"), "text/html") || !strings.Contains(page, "微信支付模拟器") {
		t.Fatalf("控制台页面异常: status=%d", status)
	}
	for path, contentType := range map[string]string{
		"/mock/static/console.js":  "text/javascript",
		"/mock/static/console.css": "text/css",
		"/mock/cashier.html":       "text/html",
	} {
		status, header, _ := fetch(t, h.simURL+path)
		if status != http.StatusOK || !strings.HasPrefix(header.Get("Content-Type"), contentType) {
			t.Fatalf("%s 异常: status=%d content-type=%q", path, status, header.Get("Content-Type"))
		}
	}
	if status, _, _ := fetch(t, h.simURL+"/mock/static/..%2Fgo.mod"); status != http.StatusNotFound && status != http.StatusBadRequest {
		t.Fatalf("路径穿越应被拒绝: %d", status)
	}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := noRedirect.Get(h.simURL + "/")
	if err != nil || res.StatusCode != http.StatusFound || res.Header.Get("Location") != "/mock/" {
		t.Fatalf("根路径应跳转到控制台: %v %+v", err, res)
	}
	res.Body.Close()

	var logs struct {
		Logs []sim.RequestLog `json:"logs"`
	}
	h.controlJSON(http.MethodGet, "/mock/api/logs", nil, &logs)
	var sawPrepay bool
	for _, l := range logs.Logs {
		if l.Path == "/v3/pay/transactions/jsapi" {
			sawPrepay = l.SignState == sim.SignVerified && l.Status == http.StatusOK && l.RequestBody != "" && strings.Contains(l.ResponseBody, "prepay_id")
		}
	}
	if len(logs.Logs) == 0 || !sawPrepay {
		t.Fatalf("请求日志应记录已验签的下单请求及其请求体与应答体，共 %d 条", len(logs.Logs))
	}

	if status, _ := h.control(http.MethodPost, "/mock/api/reset", nil); status != http.StatusNoContent {
		t.Fatalf("清空失败: %d", status)
	}
	h.controlJSON(http.MethodGet, "/mock/api/overview", nil, &ov)
	if ov.Stats.Orders != 0 || ov.Stats.Events != 0 || ov.Stats.Merchants != 1 {
		t.Fatalf("清空后统计不正确: %+v", ov.Stats)
	}
}
