package sim

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	stateVersion  = 1
	logLimit      = 500
	persistDelay  = 300 * time.Millisecond
	signSkewLimit = 300 // 签名时间戳允许的偏差（秒），与官方 SDK 的校验窗口一致
)

// Options 是创建 Store 的参数。
type Options struct {
	DataDir      string // 持久化目录；为空表示全部数据只保存在内存中
	SettingsJSON []byte // 启动时覆盖的设置，只作用于 JSON 中出现的字段
}

// Store 保存模拟器的全部状态：商户、订单、退款单、回调事件与设置。
// 所有方法自行加锁，返回的都是副本，调用方可以放心持有。
type Store struct {
	mu         sync.Mutex
	dataDir    string
	platform   *Platform
	settings   Settings
	merchants  map[string]*Merchant
	orders     map[string]*Order
	refunds    map[string]*Refund
	events     map[string]*Event
	eventOrder []string
	logs       []RequestLog
	logSeq     int64
	faults     []Fault
	autoPay    map[string]*time.Timer
	billTokens map[string]billFile
	eventSink  func(eventID string)
	persistCh  chan struct{}
	stopCh     chan struct{}
	stopOnce   sync.Once
	persistWG  sync.WaitGroup
}

// New 创建 Store。指定 DataDir 时平台密钥与业务数据会落盘，重启后保持不变。
// 设置不落盘：每次启动都是「默认值 ← SettingsJSON」，控制台里改的设置只对本次运行有效，
// 这样命令行参数与配置文件不会被上一次运行留存下来。
func New(opts Options) (*Store, error) {
	s := &Store{
		settings:   DefaultSettings(),
		merchants:  map[string]*Merchant{},
		orders:     map[string]*Order{},
		refunds:    map[string]*Refund{},
		events:     map[string]*Event{},
		autoPay:    map[string]*time.Timer{},
		billTokens: map[string]billFile{},
		persistCh:  make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
	}
	if err := s.applySettings(opts.SettingsJSON); err != nil {
		return nil, err
	}
	if opts.DataDir == "" {
		p, err := NewPlatform()
		if err != nil {
			return nil, err
		}
		s.platform = p
		return s, nil
	}
	s.dataDir = opts.DataDir
	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return nil, err
	}
	p, err := LoadPlatform(s.dataDir)
	if err != nil {
		return nil, err
	}
	s.platform = p
	if err := s.loadState(); err != nil {
		return nil, err
	}
	s.persistWG.Add(1)
	go s.persistLoop()
	return s, nil
}

// Platform 返回平台密钥。
func (s *Store) Platform() *Platform { return s.platform }

// applySettings 用一段设置 JSON 覆盖当前设置，JSON 中没出现的字段保持不变。
func (s *Store) applySettings(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	if unknown := unknownSettingKeys(raw); len(unknown) > 0 {
		return fmt.Errorf("未知的设置项: %s", strings.Join(unknown, ", "))
	}
	next := s.settings
	if err := json.Unmarshal(raw, &next); err != nil {
		return fmt.Errorf("设置解析失败: %w", err)
	}
	next.trim()
	if err := next.Validate(); err != nil {
		return fmt.Errorf("设置不合法: %w", err)
	}
	s.settings = next
	return nil
}

