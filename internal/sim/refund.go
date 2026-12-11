package sim

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// CreateRefund 申请退款。同一退款单号、相同参数时返回已有退款单（幂等）。
func (s *Store) CreateRefund(p RefundParams) (*Refund, *Error) {
	se := s.begin()
	defer se.end()

	switch {
	case p.Refund <= 0:
		return nil, ErrBodyParam("/amount/refund", fmt.Sprint(p.Refund), "退款金额amount.refund必须大于0")
	case p.Refund > p.Total:
		return nil, ErrBodyParam("/amount/refund", fmt.Sprint(p.Refund), "退款金额amount.refund不能大于订单金额amount.total")
	}

	key := refundKey(p.MchID, p.OutRefundNo)
	summary := fmt.Sprintf("%s|%s|%d|%d", p.TransactionID, p.OutTradeNo, p.Total, p.Refund)
	if old := s.refunds[key]; old != nil {
		if old.Summary != summary {
			return nil, ErrInvalidRequest("201 商户退款单号重复")
		}
		return cloneRefund(old), nil
	}

	o := s.orders[orderKey(p.MchID, p.OutTradeNo)]
	if o == nil && p.TransactionID != "" {
		for _, cand := range s.orders {
			if cand.MchID == p.MchID && cand.TransactionID == p.TransactionID && cand.IsPaid() {
				o = cand
				break
			}
		}
	}
	if o == nil {
		return nil, ErrNotExists("订单号不存在")
	}
	if !o.IsPaid() {
		return nil, ErrInvalidRequest("订单未支付，不能发起退款")
	}
	if p.Total != o.AmountTotal {
		return nil, ErrBodyParam("/amount/total", fmt.Sprint(p.Total), "订单金额amount.total与订单金额不一致")
	}
	if s.heldRefundLocked(o)+p.Refund > o.AmountTotal {
		return nil, ErrInvalidRequest("退款金额超过订单可退款金额")
	}

	now := p.Now
	// 退款通知地址：申请退款时传的 notify_url 优先，其次是商户平台上配置的退款回调地址，
	// 都没有时才沿用下单时的通知地址。
	notifyURL := p.NotifyURL
	if notifyURL == "" {
		if m := s.merchants[p.MchID]; m != nil {
			notifyURL = m.RefundNotifyURL
		}
	}
	if notifyURL == "" {
		notifyURL = o.NotifyURL
	}
	fundsAccount := p.FundsAccount
	if fundsAccount == "" {
		fundsAccount = FundsAccountUnsettled
	}
	r := &Refund{
		MchID:         p.MchID,
		RefundID:      newRefundID(now),
		OutRefundNo:   p.OutRefundNo,
		TransactionID: o.TransactionID,
		OutTradeNo:    o.OutTradeNo,
		Channel:       "ORIGINAL",
		Status:        s.settings.RefundResult,
		FundsAccount:  fundsAccount,
		Reason:        p.Reason,
		NotifyURL:     notifyURL,
		Amount: RefundAmount{
			Total:       o.AmountTotal,
			Refund:      p.Refund,
			PayerTotal:  o.AmountTotal,
			PayerRefund: p.Refund,
			Currency:    o.Currency,
		},
		Summary:    summary,
		CreateTime: now,
	}
	if r.Status == RefundSuccess {
		markRefundSucceeded(r, now)
	}
	s.refunds[key] = r
	s.refreshOrderStateLocked(o)
	se.dirty = true
	if ev := refundEvent(r, now); ev != nil {
		se.emit(ev)
	}
	return cloneRefund(r), nil
}

// heldRefundLocked 统计订单上已占用金额的退款（成功、处理中、异常）。
func (s *Store) heldRefundLocked(o *Order) int64 {
	var held int64
	for _, r := range s.refunds {
		if r.MchID == o.MchID && r.OutTradeNo == o.OutTradeNo && r.Status != RefundClosed {
			held += r.Amount.Refund
		}
	}
	return held
}

// refreshOrderStateLocked 根据退款情况在 SUCCESS 与 REFUND 之间切换订单状态。
func (s *Store) refreshOrderStateLocked(o *Order) {
	if !o.IsPaid() {
		return
	}
	o.State = StateSuccess
	for _, r := range s.refunds {
		if r.MchID == o.MchID && r.OutTradeNo == o.OutTradeNo && r.Status == RefundSuccess {
			o.State = StateRefund
			return
		}
	}
}

// RefundSummary 返回订单已成功退款的金额，以及被处理中 / 异常退款占用的金额。
func (s *Store) RefundSummary(mchid, outTradeNo string) (refunded, held int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.refunds {
		if r.MchID != mchid || r.OutTradeNo != outTradeNo {
			continue
		}
		switch r.Status {
		case RefundSuccess:
			refunded += r.Amount.Refund
		case RefundProcessing, RefundAbnormal:
			held += r.Amount.Refund
		}
	}
	return refunded, held
}

// GetRefund 按商户退款单号查询退款单。
func (s *Store) GetRefund(mchid, outRefundNo string) (*Refund, *Error) {
	se := s.begin()
	defer se.end()
	r := s.refunds[refundKey(mchid, outRefundNo)]
	if r == nil {
		return nil, ErrNotExists("退款单不存在")
	}
	return cloneRefund(r), nil
}

// ListRefunds 返回退款单，可按商户号或商户订单号过滤。
func (s *Store) ListRefunds(mchid, outTradeNo string) []*Refund {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]*Refund, 0, len(s.refunds))
	for _, r := range s.refunds {
		if mchid != "" && r.MchID != mchid {
			continue
		}
		if outTradeNo != "" && r.OutTradeNo != outTradeNo {
			continue
		}
		list = append(list, cloneRefund(r))
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreateTime.Before(list[j].CreateTime) })
	return list
}

