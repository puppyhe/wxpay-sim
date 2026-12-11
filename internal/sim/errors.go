package sim

import "fmt"

// ErrorDetail 是 PARAM_ERROR / INVALID_REQUEST 应答里的 detail 节点，
// 指出是哪个参数出了问题：参数在请求体里时 field 是 JSON Pointer（如 /amount/total），
// 在 URL 或查询串里时是参数名，location 取 body / url / query。
type ErrorDetail struct {
	Field    string `json:"field"`
	Value    string `json:"value,omitempty"`
	Issue    string `json:"issue"`
	Location string `json:"location"`
}

// Error 是模拟微信支付网关返回的错误，HTTP 层直接按 Status/Code/Message 输出，
// 结构与真实应答一致：{"code": "...", "message": "...", "detail": {...}}。
type Error struct {
	Status  int          `json:"-"`
	Code    string       `json:"code"`
	Message string       `json:"message"`
	Detail  *ErrorDetail `json:"detail,omitempty"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

// NewError 构造网关错误。
func NewError(status int, code, format string, a ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, a...)}
}

// withDetail 给错误补上参数位置。
func (e *Error) withDetail(location, field, value string) *Error {
	if len(value) > 128 {
		value = value[:128] + "..."
	}
	e.Detail = &ErrorDetail{Field: field, Value: value, Issue: e.Message, Location: location}
	return e
}

// ErrBodyParam 表示请求体里的某个字段不合法，field 使用 JSON Pointer，如 /amount/total。
func ErrBodyParam(field, value, format string, a ...any) *Error {
	return NewError(400, "PARAM_ERROR", format, a...).withDetail("body", field, value)
}

// ErrQueryParam 表示 URL 或查询串里的某个参数不合法。
func ErrQueryParam(field, value, format string, a ...any) *Error {
	return NewError(400, "PARAM_ERROR", format, a...).withDetail("query", field, value)
}

// 下面是常用的网关错误，状态码、错误码与描述都取自官方文档的错误码表。

func ErrParam(msg string) *Error          { return NewError(400, "PARAM_ERROR", "%s", msg) }
func ErrInvalidRequest(msg string) *Error { return NewError(400, "INVALID_REQUEST", "%s", msg) }
func ErrSign(msg string) *Error           { return NewError(401, "SIGN_ERROR", "%s", msg) }
func ErrNotExists(msg string) *Error      { return NewError(404, "RESOURCE_NOT_EXISTS", "%s", msg) }
func ErrTradeError(msg string) *Error     { return NewError(403, "TRADE_ERROR", "%s", msg) }

// ErrOrderNotExist 是查单 / 关单时订单不存在。
func ErrOrderNotExist() *Error { return NewError(404, "ORDER_NOT_EXIST", "订单不存在") }

// ErrDuplicateOutTradeNo 是同一个商户订单号换了参数再次下单。
// 官方 FAQ 给出的就是这条报文；各下单接口的错误码表里另列有 403 OUT_TRADE_NO_USED。
func ErrDuplicateOutTradeNo() *Error { return ErrInvalidRequest("201 商户订单号重复") }

// ErrSignSerialMismatch 是 Authorization 里的商户证书序列号与商户登记的证书不符。
func ErrSignSerialMismatch() *Error {
	return ErrSign("商户证书序列号有误。请使用签名私钥匹配的证书序列号")
}

// ErrMchIDMismatch 是签名头里的商户号与请求内容里的商户号不一致。
func ErrMchIDMismatch(where string) *Error {
	return ErrParam("http header中的mchid与" + where + "中的mchid不匹配")
}