// unknownSettingKeys 找出 Settings 之外的 JSON 键，帮助发现配置文件的拼写错误。
func unknownSettingKeys(raw []byte) []string {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	known := map[string]bool{}
	t := reflect.TypeOf(Settings{})
	for i := 0; i < t.NumField(); i++ {
		known[t.Field(i).Tag.Get("json")] = true
	}
	var unknown []string
	for k := range doc {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	return unknown
}

// Settings 返回当前设置。
func (s *Store) Settings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

// ApplySettings 在运行时用一段设置 JSON 覆盖设置。
func (s *Store) ApplySettings(raw []byte) (Settings, *Error) {
	se := s.begin()
	defer se.end()
	if err := s.applySettings(raw); err != nil {
		return s.settings, NewError(400, "PARAM_ERROR", "%s", err)
	}
	se.dirty = true
	return s.settings, nil
}

// ---------- 持久化 ----------

// snapshot 是 state.json 的内容。设置不在其中：设置每次启动都由启动参数决定。
type snapshot struct {
	Version    int         `json:"version"`
	SavedAt    time.Time   `json:"saved_at"`
	Merchants  []*Merchant `json:"merchants"`
	Orders     []*Order    `json:"orders"`
	Refunds    []*Refund   `json:"refunds"`
	EventOrder []string    `json:"event_order"`
	Events     []*Event    `json:"events"`
}

func (s *Store) loadState() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(filepath.Join(s.dataDir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var snap snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return fmt.Errorf("状态文件 state.json 已损坏: %w", err)
	}
	for _, m := range snap.Merchants {
		if err := m.finish(); err != nil {
			return err
		}
		s.merchants[m.MchID] = m
	}
	for _, o := range snap.Orders {
		s.orders[orderKey(o.MchID, o.OutTradeNo)] = o
	}
	for _, r := range snap.Refunds {
		s.refunds[refundKey(r.MchID, r.OutRefundNo)] = r
	}
	for _, e := range snap.Events {
		s.events[e.ID] = e
	}
	for _, id := range snap.EventOrder {
		if _, ok := s.events[id]; ok {
			s.eventOrder = append(s.eventOrder, id)
		}
	}
	return nil
}

func (s *Store) persistLocked() error {
	if s.dataDir == "" {
		return nil
	}
	snap := snapshot{
		Version:    stateVersion,
		SavedAt:    time.Now(),
		Merchants:  make([]*Merchant, 0, len(s.merchants)),
		Orders:     make([]*Order, 0, len(s.orders)),
		Refunds:    make([]*Refund, 0, len(s.refunds)),
		EventOrder: s.eventOrder,
		Events:     make([]*Event, 0, len(s.eventOrder)),
	}
	for _, m := range s.merchants {
		snap.Merchants = append(snap.Merchants, m)
	}
	for _, o := range s.orders {
		snap.Orders = append(snap.Orders, o)
	}
	for _, r := range s.refunds {
		snap.Refunds = append(snap.Refunds, r)
	}
	for _, id := range s.eventOrder {
		if e := s.events[id]; e != nil {
			snap.Events = append(snap.Events, e)
		}
	}
	blob, err := json.MarshalIndent(&snap, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(filepath.Join(s.dataDir, "state.json"), blob, 0o600)
}

func (s *Store) requestPersistLocked() {
	select {
	case s.persistCh <- struct{}{}:
	default:
	}
}

func (s *Store) persistLoop() {
	defer s.persistWG.Done()
	for {
		select {
		case <-s.persistCh:
			// 合并一小段时间内的连续修改后再落盘。
			time.Sleep(persistDelay)
			s.mu.Lock()
			err := s.persistLocked()
			s.mu.Unlock()
			if err != nil {
				slog.Error("保存状态失败", "err", err)
			}
		case <-s.stopCh:
			s.mu.Lock()
			err := s.persistLocked()
			s.mu.Unlock()
			if err != nil {
				slog.Error("保存状态失败", "err", err)
			}
			return
		}
	}
}

// Close 停掉后台任务并把状态落盘，应在进程退出前调用。
func (s *Store) Close() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		for key, t := range s.autoPay {
			t.Stop()
			delete(s.autoPay, key)
		}
		s.mu.Unlock()
		if s.dataDir != "" {
			close(s.stopCh)
			s.persistWG.Wait()
		}
	})
}

// session 封装一次持锁的操作：解锁之后再触发回调分发，避免持锁期间回调外部代码。
type session struct {
	s       *Store
	emitted []string
	dirty   bool
}

func (s *Store) begin() *session {
	s.mu.Lock()
	return &session{s: s}
}

