package server

import (
	"bytes"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

// harness 启动一个内存态的模拟器、一个接收回调的假商户服务，并生成一套测试商户密钥。
type harness struct {
	t        *testing.T
	store    *sim.Store
	server   *Server
	simURL   string
	recv     *notifyReceiver
	merchant *sim.Merchant
	key      *rsa.PrivateKey
	client   *wxClient
}

func newHarness(t *testing.T, settingsJSON string) *harness {
	t.Helper()
	opts := sim.Options{}
	if settingsJSON != "" {
		opts.SettingsJSON = []byte(settingsJSON)
	}
	st, err := sim.New(opts)
	if err != nil {
		t.Fatalf("sim.New: %v", err)
	}
	// 模拟器逐条打印 /v3 请求日志，测试里不需要。
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	server := New(st, "test")
	ts := httptest.NewServer(server.Handler())
	recv := newNotifyReceiver(t)
	m, genErr := st.GenerateMerchant(sim.GenerateMerchantParams{})
	if genErr != nil {
		t.Fatalf("GenerateMerchant: %v", genErr)
	}
	key, err := sim.ParsePrivateKeyPEM([]byte(m.PrivateKeyPEM))
	if err != nil {
		t.Fatalf("ParsePrivateKeyPEM: %v", err)
	}
	h := &harness{t: t, store: st, server: server, simURL: ts.URL, recv: recv, merchant: m, key: key}
	h.client = h.newClient(m.MchID, m.SerialNo, key)
	t.Cleanup(func() {
		ts.Close()
		recv.close()
		server.Close()
	})
	return h
}

// newClient 按真实商户 SDK 的方式签名请求；默认用平台证书验应答签名。
func (h *harness) newClient(mchid, serial string, key *rsa.PrivateKey) *wxClient {
	return &wxClient{
		t:          h.t,
		base:       h.simURL,
		mchID:      mchid,
		serial:     serial,
		key:        key,
		platSerial: h.store.Platform().CertSerial,
		platKey:    platformCertKey(h.t, h.store),
	}
}

func platformCertKey(t *testing.T, st *sim.Store) *rsa.PublicKey {
	t.Helper()
	certPEM := st.Platform().CertPEM
	pub, _, err := sim.ParsePublicKeyPEM([]byte(certPEM))
	if err != nil {
		t.Fatalf("parse platform cert: %v", err)
	}
	return pub
}

// ---------- 商户侧客户端 ----------

type wxClient struct {
	t          *testing.T
	base       string
	mchID      string
	serial     string
	key        *rsa.PrivateKey
	platSerial string
	platKey    *rsa.PublicKey
}

type wxResponse struct {
	status int
	header http.Header
	body   []byte
}

type reqOpt struct {
	tamperBody   []byte // 实际发出的请求体与签名时不一致
	badSignature bool   // 把签名末尾改掉
	noAuth       bool   // 不带 Authorization
	timestamp    int64  // 0 表示当前时间
	serial       string // 覆盖签名头里的证书序列号
	mchid        string // 覆盖签名头里的商户号
	headers      map[string]string
	noUserAgent  bool // 不带 User-Agent
}

// do 发出一个带签名的 /v3 请求，请求头的拼法与官方 SDK 一致。
func (c *wxClient) do(method, path string, body []byte, opt *reqOpt) wxResponse {
	c.t.Helper()
	if opt == nil {
		opt = &reqOpt{}
	}
	timestamp := opt.timestamp
	if timestamp == 0 {
		timestamp = time.Now().Unix()
	}
	nonce := sim.NewNonce(32)
	message := fmt.Sprintf("%s\n%s\n%d\n%s\n%s\n", method, path, timestamp, nonce, body)
	signature, err := sim.SignSHA256WithRSA(c.key, message)
	if err != nil {
		c.t.Fatalf("sign: %v", err)
	}
	mchid, serial := c.mchID, c.serial
	if opt.mchid != "" {
		mchid = opt.mchid
	}
	if opt.serial != "" {
		serial = opt.serial
	}
	if opt.badSignature {
		signature = signature[:len(signature)-6] + "AAAAAA"
	}
	payload := body
	if opt.tamperBody != nil {
		payload = opt.tamperBody
	}
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(payload))
	if err != nil {
		c.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if opt.noUserAgent {
		// Go 的 HTTP 客户端在没有 User-Agent 时会自动补一个，显式置空才会真的不带。
		req.Header["User-Agent"] = []string{""}
	} else {
		req.Header.Set("User-Agent", "harness")
	}
	if !opt.noAuth {
		req.Header.Set("Authorization", fmt.Sprintf(`%s mchid="%s",nonce_str="%s",timestamp="%d",serial_no="%s",signature="%s"`,
			sim.SignatureType, mchid, nonce, timestamp, serial, signature))
	}
	for k, v := range opt.headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	if err != nil {
		c.t.Fatalf("read response: %v", err)
	}
	return wxResponse{status: res.StatusCode, header: res.Header, body: got}
}

// verify 校验应答头里的平台签名，方式与官方 SDK 的应答校验一致。
func (c *wxClient) verify(res wxResponse) error {
	signature := res.header.Get("Wechatpay-Signature")
	if signature == "" {
		return fmt.Errorf("缺少 Wechatpay-Signature，应答头: %v", res.header)
	}
	if got := res.header.Get("Wechatpay-Serial"); got != c.platSerial {
		return fmt.Errorf("Wechatpay-Serial = %q, 期望 %q", got, c.platSerial)
	}
	timestamp, nonce := res.header.Get("Wechatpay-Timestamp"), res.header.Get("Wechatpay-Nonce")
	if timestamp == "" || nonce == "" {
		return fmt.Errorf("应答缺少时间戳或随机串: %v", res.header)
	}
	return sim.VerifySHA256WithRSA(c.platKey, fmt.Sprintf("%s\n%s\n%s\n", timestamp, nonce, res.body), signature)
}

// checkedDo 发请求并要求应答签名正确。
func (c *wxClient) checkedDo(method, path string, body []byte) wxResponse {
	c.t.Helper()
	res := c.do(method, path, body, nil)
	if err := c.verify(res); err != nil {
		c.t.Fatalf("%s %s 应答验签失败: %v", method, path, err)
	}
	return res
}

// notifyEnvelope 是回调通知的信封。
type notifyEnvelope struct {
	ID           string `json:"id"`
	CreateTime   string `json:"create_time"`
	ResourceType string `json:"resource_type"`
	EventType    string `json:"event_type"`
	Summary      string `json:"summary"`
	Resource     struct {
		OriginalType   string `json:"original_type"`
		Algorithm      string `json:"algorithm"`
		Ciphertext     string `json:"ciphertext"`
		AssociatedData string `json:"associated_data"`
		Nonce          string `json:"nonce"`
	} `json:"resource"`
}

// parseNotify 像商户 SDK 一样验签并解密一条回调，返回信封与解密后的明文。
func (c *wxClient) parseNotify(rq receivedNotify, apiV3Key string) (notifyEnvelope, []byte) {
	c.t.Helper()
	timestamp := rq.header.Get("Wechatpay-Timestamp")
	nonce := rq.header.Get("Wechatpay-Nonce")
	signature := rq.header.Get("Wechatpay-Signature")
	if got := rq.header.Get("Wechatpay-Serial"); got != c.platSerial {
		c.t.Fatalf("回调 Wechatpay-Serial = %q, 期望 %q", got, c.platSerial)
	}
	if got := rq.header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		c.t.Fatalf("回调 Content-Type = %q", got)
	}
	message := fmt.Sprintf("%s\n%s\n%s\n", timestamp, nonce, rq.body)
	if err := sim.VerifySHA256WithRSA(c.platKey, message, signature); err != nil {
		c.t.Fatalf("回调验签失败: %v", err)
	}
	if delta := time.Since(time.Unix(mustAtoi(c.t, timestamp), 0)); delta > time.Minute || delta < -time.Minute {
		c.t.Fatalf("回调时间戳偏离当前时间: %s", delta)
	}
	var env notifyEnvelope
	if err := json.Unmarshal(rq.body, &env); err != nil {
		c.t.Fatalf("回调报文不是 JSON: %v\n%s", err, rq.body)
	}
	if env.ResourceType != "encrypt-resource" || env.Resource.Algorithm != "AEAD_AES_256_GCM" {
		c.t.Fatalf("回调 resource_type / algorithm 不正确: %+v", env)
	}
	if _, err := time.Parse(time.RFC3339, env.CreateTime); err != nil {
		c.t.Fatalf("回调 create_time 不是 RFC3339: %q", env.CreateTime)
	}
	plain, err := sim.DecryptAES256GCM(apiV3Key, env.Resource.AssociatedData, env.Resource.Nonce, env.Resource.Ciphertext)
	if err != nil {
		c.t.Fatalf("回调解密失败: %v", err)
	}
	return env, []byte(plain)
}

