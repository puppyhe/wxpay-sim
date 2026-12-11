package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

// amountInt 是金额这类整数字段：只接受 JSON 数字字面量里的整数。
// 不合法的值不会让解析失败，而是记为 OK=false，由校验逻辑给出具体的错误信息。
type amountInt struct {
	Value int64
	OK    bool
}

func (n *amountInt) UnmarshalJSON(data []byte) error {
	value, err := strconv.ParseInt(string(data), 10, 64)
	*n = amountInt{Value: value, OK: err == nil}
	return nil
}

// amountRequest 是下单请求里的 amount 节点。
type amountRequest struct {
	Total    *amountInt `json:"total"`
	Currency string     `json:"currency"`
}

// prepayRequest 是下单请求体，四种支付场景共用。
type prepayRequest struct {
	Appid       string         `json:"appid"`
	Mchid       string         `json:"mchid"`
	Description string         `json:"description"`
	OutTradeNo  string         `json:"out_trade_no"`
	TimeExpire  string         `json:"time_expire"`
	Attach      string         `json:"attach"`
	NotifyURL   string         `json:"notify_url"`
	GoodsTag    string         `json:"goods_tag"`
	Amount      *amountRequest `json:"amount"`
	Payer       *struct {
		Openid string `json:"openid"`
	} `json:"payer"`
	SceneInfo *struct {
		PayerClientIP string `json:"payer_client_ip"`
		DeviceID      string `json:"device_id"`
		H5Info        *struct {
			Type string `json:"type"`
		} `json:"h5_info"`
	} `json:"scene_info"`
}

type prepayResponse struct {
	PrepayID string `json:"prepay_id"`
}

type nativeResponse struct {
	CodeURL string `json:"code_url"`
}

// h5Response：H5 下单的支付跳转链接 h5_url 在应答的顶层。
// 需要跳回商户页面时，由商户自己在 h5_url 后面拼接 redirect_url。
type h5Response struct {
	H5URL string `json:"h5_url"`
}

var (
	// 商户订单号：6-32 个字符，数字、大小写字母与 _-|*。
	outTradeNoRe = regexp.MustCompile(`^[0-9a-zA-Z_\-|*]{6,32}$`)
	// 商户退款单号：不超过 64 个字节，数字、大小写字母与 _-|*@。
	outRefundNoRe = regexp.MustCompile(`^[0-9a-zA-Z_\-|*@]{1,64}$`)
)

var h5SceneTypes = map[string]bool{"iOS": true, "Android": true, "Wap": true}

// decodeJSON 解析 JSON 请求体。
func decodeJSON(body []byte, v any) *sim.Error {
	if len(body) == 0 {
		return sim.ErrParam("请求参数不能为空")
	}
	if err := json.Unmarshal(body, v); err != nil {
		return sim.ErrParam("请求参数解析失败")
	}
	return nil
}

