package server

import (
	"net/http"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

// refundRequest 是申请退款的请求体。
type refundRequest struct {
	TransactionID string `json:"transaction_id"`
	OutTradeNo    string `json:"out_trade_no"`
	OutRefundNo   string `json:"out_refund_no"`
	Reason        string `json:"reason"`
	NotifyURL     string `json:"notify_url"`
	FundsAccount  string `json:"funds_account"`
	Amount        *struct {
		Refund   *amountInt `json:"refund"`
		Total    *amountInt `json:"total"`
		Currency string     `json:"currency"`
	} `json:"amount"`
}

// refundView 是微信接口视角的退款单，即申请退款 / 查询退款的应答结构。
type refundView struct {
	RefundID            string            `json:"refund_id"`
	OutRefundNo         string            `json:"out_refund_no"`
	TransactionID       string            `json:"transaction_id"`
	OutTradeNo          string            `json:"out_trade_no"`
	Channel             string            `json:"channel"`
	UserReceivedAccount string            `json:"user_received_account,omitempty"`
	SuccessTime         string            `json:"success_time,omitempty"`
	CreateTime          string            `json:"create_time"`
	Status              string            `json:"status"`
	FundsAccount        string            `json:"funds_account"`
	Amount              *refundAmountView `json:"amount"`
}

// refundAmountView 是退款应答里的 amount。模拟器的订单没有使用代金券，
// 所以应结金额等于订单金额、应结退款金额等于退款金额、优惠退款金额为 0。
type refundAmountView struct {
	Total            int64  `json:"total"`
	Refund           int64  `json:"refund"`
	PayerTotal       int64  `json:"payer_total"`
	PayerRefund      int64  `json:"payer_refund"`
	SettlementRefund int64  `json:"settlement_refund"`
	SettlementTotal  int64  `json:"settlement_total"`
	DiscountRefund   int64  `json:"discount_refund"`
	Currency         string `json:"currency"`
}

func newRefundView(r *sim.Refund) refundView {
	v := refundView{
		RefundID:      r.RefundID,
		OutRefundNo:   r.OutRefundNo,
		TransactionID: r.TransactionID,
		OutTradeNo:    r.OutTradeNo,
		Channel:       r.Channel,
		CreateTime:    sim.FormatWxTime(r.CreateTime),
		Status:        r.Status,
		FundsAccount:  r.FundsAccount,
		Amount: &refundAmountView{
			Total:            r.Amount.Total,
			Refund:           r.Amount.Refund,
			PayerTotal:       r.Amount.PayerTotal,
			PayerRefund:      r.Amount.PayerRefund,
			SettlementRefund: r.Amount.Refund,
			SettlementTotal:  r.Amount.Total,
			DiscountRefund:   0,
			Currency:         r.Amount.Currency,
		},
	}
	if r.Status == sim.RefundSuccess {
		v.UserReceivedAccount = r.UserReceivedAccount
		v.SuccessTime = sim.FormatWxTime(r.SuccessTime)
	}
	return v
}

var refundFundsAccounts = map[string]bool{"AVAILABLE": true, "UNSETTLED": true}

// createRefund 处理 POST /v3/refund/domestic/refunds。
func (s *Server) createRefund(r *http.Request, _ string, body []byte, m *sim.Merchant) (int, any) {
	var req refundRequest
	if e := decodeJSON(body, &req); e != nil {
		return e.Status, e
	}
	switch {
	case req.OutRefundNo == "":
		return 400, sim.ErrBodyParam("/out_refund_no", "", "必须填写商户退款单号out_refund_no")
	case !outRefundNoRe.MatchString(req.OutRefundNo):
		return 400, sim.ErrBodyParam("/out_refund_no", req.OutRefundNo, "商户退款单号out_refund_no不能超过64个字节，且只能包含数字、大小写字母_-|*@")
	case req.TransactionID == "" && req.OutTradeNo == "":
		return 400, sim.ErrBodyParam("/transaction_id", "", "必须填写微信支付订单号transaction_id或商户订单号out_trade_no")
	case req.FundsAccount != "" && !refundFundsAccounts[req.FundsAccount]:
		return 400, sim.ErrBodyParam("/funds_account", req.FundsAccount, "退款资金来源funds_account只能为AVAILABLE或UNSETTLED")
	}
	if req.NotifyURL != "" {
		if e := validateNotifyURL(req.NotifyURL, s.store.Settings()); e != nil {
			return e.Status, e
		}
	}
	if req.Amount == nil || req.Amount.Refund == nil || req.Amount.Total == nil {
		return 400, sim.ErrBodyParam("/amount", "", "必须填写退款金额amount.refund与订单金额amount.total")
	}
	if !req.Amount.Refund.OK {
		return 400, sim.ErrBodyParam("/amount/refund", "", "退款金额amount.refund必须为整数，单位为分")
	}
	if !req.Amount.Total.OK {
		return 400, sim.ErrBodyParam("/amount/total", "", "订单金额amount.total必须为整数，单位为分")
	}
	switch req.Amount.Currency {
	case "":
		return 400, sim.ErrBodyParam("/amount/currency", "", "必须填写退款币种amount.currency")
	case "CNY":
	default:
		return 400, sim.ErrBodyParam("/amount/currency", req.Amount.Currency, "退款币种amount.currency仅支持CNY")
	}

	refund, serr := s.store.CreateRefund(sim.RefundParams{
		MchID:         m.MchID,
		TransactionID: req.TransactionID,
		OutTradeNo:    req.OutTradeNo,
		OutRefundNo:   req.OutRefundNo,
		Reason:        req.Reason,
		NotifyURL:     req.NotifyURL,
		FundsAccount:  req.FundsAccount,
		Total:         req.Amount.Total.Value,
		Refund:        req.Amount.Refund.Value,
		Now:           time.Now(),
	})
	if serr != nil {
		return serr.Status, serr
	}
	return 200, newRefundView(refund)
}

// queryRefund 处理 GET /v3/refund/domestic/refunds/{out_refund_no}。
func (s *Server) queryRefund(r *http.Request, outRefundNo string, _ []byte, m *sim.Merchant) (int, any) {
	refund, err := s.store.GetRefund(m.MchID, outRefundNo)
	if err != nil {
		return err.Status, err
	}
	return 200, newRefundView(refund)
}