// RefundSucceed 把处理中 / 异常的退款单置为退款成功，并产生 REFUND.SUCCESS 回调。
func (s *Store) RefundSucceed(mchid, outRefundNo string, now time.Time) (*Refund, *Error) {
	return s.setRefundStatus(mchid, outRefundNo, RefundSuccess, now)
}

// RefundClose 把处理中 / 异常的退款单置为退款关闭，并产生 REFUND.CLOSED 回调。
func (s *Store) RefundClose(mchid, outRefundNo string, now time.Time) (*Refund, *Error) {
	return s.setRefundStatus(mchid, outRefundNo, RefundClosed, now)
}

func (s *Store) setRefundStatus(mchid, outRefundNo, status string, now time.Time) (*Refund, *Error) {
	se := s.begin()
	defer se.end()

	r := s.refunds[refundKey(mchid, outRefundNo)]
	if r == nil {
		return nil, ErrNotExists("退款单不存在")
	}
	if r.Status == status {
		return cloneRefund(r), nil
	}
	if r.Status == RefundSuccess || r.Status == RefundClosed {
		return nil, NewError(400, "STATE_ERROR", "退款单已完结，不能变更状态")
	}
	o := s.orders[orderKey(r.MchID, r.OutTradeNo)]
	if status == RefundSuccess {
		markRefundSucceeded(r, now)
	} else {
		r.Status = RefundClosed
	}
	if o != nil {
		s.refreshOrderStateLocked(o)
	}
	se.dirty = true
	if ev := refundEvent(r, now); ev != nil {
		se.emit(ev)
	}
	return cloneRefund(r), nil
}

// markRefundSucceeded 把退款单置为成功。模拟器的订单都是用零钱支付的，
// 所以退款入账账户固定为「支付用户零钱」。
func markRefundSucceeded(r *Refund, now time.Time) {
	r.Status = RefundSuccess
	r.SuccessTime = now
	r.UserReceivedAccount = "支付用户零钱"
}

func cloneRefund(r *Refund) *Refund {
	c := *r
	return &c
}

// ---------- 回调报文 ----------

type notifyEnvelope struct {
	ID           string         `json:"id"`
	CreateTime   string         `json:"create_time"`
	ResourceType string         `json:"resource_type"`
	EventType    string         `json:"event_type"`
	Summary      string         `json:"summary"`
	Resource     notifyResource `json:"resource"`
}

type notifyResource struct {
	OriginalType   string `json:"original_type"`
	Algorithm      string `json:"algorithm"`
	Ciphertext     string `json:"ciphertext"`
	AssociatedData string `json:"associated_data"`
	Nonce          string `json:"nonce"`
}

// transactionEvent 生成支付结果通知，明文取支付发生时刻的交易快照。
func transactionEvent(o *Order, eventType, summary string, now time.Time) *Event {
	plain, _ := json.Marshal(o.Transaction())
	return &Event{
		ID:             newEventID(now),
		EventType:      eventType,
		Summary:        summary,
		CreateTime:     now,
		MchID:          o.MchID,
		OutTradeNo:     o.OutTradeNo,
		NotifyURL:      o.NotifyURL,
		OriginalType:   "transaction",
		AssociatedData: "transaction",
		Plaintext:      string(plain),
		Status:         EventPending,
	}
}

// refundNotice 是退款通知解密后的明文结构。
type refundNotice struct {
	MchID               string       `json:"mchid"`
	OutTradeNo          string       `json:"out_trade_no"`
	TransactionID       string       `json:"transaction_id"`
	OutRefundNo         string       `json:"out_refund_no"`
	RefundID            string       `json:"refund_id"`
	RefundStatus        string       `json:"refund_status"`
	SuccessTime         string       `json:"success_time,omitempty"`
	UserReceivedAccount string       `json:"user_received_account,omitempty"`
	Amount              RefundAmount `json:"amount"`
}

// refundEvent 生成退款结果通知。处理中的退款没有通知，也没有回调地址时不产生事件。
func refundEvent(r *Refund, now time.Time) *Event {
	eventType, summary := "", ""
	switch r.Status {
	case RefundSuccess:
		eventType, summary = EventRefundSuccess, "退款成功"
	case RefundAbnormal:
		eventType, summary = EventRefundAbnormal, "退款异常"
	case RefundClosed:
		eventType, summary = EventRefundClosed, "退款关闭"
	default:
		return nil
	}
	notifyURL := r.NotifyURL
	if notifyURL == "" {
		return nil
	}
	plain, _ := json.Marshal(refundNotice{
		MchID:               r.MchID,
		OutTradeNo:          r.OutTradeNo,
		TransactionID:       r.TransactionID,
		OutRefundNo:         r.OutRefundNo,
		RefundID:            r.RefundID,
		RefundStatus:        r.Status,
		SuccessTime:         omitTime(r.SuccessTime),
		UserReceivedAccount: r.UserReceivedAccount,
		Amount:              refundNoticeAmount(r.Amount),
	})
	return &Event{
		ID:             newEventID(now),
		EventType:      eventType,
		Summary:        summary,
		CreateTime:     now,
		MchID:          r.MchID,
		OutTradeNo:     r.OutTradeNo,
		OutRefundNo:    r.OutRefundNo,
		NotifyURL:      notifyURL,
		OriginalType:   "refund",
		AssociatedData: "refund",
		Plaintext:      string(plain),
		Status:         EventPending,
	}
}

// refundNoticeAmount 取退款通知明文里需要返回的金额字段。
func refundNoticeAmount(a RefundAmount) RefundAmount {
	a.Currency = ""
	return a
}

func omitTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return FormatWxTime(t)
}