func mustAtoi(t *testing.T, s string) int64 {
	t.Helper()
	var n int64
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		t.Fatalf("时间戳 %q 不是整数: %v", s, err)
	}
	return n
}

// ---------- 回调接收端（假商户服务） ----------

type receivedNotify struct {
	header http.Header
	body   []byte
	at     time.Time
}

type notifyReceiver struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	got      []receivedNotify
	failN    int // 接下来多少个请求返回失败
	failCode int
}

func newNotifyReceiver(t *testing.T) *notifyReceiver {
	r := &notifyReceiver{t: t, failCode: http.StatusInternalServerError}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.got = append(r.got, receivedNotify{header: req.Header.Clone(), body: body, at: time.Now()})
		fail := r.failN > 0
		if fail {
			r.failN--
		}
		code := r.failCode
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"code":"FAIL","message":"系统繁忙"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":"SUCCESS","message":"成功"}`))
	}))
	return r
}

func (r *notifyReceiver) url() string { return r.srv.URL + "/wechat/notify" }

func (r *notifyReceiver) failNext(n, code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failN, r.failCode = n, code
}

// wait 等到至少 n 条回调，返回已收到的全部回调。
func (r *notifyReceiver) wait(t *testing.T, n int) []receivedNotify {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		count := len(r.got)
		r.mu.Unlock()
		if count >= n {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.got) < n {
		t.Fatalf("等待第 %d 条回调超时，实际收到 %d 条", n, len(r.got))
	}
	out := make([]receivedNotify, len(r.got))
	copy(out, r.got)
	return out
}