func (se *session) end() {
	s := se.s
	if se.dirty {
		s.requestPersistLocked()
	}
	sink := s.eventSink
	s.mu.Unlock()
	if sink != nil {
		for _, id := range se.emitted {
			sink(id)
		}
	}
}

func (se *session) emit(ev *Event) {
	s := se.s
	s.events[ev.ID] = ev
	s.eventOrder = append(s.eventOrder, ev.ID)
	se.emitted = append(se.emitted, ev.ID)
	se.dirty = true
}

// ---------- 验签 ----------

// Authenticate 校验商户请求的签名并返回该商户以及验签结果。
// 宽松模式下未登记的商户会被自动登记并跳过验签，已登记公钥的商户始终验签。
func (s *Store) Authenticate(a AuthInfo, method, canonicalURL string, body []byte, now time.Time) (*Merchant, string, *Error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	m := s.merchants[a.MchID]
	if m == nil {
		if s.settings.StrictSign {
			return nil, SignNone, ErrSign(fmt.Sprintf("签名错误: 商户号 %s 未在模拟器登记", a.MchID))
		}
		m = &Merchant{MchID: a.MchID, APIv3Key: s.settings.DefaultAPIv3Key, AutoRegistered: true, CreatedAt: now}
		s.merchants[a.MchID] = m
		s.requestPersistLocked()
	}
	ts, err := strconv.ParseInt(a.Timestamp, 10, 64)
	if err != nil || now.Unix()-ts >= signSkewLimit || ts-now.Unix() >= signSkewLimit {
		return m, SignFailed, ErrSign("签名错误: 时间戳无效或与服务器时间相差超过5分钟")
	}
	if !m.CanVerify() {
		if s.settings.StrictSign {
			return m, SignNone, ErrSign(fmt.Sprintf("签名错误: 商户 %s 未登记 API 证书，无法验签", a.MchID))
		}
		return m, SignSkipped, nil
	}
	if a.SerialNo != m.SerialNo {
		return m, SignFailed, ErrSignSerialMismatch()
	}
	message := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n", method, canonicalURL, a.Timestamp, a.Nonce, body)
	if err := VerifySHA256WithRSA(m.publicKey, message, a.Signature); err != nil {
		return m, SignFailed, ErrSign("签名错误，请检查签名参数和方法是否都符合签名算法要求")
	}
	return m, SignVerified, nil
}

// ---------- 订单 ----------