// rawSceneInfo 取出请求体里 scene_info 的原文：查单应答与支付通知要把它原样返回。
func rawSceneInfo(body []byte) json.RawMessage {
	var req struct {
		SceneInfo json.RawMessage `json:"scene_info"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil
	}
	raw := bytes.TrimSpace(req.SceneInfo)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || !json.Valid(raw) {
		return nil
	}
	return raw
}

func validateNotifyURL(raw string, st sim.Settings) *sim.Error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return sim.ErrBodyParam("/notify_url", raw, "通知地址notify_url不合法")
	}
	// 官方要求 notify_url 必须是 https 且不能带查询串；本地联调常用 http，所以只在严格模式下检查。
	if st.StrictNotifyURL && u.Scheme != "https" {
		return sim.ErrBodyParam("/notify_url", raw, "通知地址notify_url必须为https地址")
	}
	if st.StrictNotifyURL && u.RawQuery != "" {
		return sim.ErrBodyParam("/notify_url", raw, "通知地址notify_url不能携带查询串")
	}
	return nil
}

// validatePrepay 校验下单参数，返回订单金额（分）。
func validatePrepay(req *prepayRequest, scene string, st sim.Settings) (int64, *sim.Error) {
	switch {
	case req.Mchid == "":
		return 0, sim.ErrBodyParam("/mchid", "", "必须填写商户号mchid")
	case req.Appid == "":
		return 0, sim.ErrBodyParam("/appid", "", "必须填写应用ID appid")
	case req.OutTradeNo == "":
		return 0, sim.ErrBodyParam("/out_trade_no", "", "必须填写商户订单号out_trade_no")
	case !outTradeNoRe.MatchString(req.OutTradeNo):
		return 0, sim.ErrBodyParam("/out_trade_no", req.OutTradeNo, "商户订单号out_trade_no长度必须在6到32个字符之间，且只能包含数字、大小写字母_-|*")
	case req.Description == "":
		return 0, sim.ErrBodyParam("/description", "", "必须填写商品描述description")
	case len([]rune(req.Description)) > 127:
		return 0, sim.ErrBodyParam("/description", req.Description, "商品描述description长度不能超过127个字符")
	case len([]rune(req.Attach)) > 128:
		return 0, sim.ErrBodyParam("/attach", req.Attach, "附加数据attach长度不能超过128个字符")
	case req.NotifyURL == "":
		return 0, sim.ErrBodyParam("/notify_url", "", "必须填写通知地址notify_url")
	}
	if e := validateNotifyURL(req.NotifyURL, st); e != nil {
		return 0, e
	}
	if req.Amount == nil || req.Amount.Total == nil {
		return 0, sim.ErrBodyParam("/amount/total", "", "必须填写订单总金额amount.total")
	}
	if !req.Amount.Total.OK {
		return 0, sim.ErrBodyParam("/amount/total", strconv.FormatInt(req.Amount.Total.Value, 10), "订单总金额amount.total必须为整数，单位为分")
	}
	total := req.Amount.Total.Value
	switch {
	case total <= 0:
		return 0, sim.ErrBodyParam("/amount/total", strconv.FormatInt(total, 10),
			"输入源“/body/amount/total”映射到数值字段“总金额”规则校验失败，值低于最小值 1")
	case req.Amount.Currency != "" && req.Amount.Currency != "CNY":
		return 0, sim.ErrBodyParam("/amount/currency", req.Amount.Currency, "订单金额currency仅支持CNY")
	}
	if req.TimeExpire != "" {
		if _, err := sim.ParseWxTime(req.TimeExpire); err != nil {
			return 0, sim.ErrBodyParam("/time_expire", req.TimeExpire, "订单失效时间time_expire%s", err.Error())
		}
	}
	// scene_info 只有 H5 下单是必填的；传了就必须带用户终端 IP。
	if req.SceneInfo != nil && req.SceneInfo.PayerClientIP == "" {
		return 0, sim.ErrBodyParam("/scene_info/payer_client_ip", "", "必须填写用户终端IP scene_info.payer_client_ip")
	}
	switch scene {
	case sim.SceneJSAPI:
		if req.Payer == nil || req.Payer.Openid == "" {
			return 0, sim.ErrBodyParam("/payer/openid", "", "JSAPI下单必须填写用户标识payer.openid")
		}
	case sim.SceneH5:
		if req.SceneInfo == nil {
			return 0, sim.ErrBodyParam("/scene_info", "", "H5下单必须填写场景信息scene_info")
		}
		if req.SceneInfo.H5Info == nil || !h5SceneTypes[req.SceneInfo.H5Info.Type] {
			return 0, sim.ErrBodyParam("/scene_info/h5_info/type", "", "场景类型scene_info.h5_info.type必须为iOS、Android或Wap")
		}
	}
	return total, nil
}

// prepay 处理 POST /v3/pay/transactions/{jsapi|app|h5|native}。
func (s *Server) prepay(scene string) v3Handler {
	return func(r *http.Request, _ string, body []byte, m *sim.Merchant) (int, any) {
		var req prepayRequest
		if e := decodeJSON(body, &req); e != nil {
			return e.Status, e
		}
		total, e := validatePrepay(&req, scene, s.store.Settings())
		if e != nil {
			return e.Status, e
		}
		if req.Mchid != m.MchID {
			return 400, sim.ErrMchIDMismatch("post payload")
		}
		timeExpire := time.Time{}
		if req.TimeExpire != "" {
			timeExpire, _ = sim.ParseWxTime(req.TimeExpire)
		}
		currency := req.Amount.Currency
		if currency == "" {
			currency = "CNY"
		}
		openid, deviceID := "", ""
		if req.Payer != nil {
			openid = req.Payer.Openid
		}
		if req.SceneInfo != nil {
			deviceID = req.SceneInfo.DeviceID
		}
		o, err := s.store.CreateOrder(sim.CreateOrderParams{
			Scene:       scene,
			MchID:       m.MchID,
			AppID:       req.Appid,
			Description: req.Description,
			OutTradeNo:  req.OutTradeNo,
			NotifyURL:   req.NotifyURL,
			Attach:      req.Attach,
			GoodsTag:    req.GoodsTag,
			AmountTotal: total,
			Currency:    currency,
			Openid:      openid,
			SceneInfo:   rawSceneInfo(body),
			DeviceID:    deviceID,
			TimeExpire:  timeExpire,
			BaseURL:     s.baseURL(r),
			Now:         time.Now(),
		})
		if err != nil {
			return err.Status, err
		}
		switch scene {
		case sim.SceneNative:
			return 200, nativeResponse{CodeURL: o.CodeURL}
		case sim.SceneH5:
			return 200, h5Response{H5URL: o.H5URL}
		default:
			return 200, prepayResponse{PrepayID: o.PrepayID}
		}
	}
}

// queryOrder 处理 GET /v3/pay/transactions/out-trade-no/{out_trade_no} 与 /id/{transaction_id}。
func (s *Server) queryOrder(byTransactionID bool) v3Handler {
	return func(r *http.Request, no string, _ []byte, m *sim.Merchant) (int, any) {
		mchid := r.URL.Query().Get("mchid")
		if mchid == "" {
			return 400, sim.ErrQueryParam("mchid", "", "必须填写商户号mchid")
		}
		if mchid != m.MchID {
			return 400, sim.ErrMchIDMismatch("url参数")
		}
		o, err := s.store.GetOrder(mchid, no, byTransactionID, time.Now())
		if err != nil {
			return err.Status, err
		}
		return 200, o.Transaction()
	}
}

// closeOrder 处理 POST /v3/pay/transactions/out-trade-no/{out_trade_no}/close。
func (s *Server) closeOrder(r *http.Request, outTradeNo string, body []byte, m *sim.Merchant) (int, any) {
	var req struct {
		Mchid string `json:"mchid"`
	}
	if e := decodeJSON(body, &req); e != nil {
		return e.Status, e
	}
	if req.Mchid == "" {
		return 400, sim.ErrBodyParam("/mchid", "", "必须填写商户号mchid")
	}
	if req.Mchid != m.MchID {
		return 400, sim.ErrMchIDMismatch("post payload")
	}
	if err := s.store.CloseOrder(m.MchID, outTradeNo, time.Now()); err != nil {
		return err.Status, err
	}
	return http.StatusNoContent, nil
}