func (r *notifyReceiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

func (r *notifyReceiver) close() { r.srv.Close() }

// ---------- 断言辅助 ----------

func decode(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("应答不是 JSON 对象: %v\n%s", err, body)
	}
	return m
}

func wantJSON(t *testing.T, res wxResponse, status int) map[string]any {
	t.Helper()
	if res.status != status {
		t.Fatalf("状态码 = %d, 期望 %d，应答: %s", res.status, status, res.body)
	}
	return decode(t, res.body)
}

func wantError(t *testing.T, res wxResponse, status int, code, message string) {
	t.Helper()
	m := wantJSON(t, res, status)
	if m["code"] != code {
		t.Fatalf("code = %v, 期望 %q，应答: %s", m["code"], code, res.body)
	}
	if !strings.Contains(fmt.Sprint(m["message"]), message) {
		t.Fatalf("message = %v, 期望包含 %q", m["message"], message)
	}
	// 真实的错误应答只有 code、message，以及指出错误参数位置的 detail。
	for key := range m {
		if key != "code" && key != "message" && key != "detail" {
			t.Fatalf("错误应答出现多余的字段 %q: %s", key, res.body)
		}
	}
}

// wantDetail 要求错误应答的 detail 指向给定的参数，返回 detail 节点。
func wantDetail(t *testing.T, res wxResponse, location, field string) map[string]any {
	t.Helper()
	m := decode(t, res.body)
	detail, ok := m["detail"].(map[string]any)
	if !ok {
		t.Fatalf("错误应答缺少 detail: %s", res.body)
	}
	if detail["location"] != location || detail["field"] != field {
		t.Fatalf("detail.location / field = %v / %v，期望 %s %s: %s", detail["location"], detail["field"], location, field, res.body)
	}
	if detail["issue"] == "" || detail["issue"] != m["message"] {
		t.Fatalf("detail.issue 应与 message 一致: %s", res.body)
	}
	return detail
}