// CreateOrder 下单。同一个商户订单号再次下单时，只有参数一致且订单仍可支付才返回原订单；
// 已支付、已关闭、已过支付结束时间或参数不一致，都返回「201 商户订单号重复」。
func (s *Store) CreateOrder(p CreateOrderParams) (*Order, *Error) {
	se := s.begin()
	defer se.end()

	if m := s.merchants[p.MchID]; m != nil && !m.AutoRegistered && len(m.AppIDs) > 0 && !containsString(m.AppIDs, p.AppID) {
		return nil, NewError(400, "APPID_MCHID_NOT_MATCH", "AppID和mch_id不匹配")
	}
	key := orderKey(p.MchID, p.OutTradeNo)
	// 只比较决定订单性质的关键要素，notify_url 等变化不影响「同号同参数」的判断。
	summary := fmt.Sprintf("%s|%s|%d|%s|%s", p.Scene, p.AppID, p.AmountTotal, p.Description, p.Openid)
	if old := s.orders[key]; old != nil {
		switch {
		case old.Summary != summary, old.IsPaid(), old.State != StateNotPay, old.Expired(p.Now):
			return nil, ErrDuplicateOutTradeNo()
		}
		return old.clone(), nil
	}
	if m := s.merchants[p.MchID]; m != nil && m.AutoRegistered && !containsString(m.AppIDs, p.AppID) {
		m.AppIDs = append(m.AppIDs, p.AppID)
	}

	now := p.Now
	// 支付结束时间：没传按下单后 7 天算；早于下单后 1 分钟按 1 分钟算，晚于 15 天按 15 天算。
	// 过了支付结束时间订单只是不能再支付，状态仍是未支付，要等商户调用关单接口。
	timeExpire := p.TimeExpire
	if timeExpire.IsZero() {
		timeExpire = now.Add(7 * 24 * time.Hour)
	}
	if min := now.Add(time.Minute); timeExpire.Before(min) {
		timeExpire = min
	}
	if max := now.Add(15 * 24 * time.Hour); timeExpire.After(max) {
		timeExpire = max
	}

	o := &Order{
		MchID:         p.MchID,
		AppID:         p.AppID,
		OutTradeNo:    p.OutTradeNo,
		TransactionID: newTransactionID(),
		Scene:         p.Scene,
		TradeType:     TradeType(p.Scene),
		State:         StateNotPay,
		Description:   p.Description,
		NotifyURL:     p.NotifyURL,
		Attach:        p.Attach,
		GoodsTag:      p.GoodsTag,
		AmountTotal:   p.AmountTotal,
		Currency:      p.Currency,
		Openid:        p.Openid,
		SceneInfo:     p.SceneInfo,
		DeviceID:      p.DeviceID,
		Summary:       summary,
		CreateTime:    now,
		TimeExpire:    timeExpire,
	}
	switch p.Scene {
	case SceneNative:
		o.NativeCode = newNativeCode()
		o.CodeURL = "weixin://wxpay/bizpayurl?pr=" + o.NativeCode
	case SceneH5:
		o.PrepayID = newPrepayID(now)
		o.H5URL = fmt.Sprintf("%s/cgi-bin/mmpayweb-bin/checkmweb?prepay_id=%s&package=%s",
			p.BaseURL, o.PrepayID, randomDigits(10))
	default:
		o.PrepayID = newPrepayID(now)
	}
	s.orders[key] = o
	se.dirty = true
	if s.settings.AutoPay {
		s.scheduleAutoPayLocked(key)
	}
	return o.clone(), nil
}

// GetOrder 按商户订单号或微信支付订单号查询订单。
func (s *Store) GetOrder(mchid, no string, byTransactionID bool, now time.Time) (*Order, *Error) {
	se := s.begin()
	defer se.end()

	var o *Order
	if byTransactionID {
		if no != "" {
			for _, cand := range s.orders {
				if cand.MchID == mchid && cand.TransactionID == no && cand.IsPaid() {
					o = cand
					break
				}
			}
		}
	} else {
		o = s.orders[orderKey(mchid, no)]
	}
	if o == nil {
		return nil, ErrOrderNotExist()
	}
	return o.clone(), nil
}

// FindOrder 按预支付 ID 或 Native 码定位订单，供收银台使用。
func (s *Store) FindOrder(prepayID, nativeCode string) (*Order, bool) {
	se := s.begin()
	defer se.end()

	for _, o := range s.orders {
		if (prepayID != "" && o.PrepayID == prepayID) || (nativeCode != "" && o.NativeCode == nativeCode) {
			return o.clone(), true
		}
	}
	return nil, false
}

// CloseOrder 关闭订单，重复关闭幂等（官方说明关单接口支持重入）。
func (s *Store) CloseOrder(mchid, outTradeNo string, now time.Time) *Error {
	se := s.begin()
	defer se.end()

	o := s.orders[orderKey(mchid, outTradeNo)]
	if o == nil {
		return ErrOrderNotExist()
	}
	switch o.State {
	case StateSuccess, StateRefund:
		return ErrTradeError("订单已支付，不能关闭")
	case StateClosed, StateRevoked:
		return nil
	}
	o.State = StateClosed
	s.cancelAutoPayLocked(orderKey(mchid, outTradeNo))
	se.dirty = true
	return nil
}

