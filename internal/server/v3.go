package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

const (
	jsonContentType = "application/json; charset=utf-8"
	textContentType = "text/plain; charset=utf-8"
	maxBodySize     = 8 << 20
	maxLogBody      = 4096
)

// v3Handler 是一个已通过验签的 /v3 接口实现，param 是路径中的参数段。
type v3Handler func(r *http.Request, param string, body []byte, m *sim.Merchant) (int, any)

// rawResponse 用于非 JSON 应答（账单文件）。Signed 为 false 的应答不带签名头，
// 下载账单的应答就是如此：官方说明其响应头里没有签名值，商户应跳过验签。
type rawResponse struct {
	Body        []byte
	ContentType string
	Signed      bool
}

// v3Result 是一次接口调用的应答。
type v3Result struct {
	status      int
	payload     []byte
	contentType string
	signed      bool   // 是否带微信支付的签名头
	probe       bool   // 使用签名探测的错误签名
	serialHint  string // 请求头 Wechatpay-Serial，声明希望用哪把平台密钥签名
}

func signedResult(status int, payload []byte) v3Result {
	return v3Result{status: status, payload: payload, contentType: jsonContentType, signed: true}
}

var authPairRe = regexp.MustCompile(`([a-zA-Z_]+)="([^"]*)"`)

// parseAuthorization 解析 Authorization 请求头：
// WECHATPAY2-SHA256-RSA2048 mchid="..",nonce_str="..",signature="..",timestamp="..",serial_no=".."
func parseAuthorization(h string) (*sim.AuthInfo, *sim.Error) {
	const prefix = sim.SignatureType + " "
	if strings.TrimSpace(h) == "" {
		return nil, sim.ErrSign("缺少Authorization请求头")
	}
	if !strings.HasPrefix(h, prefix) {
		return nil, sim.ErrSign("Authorization类型不正确，应为" + sim.SignatureType)
	}
	fields := map[string]string{}
	for _, m := range authPairRe.FindAllStringSubmatch(h[len(prefix):], -1) {
		fields[m[1]] = m[2]
	}
	a := &sim.AuthInfo{
		MchID:     fields["mchid"],
		Nonce:     fields["nonce_str"],
		Signature: fields["signature"],
		Timestamp: fields["timestamp"],
		SerialNo:  fields["serial_no"],
	}
	if a.MchID == "" || a.Nonce == "" || a.Signature == "" || a.Timestamp == "" || a.SerialNo == "" {
		return nil, sim.ErrSign("Authorization字段不完整")
	}
	return a, nil
}

// handleV3 处理所有 /v3/ 请求：验签、路由、应答签名、记录日志。
func (s *Server) handleV3(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	entry := sim.RequestLog{Time: start, Method: r.Method, Path: r.URL.RequestURI(), SignState: sim.SignNone}

	body := []byte{}
	if r.Body != nil {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodySize))
		body = data
		if err != nil {
			status, payload, _ := errorResponse(http.StatusRequestEntityTooLarge, "PARAM_ERROR", "请求体过大")
			s.writeSigned(w, signedResult(status, payload), "")
			return
		}
	}
	entry.RequestBody = truncate(string(body), maxLogBody)

	res := s.serveV3(r, body, &entry)
	res.serialHint = r.Header.Get("Wechatpay-Serial")
	s.writeSigned(w, res, sim.NewNonce(32))
	entry.Probe = res.probe

	entry.Status = res.status
	entry.ResponseBody = truncate(string(res.payload), maxLogBody)
	entry.LatencyMS = time.Since(start).Milliseconds()
	s.store.AddLog(entry)
	if entry.SignState != sim.SignVerified {
		slog.Warn("微信支付接口", "method", r.Method, "path", entry.Path, "status", res.status,
			"mchid", entry.MchID, "sign", entry.SignState, "ms", entry.LatencyMS)
		return
	}
	slog.Info("微信支付接口", "method", r.Method, "path", entry.Path, "status", res.status,
		"mchid", entry.MchID, "ms", entry.LatencyMS)
}

// errorResponse 构造一个带签名的 JSON 错误应答。
func errorResponse(status int, code, message string) (int, []byte, string) {
	payload, _ := json.Marshal(&sim.Error{Status: status, Code: code, Message: message})
	return status, payload, jsonContentType
}

// failed 把网关错误输出为带签名的应答。
func failed(e *sim.Error) v3Result {
	payload, _ := json.Marshal(e)
	return signedResult(e.Status, payload)
}

