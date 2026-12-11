package sim

import (
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 模式与枚举取值均沿用微信支付 APIv3 的字面量。
const (
	ModeCert      = "cert"       // 平台证书模式：应答由平台证书私钥签名
	ModePublicKey = "public_key" // 微信支付公钥模式：应答由微信支付公钥私钥签名

	// 交易状态
	StateSuccess    = "SUCCESS"
	StateRefund     = "REFUND"
	StateNotPay     = "NOTPAY"
	StateClosed     = "CLOSED"
	StateRevoked    = "REVOKED"
	StateUserPaying = "USERPAYING"
	StatePayError   = "PAYERROR"

	// 退款状态
	RefundSuccess    = "SUCCESS"
	RefundClosed     = "CLOSED"
	RefundProcessing = "PROCESSING"
	RefundAbnormal   = "ABNORMAL"

	// 回调事件类型
	EventTransactionSuccess = "TRANSACTION.SUCCESS"
	EventRefundSuccess      = "REFUND.SUCCESS"
	EventRefundAbnormal     = "REFUND.ABNORMAL"
	EventRefundClosed       = "REFUND.CLOSED"

	// SignTestPrefix 是签名探测流量的签名值前缀：微信支付会极少数地用错误的签名应答或回调，
	// 用来检查商户系统有没有认真验签。商户应舍弃这样的应答，并对这样的回调应答失败。
	SignTestPrefix = "WECHATPAY/SIGNTEST/"

	// 回调投递状态
	EventPending   = "pending"
	EventSucceeded = "succeeded"
	EventFailed    = "failed"
	EventExhausted = "exhausted"

	// 支付场景，即下单接口路径的最后一段。
	SceneJSAPI  = "JSAPI"
	SceneApp    = "APP"
	SceneH5     = "H5"
	SceneNative = "NATIVE"

	// TradeTypeH5 是 H5 支付在报文里使用的交易类型，其余场景的 trade_type 与场景名相同。
	TradeTypeH5 = "MWEB"

	// BankTypeOthers 是用零钱等非银行卡方式付款时的付款银行类型。
	BankTypeOthers = "OTHERS"

	// FundsAccountUnsettled 是退款默认使用的资金账户：未结算资金。
	FundsAccountUnsettled = "UNSETTLED"

	// 请求签名的校验结果
	SignVerified = "verified" // 已用商户公钥验签通过
	SignSkipped  = "skipped"  // 商户未登记公钥，宽松模式下跳过验签
	SignFailed   = "failed"   // 验签失败
	SignNone     = "none"     // 请求未携带签名头

	// CST 微信支付报文统一使用的东八区时区。
	CST = 8 * 3600
)

var cstZone = time.FixedZone("CST", CST)

// TradeType 返回支付场景对应的 trade_type。
func TradeType(scene string) string {
	if scene == SceneH5 {
		return TradeTypeH5
	}
	return scene
}

// RetryIntervals 是回调通知的重试间隔，与官方文档一致：
// 15s/15s/30s/3m/10m/20m/30m/30m/30m/60m/3h/3h/3h/6h/6h，共重试 15 次。
var RetryIntervals = []time.Duration{
	15 * time.Second, 15 * time.Second, 30 * time.Second, 3 * time.Minute, 10 * time.Minute,
	20 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute, 60 * time.Minute,
	3 * time.Hour, 3 * time.Hour, 3 * time.Hour, 6 * time.Hour, 6 * time.Hour,
}

// DefaultAPIv3Key 是未登记商户自动登记时使用的 APIv3 密钥。
const DefaultAPIv3Key = "12345678901234567890123456789012"

// Settings 是运行时设置，可在控制台实时修改。
type Settings struct {
	PlatformMode         string  `json:"platform_mode"`          // cert | public_key
	StrictSign           bool    `json:"strict_sign"`            // 严格验签：未登记的商户一律拒绝，并要求 User-Agent
	DefaultAPIv3Key      string  `json:"default_apiv3_key"`      // 自动登记商户时使用的 APIv3 密钥
	AutoPay              bool    `json:"auto_pay"`               // 下单后自动模拟支付成功
	AutoPayDelayMS       int     `json:"auto_pay_delay_ms"`      // 自动支付的延迟
	RefundResult         string  `json:"refund_result"`          // 新建退款的默认结果
	CallbackRetrySpeedup int     `json:"callback_retry_speedup"` // 回调重试间隔的加速倍数
	CallbackMaxRetries   int     `json:"callback_max_retries"`   // 回调最大重试次数，取值 0-15
	CallbackTimeoutMS    int     `json:"callback_timeout_ms"`    // 回调请求超时
	LatencyMS            int     `json:"latency_ms"`             // 给 /v3 接口注入的固定延迟
	MockOpenid           string  `json:"mock_openid"`            // JSAPI 以外的场景支付时使用的付款人 openid
	StrictNotifyURL      bool    `json:"strict_notify_url"`      // 要求 notify_url 必须为 https 且不能带查询串
	PublicBaseURL        string  `json:"public_base_url"`        // 对外可见的基础地址，用于拼 h5_url / 账单下载地址
	FeeRate              float64 `json:"fee_rate"`               // 交易手续费费率（百分数），只影响账单
}

// DefaultSettings 返回默认设置。
func DefaultSettings() Settings {
	return Settings{
		PlatformMode:         ModeCert,
		DefaultAPIv3Key:      DefaultAPIv3Key,
		AutoPayDelayMS:       3000,
		RefundResult:         RefundSuccess,
		CallbackRetrySpeedup: 1,
		CallbackMaxRetries:   len(RetryIntervals),
		CallbackTimeoutMS:    5000,
		MockOpenid:           "o6_bmjrPTlm6_2sgVt7hMZOPfL2M",
		FeeRate:              0.6,
	}
}

// Validate 检查设置的取值范围。
func (st *Settings) Validate() error {
	if st.PlatformMode != ModeCert && st.PlatformMode != ModePublicKey {
		return fmt.Errorf("platform_mode 只能是 %q 或 %q", ModeCert, ModePublicKey)
	}
	if st.DefaultAPIv3Key != "" && len(st.DefaultAPIv3Key) != APIv3KeyLen {
		return fmt.Errorf("default_apiv3_key 长度必须为 %d 字节，当前为 %d", APIv3KeyLen, len(st.DefaultAPIv3Key))
	}
	switch st.RefundResult {
	case RefundSuccess, RefundAbnormal, RefundProcessing, RefundClosed:
	default:
		return fmt.Errorf("refund_result 只能是 SUCCESS / ABNORMAL / PROCESSING / CLOSED")
	}
	if st.CallbackRetrySpeedup < 1 {
		return errors.New("callback_retry_speedup 必须 >= 1")
	}
	if st.CallbackMaxRetries < 0 || st.CallbackMaxRetries > len(RetryIntervals) {
		return fmt.Errorf("callback_max_retries 取值范围为 0-%d", len(RetryIntervals))
	}
	if st.CallbackTimeoutMS <= 0 {
		return errors.New("callback_timeout_ms 必须大于 0")
	}
	if st.AutoPayDelayMS < 0 || st.LatencyMS < 0 {
		return errors.New("auto_pay_delay_ms 与 latency_ms 不能为负数")
	}
	if st.FeeRate < 0 || st.FeeRate > 100 {
		return errors.New("fee_rate 取值范围为 0-100")
	}
	if st.PublicBaseURL != "" {
		if _, err := url.Parse(st.PublicBaseURL); err != nil || !strings.HasPrefix(st.PublicBaseURL, "http") {
			return errors.New("public_base_url 必须是 http(s) 地址")
		}
	}
	return nil
}

// trim 清理设置中的首尾空白与 URL 末尾斜杠。
func (st *Settings) trim() {
	st.PublicBaseURL = strings.TrimRight(strings.TrimSpace(st.PublicBaseURL), "/")
	st.DefaultAPIv3Key = strings.TrimSpace(st.DefaultAPIv3Key)
	st.MockOpenid = strings.TrimSpace(st.MockOpenid)
}

func (st Settings) AutoPayDelay() time.Duration {
	return time.Duration(st.AutoPayDelayMS) * time.Millisecond
}
func (st Settings) CallbackTimeout() time.Duration {
	return time.Duration(st.CallbackTimeoutMS) * time.Millisecond
}
func (st Settings) Latency() time.Duration { return time.Duration(st.LatencyMS) * time.Millisecond }

// Merchant 是接入模拟器的商户。
type Merchant struct {
	MchID          string   `json:"mchid"`
	Label          string   `json:"label,omitempty"`
	SerialNo       string   `json:"serial_no,omitempty"`  // 商户 API 证书序列号
	APIv3Key       string   `json:"apiv3_key"`            // 回调与平台证书加密使用的 APIv3 密钥
	AppIDs         []string `json:"appids,omitempty"`     // 与商户号绑定的 appid；为空表示不校验
	PublicKeyPEM   string   `json:"public_key,omitempty"` // 商户 API 证书公钥，用于校验请求签名
	PrivateKeyPEM  string   `json:"private_key,omitempty"`
	CertificatePEM string   `json:"certificate,omitempty"` // 商户 API 证书（PEM）

	// RefundNotifyURL 相当于商户平台「交易中心-退款管理-退款配置」里的回调地址：
	// 申请退款时没传 notify_url，退款结果通知就发到这里。
	RefundNotifyURL string    `json:"refund_notify_url,omitempty"`
	AutoRegistered  bool      `json:"auto_registered"` // 首次请求时自动登记（宽松模式）
	Generated       bool      `json:"generated"`       // 由模拟器生成的测试商户
	CreatedAt       time.Time `json:"created_at"`

	publicKey *rsa.PublicKey
}

// finish 解析公钥并补全序列号。
func (m *Merchant) finish() error {
	m.publicKey = nil
	if m.PublicKeyPEM != "" {
		key, serial, err := ParsePublicKeyPEM([]byte(m.PublicKeyPEM))
		if err != nil {
			return fmt.Errorf("商户 %s 的公钥无法解析: %w", m.MchID, err)
		}
		m.publicKey = key
		if m.SerialNo == "" {
			m.SerialNo = serial
		}
	}
	if m.APIv3Key != "" && len(m.APIv3Key) != APIv3KeyLen {
		return fmt.Errorf("商户 %s 的 APIv3 密钥长度必须为 %d 字节", m.MchID, APIv3KeyLen)
	}
	return nil
}

// CanVerify 表示该商户是否已登记可用于验签的公钥。
func (m *Merchant) CanVerify() bool { return m.publicKey != nil }

// Order 是一笔支付订单，包含微信接口返回的交易信息与模拟器内部状态。
type Order struct {
	MchID         string          `json:"mchid"`
	AppID         string          `json:"appid"`
	OutTradeNo    string          `json:"out_trade_no"`
	TransactionID string          `json:"transaction_id"` // 下单即生成，支付成功后才对外返回
	Scene         string          `json:"scene"`          // JSAPI | APP | H5 | NATIVE
	TradeType     string          `json:"trade_type"`     // JSAPI | APP | MWEB | NATIVE
	State         string          `json:"trade_state"`
	Description   string          `json:"description"`
	NotifyURL     string          `json:"notify_url"`
	Attach        string          `json:"attach,omitempty"`
	GoodsTag      string          `json:"goods_tag,omitempty"`
	AmountTotal   int64           `json:"amount_total"` // 订单金额，单位：分
	Currency      string          `json:"currency"`
	Openid        string          `json:"openid,omitempty"`      // JSAPI 下单时的付款人
	PaidOpenid    string          `json:"paid_openid,omitempty"` // 实际付款人
	BankType      string          `json:"bank_type,omitempty"`
	SceneInfo     json.RawMessage `json:"scene_info,omitempty"` // 下单时传入的场景信息，查单时原样返回
	DeviceID      string          `json:"device_id,omitempty"`
	PrepayID      string          `json:"prepay_id,omitempty"`
	CodeURL       string          `json:"code_url,omitempty"`    // NATIVE 的二维码链接
	NativeCode    string          `json:"native_code,omitempty"` // code_url 中 pr 参数，用于定位收银台
	H5URL         string          `json:"h5_url,omitempty"`      // H5 的支付跳转链接
	Summary       string          `json:"-"`                     // 下单关键要素，用于判断「同号同参数」
	CreateTime    time.Time       `json:"create_time"`
	TimeExpire    time.Time       `json:"time_expire,omitzero"` // 支付结束时间；过期后不能支付，但订单不会自动关闭
	SuccessTime   time.Time       `json:"success_time,omitzero"`

	// 用户支付失败（取消支付、余额不足、收款受限等）不会产生任何回调，
	// 订单保持未支付；这里只是把模拟过的失败记下来，方便在控制台里核对。
	PayFailures       int       `json:"pay_failures,omitempty"`
	LastPayFailReason string    `json:"last_pay_fail_reason,omitempty"`
	LastPayFailTime   time.Time `json:"last_pay_fail_time,omitzero"`
}

// IsPaid 表示订单是否支付成功过（含已退款）。
func (o *Order) IsPaid() bool {
	return o.State == StateSuccess || o.State == StateRefund
}

// Expired 表示订单是否已过支付结束时间。
func (o *Order) Expired(now time.Time) bool {
	return !o.TimeExpire.IsZero() && !now.Before(o.TimeExpire)
}

// Transaction 返回微信接口视角的交易对象，即查单与支付通知明文使用的结构。
func (o *Order) Transaction() Transaction {
	tx := Transaction{
		Appid:          o.AppID,
		Mchid:          o.MchID,
		OutTradeNo:     o.OutTradeNo,
		TradeType:      o.TradeType,
		TradeState:     o.State,
		TradeStateDesc: StateDesc(o.State),
		Attach:         o.Attach,
		SceneInfo:      o.SceneInfo,
		Amount:         &Amount{Total: o.AmountTotal, Currency: o.Currency},
	}
	if o.IsPaid() {
		tx.TransactionID = o.TransactionID
		tx.BankType = o.BankType
		tx.SuccessTime = FormatWxTime(o.SuccessTime)
		tx.Payer = &Payer{Openid: o.PaidOpenid}
		tx.Amount.PayerTotal = o.AmountTotal
		tx.Amount.PayerCurrency = o.Currency
	}
	return tx
}

func (o *Order) clone() *Order {
	c := *o
	return &c
}

// StateDesc 返回交易状态对应的中文说明。
func StateDesc(state string) string {
	switch state {
	case StateSuccess:
		return "支付成功"
	case StateRefund:
		return "转入退款"
	case StateNotPay:
		return "订单未支付"
	case StateClosed:
		return "订单已关闭"
	case StateRevoked:
		return "已撤销"
	case StateUserPaying:
		return "用户支付中"
	case StatePayError:
		return "支付失败(银行系统异常或用户余额不足等原因)"
	}
	return state
}

// Transaction 是微信接口返回的交易对象（查单应答 / 支付通知明文）。
type Transaction struct {
	Appid          string          `json:"appid"`
	Mchid          string          `json:"mchid"`
	OutTradeNo     string          `json:"out_trade_no"`
	TransactionID  string          `json:"transaction_id,omitempty"`
	TradeType      string          `json:"trade_type"`
	TradeState     string          `json:"trade_state"`
	TradeStateDesc string          `json:"trade_state_desc"`
	BankType       string          `json:"bank_type,omitempty"`
	Attach         string          `json:"attach,omitempty"`
	SuccessTime    string          `json:"success_time,omitempty"`
	Payer          *Payer          `json:"payer,omitempty"`
	Amount         *Amount         `json:"amount,omitempty"`
	SceneInfo      json.RawMessage `json:"scene_info,omitempty"` // 下单时传了才返回，原样返回
}

// Payer 是付款人信息。
type Payer struct {
	Openid string `json:"openid"`
}

// Amount 是订单金额信息。
type Amount struct {
	Total         int64  `json:"total"`
	Currency      string `json:"currency"`
	PayerTotal    int64  `json:"payer_total,omitempty"`
	PayerCurrency string `json:"payer_currency,omitempty"`
}

// Refund 是一笔退款单。
type Refund struct {
	MchID               string       `json:"mchid"`
	RefundID            string       `json:"refund_id"`
	OutRefundNo         string       `json:"out_refund_no"`
	TransactionID       string       `json:"transaction_id"`
	OutTradeNo          string       `json:"out_trade_no"`
	Channel             string       `json:"channel"`
	UserReceivedAccount string       `json:"user_received_account,omitempty"`
	Status              string       `json:"status"` // SUCCESS | CLOSED | PROCESSING | ABNORMAL
	FundsAccount        string       `json:"funds_account,omitempty"`
	Reason              string       `json:"reason,omitempty"`
	NotifyURL           string       `json:"notify_url,omitempty"`
	Amount              RefundAmount `json:"amount"`
	Summary             string       `json:"-"`
	CreateTime          time.Time    `json:"create_time"`
	SuccessTime         time.Time    `json:"success_time,omitzero"`
}

// RefundAmount 是退款单金额信息。Currency 只供模拟器内部使用：
// 退款结果通知的明文里没有币种，申请退款 / 查询退款的应答里则固定返回 CNY。
type RefundAmount struct {
	Total       int64  `json:"total"`
	Refund      int64  `json:"refund"`
	PayerTotal  int64  `json:"payer_total"`
	PayerRefund int64  `json:"payer_refund"`
	Currency    string `json:"currency,omitempty"`
}

// Event 是一条待投递 / 已投递的回调通知。
type Event struct {
	ID             string    `json:"id"`
	EventType      string    `json:"event_type"`
	Summary        string    `json:"summary"`
	CreateTime     time.Time `json:"create_time"`
	MchID          string    `json:"mchid"`
	OutTradeNo     string    `json:"out_trade_no,omitempty"`
	OutRefundNo    string    `json:"out_refund_no,omitempty"`
	NotifyURL      string    `json:"notify_url"`
	OriginalType   string    `json:"original_type"`   // transaction | refund
	AssociatedData string    `json:"associated_data"` // transaction | refund
	Plaintext      string    `json:"plaintext"`       // 解密后的通知明文，便于调试
	Nonce          string    `json:"nonce"`           // 加密明文使用的随机串
	Ciphertext     string    `json:"ciphertext"`
	Status         string    `json:"status"` // pending | succeeded | failed | exhausted
	Attempts       []Attempt `json:"attempts"`
	NextRetryAt    time.Time `json:"next_retry_at,omitzero"`

	ProbeNext     bool `json:"probe_next,omitempty"`     // 下一次投递使用签名探测（错误的签名）
	ProbeAccepted bool `json:"probe_accepted,omitempty"` // 签名探测的通知被应答成功，说明商户没有验签

	keyUsed string // 生成密文时使用的 APIv3 密钥
}

// Attempt 是一次回调投递的记录。
type Attempt struct {
	Seq        int       `json:"seq"`
	Time       time.Time `json:"time"`
	Accepted   bool      `json:"accepted"`
	Probe      bool      `json:"probe,omitempty"` // 这一次是签名探测流量
	StatusCode int       `json:"status_code,omitempty"`
	LatencyMS  int64     `json:"latency_ms"`
	Error      string    `json:"error,omitempty"`
	Response   string    `json:"response,omitempty"`
}

// Fault 是一条故障注入规则，用于把 /v3 接口的应答替换为错误、加延迟，或用错误的签名应答。
type Fault struct {
	ID             string    `json:"id"`
	Method         string    `json:"method,omitempty"`          // 匹配的 HTTP 方法，空表示任意
	PathPrefix     string    `json:"path_prefix,omitempty"`     // 匹配的路径前缀，空表示任意
	HTTPStatus     int       `json:"http_status,omitempty"`     // 注入的 HTTP 状态码，0 表示不改应答
	Code           string    `json:"code,omitempty"`            // 注入应答的错误码
	Message        string    `json:"message,omitempty"`         // 注入应答的错误说明
	LatencyMS      int       `json:"latency_ms,omitempty"`      // 注入的延迟（毫秒）
	ProbeSignature bool      `json:"probe_signature,omitempty"` // 应答使用签名探测的错误签名，检验商户是否验签
	Remaining      int       `json:"remaining"`                 // 剩余触发次数，<=0 表示一直生效
	Hits           int       `json:"hits"`
	CreatedAt      time.Time `json:"created_at"`
}

// RequestLog 是一条 /v3 请求日志。
type RequestLog struct {
	Seq          int64     `json:"seq"`
	Time         time.Time `json:"time"`
	Method       string    `json:"method"`
	Path         string    `json:"path"`
	MchID        string    `json:"mchid,omitempty"`
	SerialNo     string    `json:"serial_no,omitempty"`
	SignState    string    `json:"sign_state"`
	Status       int       `json:"status"`
	LatencyMS    int64     `json:"latency_ms"`
	Probe        bool      `json:"probe,omitempty"` // 应答使用了签名探测的错误签名
	RequestBody  string    `json:"request_body,omitempty"`
	ResponseBody string    `json:"response_body,omitempty"`
}

// AuthInfo 是从 Authorization 请求头解析出的签名要素。
type AuthInfo struct {
	MchID     string
	Nonce     string
	Signature string
	Timestamp string
	SerialNo  string
}

// CreateOrderParams 是下单参数（HTTP 层完成校验后传入）。
type CreateOrderParams struct {
	Scene       string
	MchID       string
	AppID       string
	Description string
	OutTradeNo  string
	NotifyURL   string
	Attach      string
	GoodsTag    string
	AmountTotal int64
	Currency    string
	Openid      string
	SceneInfo   json.RawMessage // 下单时传入的 scene_info，查单与支付通知原样返回
	DeviceID    string
	TimeExpire  time.Time // 零值表示未传，按下单时间 + 7 天处理
	BaseURL     string    // 用于拼接 h5_url
	Now         time.Time
}

// RefundParams 是申请退款参数。
type RefundParams struct {
	MchID         string
	TransactionID string
	OutTradeNo    string
	OutRefundNo   string
	Reason        string
	NotifyURL     string
	FundsAccount  string
	Total         int64
	Refund        int64
	Now           time.Time
}

// FormatWxTime 以微信报文使用的 RFC3339 东八区格式输出时间。
func FormatWxTime(t time.Time) string {
	return t.In(cstZone).Format("2006-01-02T15:04:05+08:00")
}

// ParseWxTime 解析商户传入的 RFC3339 时间。
func ParseWxTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, errors.New("时间格式不正确，应为 RFC3339 格式，如 2018-06-08T10:34:56+08:00")
	}
	return t, nil
}

// WriteFile 先写临时文件再改名，避免中断留下半截文件。
func WriteFile(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // 改名成功后此调用不再有效果
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func containsString(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

func orderKey(mchid, outTradeNo string) string   { return mchid + "/" + outTradeNo }
func refundKey(mchid, outRefundNo string) string { return mchid + "/" + outRefundNo }

func newTransactionID() string { return "420000" + randomDigits(22) }

func newRefundID(now time.Time) string {
	return "50000000" + now.In(cstZone).Format("20060102") + randomDigits(13)
}

func newPrepayID(now time.Time) string {
	return "wx" + now.In(cstZone).Format("20060102150405") + randomFrom("0123456789abcdefghijklmnopqrstuvwxyz", 22)
}

func newEventID(now time.Time) string {
	return "EV-" + now.In(cstZone).Format("20060102150405") + randomDigits(7)
}

func newNativeCode() string {
	return randomFrom("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", 12)
}