// SimulatePay 模拟用户支付成功，并产生 TRANSACTION.SUCCESS 回调。已支付的订单直接返回。
// 订单已关闭或已过支付结束时间时支付不会成功。
func (s *Store) SimulatePay(mchid, outTradeNo string, now time.Time) (*Order, *Error) {
	se := s.begin()
	defer se.end()

	o := s.orders[orderKey(mchid, outTradeNo)]
	if o == nil {
		return nil, ErrOrderNotExist()
	}
	if o.IsPaid() {
		return o.clone(), nil
	}
	switch {
	case o.State == StateClosed || o.State == StateRevoked:
		return nil, NewError(400, "ORDER_CLOSED", "订单已关闭，无法支付")
	case o.Expired(now):
		return nil, NewError(400, "ORDER_CLOSED", "订单已过支付结束时间，无法支付")
	}
	o.State = StateSuccess
	o.SuccessTime = now
	o.BankType = BankTypeOthers
	o.PaidOpenid = o.Openid
	if o.PaidOpenid == "" {
		o.PaidOpenid = s.settings.MockOpenid
	}
	s.cancelAutoPayLocked(orderKey(mchid, outTradeNo))
	se.emit(transactionEvent(o, EventTransactionSuccess, "支付成功", now))
	return o.clone(), nil
}

// DefaultPayFailReason 是模拟支付失败时未说明原因的默认原因。
const DefaultPayFailReason = "用户取消支付"

// RecordPayFailure 记一次模拟的用户支付失败（取消支付、余额不足、收款功能受限等）。
// 真实的微信支付不会为此通知商户：订单保持未支付，也不产生回调。
func (s *Store) RecordPayFailure(mchid, outTradeNo, reason string, now time.Time) (*Order, *Error) {
	se := s.begin()
	defer se.end()

	o := s.orders[orderKey(mchid, outTradeNo)]
	if o == nil {
		return nil, ErrOrderNotExist()
	}
	if o.IsPaid() {
		return nil, NewError(400, "ORDER_PAID", "订单已支付")
	}
	if o.State == StateClosed || o.State == StateRevoked {
		return nil, NewError(400, "ORDER_CLOSED", "订单已关闭，无法支付")
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		reason = DefaultPayFailReason
	}
	o.PayFailures++
	o.LastPayFailReason = reason
	o.LastPayFailTime = now
	se.dirty = true
	return o.clone(), nil
}

// OrderFilter 是订单列表的筛选条件。
type OrderFilter struct {
	MchID   string
	State   string
	Keyword string // 匹配商户订单号、微信支付订单号或 prepay_id
	Limit   int
	Offset  int
}

// ListOrders 按下单时间倒序返回订单，同时返回符合筛选条件的订单总数。
func (s *Store) ListOrders(f OrderFilter) ([]*Order, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	list := make([]*Order, 0, len(s.orders))
	for _, o := range s.orders {
		if f.MchID != "" && o.MchID != f.MchID {
			continue
		}
		if f.State != "" && o.State != f.State {
			continue
		}
		if f.Keyword != "" && !strings.Contains(o.OutTradeNo, f.Keyword) &&
			!strings.Contains(o.TransactionID, f.Keyword) && !strings.Contains(o.PrepayID, f.Keyword) {
			continue
		}
		list = append(list, o.clone())
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].CreateTime.Equal(list[j].CreateTime) {
			return list[i].CreateTime.After(list[j].CreateTime)
		}
		return list[i].OutTradeNo > list[j].OutTradeNo
	})
	total := len(list)
	if f.Offset > 0 {
		if f.Offset >= len(list) {
			return nil, total
		}
		list = list[f.Offset:]
	}
	if f.Limit > 0 && f.Limit < len(list) {
		list = list[:f.Limit]
	}
	return list, total
}

// CountOrders 返回订单总数。
func (s *Store) CountOrders() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.orders)
}

