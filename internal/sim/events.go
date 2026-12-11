package sim

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// Delivery 是一次回调投递需要的数据快照。
type Delivery struct {
	EventType string
	NotifyURL string
	Body      []byte
	Attempts  int
	Probe     bool  // 这次投递使用签名探测的错误签名
	Err       error // 信封构造失败的原因，例如 APIv3 密钥长度不对
}

// SetEventSink 设置事件产生时的通知函数，分发器用它开始投递。
func (s *Store) SetEventSink(sink func(eventID string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eventSink = sink
}

// PrepareDelivery 取出事件的信封报文。商户的 APIv3 密钥变化后会用新密钥重新加密，
// 这样在控制台改对密钥后，待重试的回调可以直接被项目解密。
func (s *Store) PrepareDelivery(id string) (*Delivery, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ev := s.events[id]
	if ev == nil {
		return nil, false
	}
	d := &Delivery{EventType: ev.EventType, NotifyURL: ev.NotifyURL, Attempts: len(ev.Attempts)}
	if ev.ProbeNext {
		d.Probe, ev.ProbeNext = true, false
	}
	m := s.merchants[ev.MchID]
	if m == nil {
		d.Err = fmt.Errorf("商户 %s 不存在", ev.MchID)
		return d, true
	}
	if ev.Ciphertext == "" || ev.keyUsed != m.APIv3Key {
		nonce, ciphertext, err := EncryptAES256GCM(m.APIv3Key, ev.AssociatedData, ev.Plaintext)
		if err != nil {
			d.Err = err
			return d, true
		}
		ev.Nonce, ev.Ciphertext, ev.keyUsed = nonce, ciphertext, m.APIv3Key
	}
	body, err := json.Marshal(notifyEnvelope{
		ID:           ev.ID,
		CreateTime:   FormatWxTime(ev.CreateTime),
		ResourceType: "encrypt-resource",
		EventType:    ev.EventType,
		Summary:      ev.Summary,
		Resource: notifyResource{
			OriginalType:   ev.OriginalType,
			Algorithm:      AEADAesGcm,
			Ciphertext:     ev.Ciphertext,
			AssociatedData: ev.AssociatedData,
			Nonce:          ev.Nonce,
		},
	})
	if err != nil {
		d.Err = err
		return d, true
	}
	d.Body = body
	return d, true
}

// RecordAttempt 记录一次投递结果，返回是否还需要继续重试。
// 签名探测的通知被应答成功，说明商户没有验签：记下这个事实，并按送达处理。
func (s *Store) RecordAttempt(id string, att Attempt) bool {
	se := s.begin()
	defer se.end()

	ev := s.events[id]
	if ev == nil {
		return false
	}
	ev.Attempts = append(ev.Attempts, att)
	se.dirty = true
	if att.Accepted {
		ev.Status = EventSucceeded
		ev.NextRetryAt = time.Time{}
		ev.ProbeAccepted = ev.ProbeAccepted || att.Probe
		return false
	}
	if len(ev.Attempts) > s.settings.CallbackMaxRetries {
		ev.Status = EventExhausted
		ev.NextRetryAt = time.Time{}
		return false
	}
	ev.Status = EventFailed
	ev.NextRetryAt = att.Time.Add(s.retryDelayLocked(len(ev.Attempts)))
	return true
}

// retryDelayLocked 返回第 attempts 次投递失败后的等待间隔。
func (s *Store) retryDelayLocked(attempts int) time.Duration {
	idx := attempts - 1
	if idx >= len(RetryIntervals) {
		idx = len(RetryIntervals) - 1
	}
	delay := RetryIntervals[idx]
	if speedup := s.settings.CallbackRetrySpeedup; speedup > 1 {
		delay /= time.Duration(speedup)
	}
	if delay < 20*time.Millisecond {
		delay = 20 * time.Millisecond
	}
	return delay
}

// NextRetryIn 返回距离下次重试的剩余时间。
func (s *Store) NextRetryIn(id string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	ev := s.events[id]
	if ev == nil || ev.NextRetryAt.IsZero() {
		return 0
	}
	if d := time.Until(ev.NextRetryAt); d > 0 {
		return d
	}
	return 0
}

// Resend 立即重发一条通知。已投递成功的事件也可以重发，用来测试重复回调。
// probe 为 true 时这一次投递带的是签名探测的错误签名：商户应验签失败并应答 4xx / 5xx，
// 之后模拟器会像微信支付一样带着正确的签名重新投递。
func (s *Store) Resend(id string, probe bool) (*Event, *Error) {
	se := s.begin()
	defer se.end()

	ev := s.events[id]
	if ev == nil {
		return nil, ErrNotExists("通知不存在")
	}
	ev.Status = EventPending
	ev.ProbeNext = probe
	se.dirty = true
	se.emitted = append(se.emitted, ev.ID)
	return cloneEvent(ev), nil
}

// GetEvent 返回一条通知。
func (s *Store) GetEvent(id string) (*Event, *Error) {
	se := s.begin()
	defer se.end()
	ev := s.events[id]
	if ev == nil {
		return nil, ErrNotExists("通知不存在")
	}
	return cloneEvent(ev), nil
}

// PendingEvents 返回尚未投递成功且未放弃的通知 ID，用于启动时恢复投递。
func (s *Store) PendingEvents() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, id := range s.eventOrder {
		if ev := s.events[id]; ev != nil && (ev.Status == EventPending || ev.Status == EventFailed) {
			ids = append(ids, id)
		}
	}
	return ids
}

// OrderCallbackState 汇总订单相关通知的投递状态，取最需要关注的一个：
// 已放弃 > 等待重试 > 待投递 > 已送达；没有通知时返回空串。
func (s *Store) OrderCallbackState(mchid, outTradeNo string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	rank := map[string]int{EventExhausted: 4, EventFailed: 3, EventPending: 2, EventSucceeded: 1}
	best, status := 0, ""
	for _, ev := range s.events {
		if ev.MchID != mchid || ev.OutTradeNo != outTradeNo || rank[ev.Status] <= best {
			continue
		}
		best, status = rank[ev.Status], ev.Status
	}
	return status
}

// EventFilter 是通知列表的筛选条件。
type EventFilter struct {
	MchID      string
	Status     string
	EventType  string
	OutTradeNo string
	Limit      int
	Offset     int
}

// ListEvents 按产生时间倒序返回通知。
func (s *Store) ListEvents(f EventFilter) []*Event {
	s.mu.Lock()
	defer s.mu.Unlock()

	list := make([]*Event, 0, len(s.eventOrder))
	for i := len(s.eventOrder) - 1; i >= 0; i-- {
		ev := s.events[s.eventOrder[i]]
		if ev == nil {
			continue
		}
		if f.MchID != "" && ev.MchID != f.MchID {
			continue
		}
		if f.Status != "" && ev.Status != f.Status {
			continue
		}
		if f.EventType != "" && ev.EventType != f.EventType {
			continue
		}
		if f.OutTradeNo != "" && ev.OutTradeNo != f.OutTradeNo {
			continue
		}
		list = append(list, cloneEvent(ev))
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].CreateTime.After(list[j].CreateTime) })
	if f.Offset > 0 {
		if f.Offset >= len(list) {
			return nil
		}
		list = list[f.Offset:]
	}
	if f.Limit > 0 && f.Limit < len(list) {
		list = list[:f.Limit]
	}
	return list
}

func cloneEvent(e *Event) *Event {
	c := *e
	c.Attempts = append([]Attempt(nil), e.Attempts...)
	return &c
}