// serveV3 完成一次接口调用并生成应答。
func (s *Server) serveV3(r *http.Request, body []byte, entry *sim.RequestLog) v3Result {
	settings := s.store.Settings()
	if latency := settings.Latency(); latency > 0 {
		time.Sleep(latency)
	}

	probe := false
	if f := s.store.ConsumeFault(r.Method, r.URL.Path); f != nil {
		if f.LatencyMS > 0 {
			time.Sleep(time.Duration(f.LatencyMS) * time.Millisecond)
		}
		if f.HTTPStatus != 0 {
			code, message := f.Code, f.Message
			if code == "" {
				code = "SYSTEM_ERROR"
			}
			if message == "" {
				message = "系统繁忙，请稍后重试"
			}
			status, payload, _ := errorResponse(f.HTTPStatus, code, message)
			return signedResult(status, payload)
		}
		probe = f.ProbeSignature
	}
	// 微信支付很可能会拒绝处理不带 User-Agent 的请求，严格模式下照此处理。
	if settings.StrictSign && r.Header.Get("User-Agent") == "" {
		status, payload, _ := errorResponse(400, "INVALID_REQUEST", "HTTP请求头缺少User-Agent")
		return signedResult(status, payload)
	}

	segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(segs) < 2 || segs[0] != "v3" {
		status, payload, _ := errorResponse(404, "NOT_FOUND", "接口不存在: "+r.URL.Path)
		return signedResult(status, payload)
	}
	handler, param, method, ok := s.resolve(segs[1:])
	if !ok {
		status, payload, _ := errorResponse(404, "NOT_FOUND", "接口不存在: "+r.URL.Path+"（模拟器尚未实现该接口）")
		return signedResult(status, payload)
	}
	if r.Method != method {
		status, payload, _ := errorResponse(405, "INVALID_REQUEST", "不支持的请求方法: "+r.Method)
		return signedResult(status, payload)
	}

	auth, aerr := parseAuthorization(r.Header.Get("Authorization"))
	if aerr != nil {
		return failed(aerr)
	}
	entry.MchID, entry.SerialNo = auth.MchID, auth.SerialNo
	m, signState, merr := s.store.Authenticate(*auth, r.Method, r.URL.RequestURI(), body, time.Now())
	entry.SignState = signState
	if merr != nil {
		return failed(merr)
	}

	status, out := handler(r, param, body, m)
	if raw, ok := out.(rawResponse); ok {
		return v3Result{status: status, payload: raw.Body, contentType: raw.ContentType, signed: raw.Signed, probe: probe}
	}
	if out == nil {
		return v3Result{status: status, contentType: jsonContentType, signed: true, probe: probe}
	}
	if e, ok := out.(*sim.Error); ok {
		return failed(e)
	}
	payload, err := json.Marshal(out)
	if err != nil {
		status, payload, _ := errorResponse(500, "SYSTEM_ERROR", "系统错误")
		return signedResult(status, payload)
	}
	return v3Result{status: status, payload: payload, contentType: jsonContentType, signed: true, probe: probe}
}

// resolve 把去掉 /v3/ 前缀后的路径段匹配到接口，返回路径参数与允许的方法。
func (s *Server) resolve(segs []string) (handler v3Handler, param, method string, ok bool) {
	n := len(segs)
	last := segs[n-1]
	is := func(i int, want string) bool { return i < n && segs[i] == want }
	if n == 3 && is(0, "pay") && is(1, "transactions") {
		if scene := sceneOf(last); scene != "" {
			return s.prepay(scene), "", http.MethodPost, true
		}
		return nil, "", "", false
	}
	if n == 4 && is(0, "pay") && is(1, "transactions") && is(2, "out-trade-no") {
		return s.queryOrder(false), last, http.MethodGet, true
	}
	if n == 4 && is(0, "pay") && is(1, "transactions") && is(2, "id") {
		return s.queryOrder(true), last, http.MethodGet, true
	}
	if n == 5 && is(0, "pay") && is(1, "transactions") && is(2, "out-trade-no") && is(4, "close") {
		return s.closeOrder, segs[3], http.MethodPost, true
	}
	if n == 3 && is(0, "refund") && is(1, "domestic") && is(2, "refunds") {
		return s.createRefund, "", http.MethodPost, true
	}
	if n == 4 && is(0, "refund") && is(1, "domestic") && is(2, "refunds") {
		return s.queryRefund, last, http.MethodGet, true
	}
	if n == 1 && is(0, "certificates") {
		return s.certificates, "", http.MethodGet, true
	}
	if n == 2 && is(0, "bill") && is(1, "tradebill") {
		return s.tradeBill, "", http.MethodGet, true
	}
	if n == 2 && is(0, "billdownload") && is(1, "file") {
		return s.downloadBill, "", http.MethodGet, true
	}
	return nil, "", "", false
}

func sceneOf(seg string) string {
	switch seg {
	case "jsapi":
		return sim.SceneJSAPI
	case "app":
		return sim.SceneApp
	case "h5":
		return sim.SceneH5
	case "native":
		return sim.SceneNative
	}
	return ""
}

// writeSigned 输出 /v3/ 应答。除下载账单外的应答都带微信支付的签名头，结构与真实网关一致；
// Request-ID 是请求标识，方便在日志里对照。
func (s *Server) writeSigned(w http.ResponseWriter, res v3Result, requestID string) {
	h := w.Header()
	h.Set("Content-Type", res.contentType)
	if requestID != "" {
		h.Set("Request-ID", requestID)
	}
	if res.signed {
		key := s.store.Platform().SigningKey(res.serialHint, s.store.Settings().PlatformMode)
		timestamp := time.Now().Unix()
		nonce := sim.NewNonce(32)
		var signature string
		if res.probe {
			// 签名探测：用一个不可能验签通过的签名值，检验商户是否会舍弃这个应答。
			signature = sim.SignTestPrefix + sim.NewNonce(32)
		} else {
			var err error
			if signature, err = sim.SignSHA256WithRSA(key.Key, fmt.Sprintf("%d\n%s\n%s\n", timestamp, nonce, res.payload)); err != nil {
				slog.Error("应答签名失败", "err", err)
				errorPayload, _ := json.Marshal(&sim.Error{Status: 500, Code: "SYSTEM_ERROR", Message: "系统错误"})
				res = signedResult(500, errorPayload)
				timestamp, nonce = time.Now().Unix(), sim.NewNonce(32)
			}
		}
		h.Set("Wechatpay-Serial", key.Serial)
		h.Set("Wechatpay-Nonce", nonce)
		h.Set("Wechatpay-Timestamp", strconv.FormatInt(timestamp, 10))
		if signature != "" {
			h.Set("Wechatpay-Signature", signature)
		}
	}
	w.WriteHeader(res.status)
	if res.status != http.StatusNoContent && len(res.payload) > 0 {
		_, _ = w.Write(res.payload)
	}
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + fmt.Sprintf("...（已截断，共 %d 字节）", len(s))
}