// Stats 是控制台使用的汇总数据。
type Stats struct {
	Merchants      int            `json:"merchants"`
	Orders         int            `json:"orders"`
	OrdersByState  map[string]int `json:"orders_by_state"`
	Refunds        int            `json:"refunds"`
	Events         int            `json:"events"`
	EventsByStatus map[string]int `json:"events_by_status"`
	PendingEvents  int            `json:"pending_events"`
}

// Stats 返回汇总数据。
func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{
		Merchants:      len(s.merchants),
		Orders:         len(s.orders),
		OrdersByState:  map[string]int{},
		Refunds:        len(s.refunds),
		Events:         len(s.events),
		EventsByStatus: map[string]int{},
	}
	for _, o := range s.orders {
		st.OrdersByState[o.State]++
	}
	for _, e := range s.events {
		st.EventsByStatus[e.Status]++
		if e.Status == EventPending || e.Status == EventFailed {
			st.PendingEvents++
		}
	}
	return st
}

// ---------- 自动支付 ----------

func (s *Store) scheduleAutoPayLocked(key string) {
	s.cancelAutoPayLocked(key)
	s.autoPay[key] = time.AfterFunc(s.settings.AutoPayDelay(), func() { s.autoPayFire(key) })
}

func (s *Store) cancelAutoPayLocked(key string) {
	if t, ok := s.autoPay[key]; ok {
		t.Stop()
		delete(s.autoPay, key)
	}
}

func (s *Store) autoPayFire(key string) {
	mchid, outTradeNo, _ := strings.Cut(key, "/")
	s.mu.Lock()
	delete(s.autoPay, key)
	s.mu.Unlock()
	if _, err := s.SimulatePay(mchid, outTradeNo, time.Now()); err != nil {
		slog.Warn("自动支付失败", "order", key, "err", err)
	}
}

// ---------- 请求日志 ----------

// AddLog 记录一条 /v3 请求日志。
func (s *Store) AddLog(l RequestLog) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logSeq++
	l.Seq = s.logSeq
	s.logs = append(s.logs, l)
	if len(s.logs) > logLimit {
		s.logs = s.logs[len(s.logs)-logLimit:]
	}
}

// Logs 按时间倒序返回最近 limit 条请求日志。
func (s *Store) Logs(limit int) []RequestLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	logs := make([]RequestLog, len(s.logs))
	copy(logs, s.logs)
	for i, j := 0, len(logs)-1; i < j; i, j = i+1, j-1 {
		logs[i], logs[j] = logs[j], logs[i]
	}
	if limit > 0 && limit < len(logs) {
		logs = logs[:limit]
	}
	return logs
}

// ---------- 故障注入 ----------

// Faults 返回当前的故障注入规则。
func (s *Store) Faults() []Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Fault(nil), s.faults...)
}

// AddFault 添加一条故障注入规则。
func (s *Store) AddFault(f Fault) Fault {
	se := s.begin()
	defer se.end()
	f.ID = randomHex(8)
	f.CreatedAt = time.Now()
	s.faults = append(s.faults, f)
	se.dirty = true
	return f
}

// DeleteFault 删除一条故障注入规则。
func (s *Store) DeleteFault(id string) bool {
	se := s.begin()
	defer se.end()
	for i, f := range s.faults {
		if f.ID == id {
			s.faults = append(s.faults[:i], s.faults[i+1:]...)
			se.dirty = true
			return true
		}
	}
	return false
}

// ConsumeFault 返回第一条命中的故障规则并记一次触发，用完的规则会被移除。
func (s *Store) ConsumeFault(method, path string) *Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, f := range s.faults {
		if f.Method != "" && !strings.EqualFold(f.Method, method) {
			continue
		}
		if f.PathPrefix != "" && !strings.HasPrefix(path, f.PathPrefix) {
			continue
		}
		s.faults[i].Hits++
		if s.faults[i].Remaining > 0 {
			s.faults[i].Remaining--
			if s.faults[i].Remaining == 0 {
				s.faults = append(s.faults[:i], s.faults[i+1:]...)
			}
		}
		hit := f
		hit.Hits++
		return &hit
	}
	return nil
}