func sub(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("字段 %q 不是对象: %v", key, m[key])
	}
	return v
}

func wantStr(t *testing.T, m map[string]any, key, want string) {
	t.Helper()
	got, _ := m[key].(string)
	if got != want {
		t.Fatalf("%s = %q, 期望 %q", key, got, want)
	}
}

func wantNum(t *testing.T, m map[string]any, key string, want float64) {
	t.Helper()
	got, ok := m[key].(float64)
	if !ok || got != want {
		t.Fatalf("%s = %v, 期望 %v", key, m[key], want)
	}
}

func wantAbsent(t *testing.T, m map[string]any, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if _, ok := m[key]; ok {
			t.Fatalf("不期望出现字段 %q: %v", key, m[key])
		}
	}
}

// control 调用控制 API。
func (h *harness) control(method, path string, body any) (int, []byte) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		blob, _ := json.Marshal(body)
		rd = bytes.NewReader(blob)
	}
	req, err := http.NewRequest(method, h.simURL+path, rd)
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	got, _ := io.ReadAll(res.Body)
	return res.StatusCode, got
}

func (h *harness) controlJSON(method, path string, body any, out any) int {
	h.t.Helper()
	status, got := h.control(method, path, body)
	if out != nil && len(got) > 0 {
		if err := json.Unmarshal(got, out); err != nil {
			h.t.Fatalf("%s %s 应答不是 JSON: %v\n%s", method, path, err, got)
		}
	}
	return status
}

var orderSeq int

// nextOrder 生成一个不重复的商户订单号。
func nextOrder() string {
	orderSeq++
	return fmt.Sprintf("ORDER%08d%06d", time.Now().UnixNano()%1e8, orderSeq)
}

// jsapiBody 构造 JSAPI 下单请求体。
func (h *harness) jsapiBody(outTradeNo string, total int64) []byte {
	h.t.Helper()
	blob, _ := json.Marshal(map[string]any{
		"appid":        h.merchant.AppIDs[0],
		"mchid":        h.merchant.MchID,
		"description":  "Image形象店-深圳腾大-QQ公仔",
		"out_trade_no": outTradeNo,
		"notify_url":   h.recv.url(),
		"amount":       map[string]any{"total": total, "currency": "CNY"},
		"payer":        map[string]any{"openid": "oUpF8uMuAJO_M2pxb1Q9zNjWeS6"},
	})
	return blob
}

// prepay 下单并返回 prepay_id。
func (h *harness) prepay(outTradeNo string, total int64) string {
	h.t.Helper()
	res := h.client.checkedDo(http.MethodPost, "/v3/pay/transactions/jsapi", h.jsapiBody(outTradeNo, total))
	m := wantJSON(h.t, res, http.StatusOK)
	if len(m) != 1 {
		h.t.Fatalf("下单应答应只有 prepay_id: %s", res.body)
	}
	prepayID, _ := m["prepay_id"].(string)
	if !strings.HasPrefix(prepayID, "wx") || len(prepayID) < 30 {
		h.t.Fatalf("prepay_id 格式不对: %q", prepayID)
	}
	return prepayID
}

func (h *harness) queryOrder(outTradeNo string) map[string]any {
	h.t.Helper()
	path := "/v3/pay/transactions/out-trade-no/" + outTradeNo + "?mchid=" + h.merchant.MchID
	res := h.client.checkedDo(http.MethodGet, path, nil)
	return wantJSON(h.t, res, http.StatusOK)
}

func refundBody(outTradeNo, outRefundNo string, total, refund int64) []byte {
	blob, _ := json.Marshal(map[string]any{
		"out_trade_no":  outTradeNo,
		"out_refund_no": outRefundNo,
		"reason":        "商品已售完",
		"amount":        map[string]any{"refund": refund, "total": total, "currency": "CNY"},
	})
	return blob
}
