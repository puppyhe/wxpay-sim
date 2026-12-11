package sim

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// Dispatcher 负责把回调通知投递到商户的 notify_url，并按官方节奏重试。
type Dispatcher struct {
	store  *Store
	client *http.Client

	mu      sync.Mutex
	running map[string]chan struct{}
	wg      sync.WaitGroup
	ctx     context.Context
	cancel  context.CancelFunc
}

const maxResponseLog = 2048 // 每次投递最多记录的应答正文长度

// NewDispatcher 创建分发器。回调请求不跟随重定向，超时时间按每次投递时的设置确定。
func NewDispatcher(st *Store) *Dispatcher {
	ctx, cancel := context.WithCancel(context.Background())
	return &Dispatcher{
		store:   st,
		ctx:     ctx,
		cancel:  cancel,
		running: map[string]chan struct{}{},
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Start 开始投递，包括上次运行时没有投递成功的通知。
func (d *Dispatcher) Start() {
	d.store.SetEventSink(d.Submit)
	for _, id := range d.store.PendingEvents() {
		d.Submit(id)
	}
}

// Stop 停止全部投递并等待进行中的请求结束。
func (d *Dispatcher) Stop() {
	d.cancel()
	d.wg.Wait()
}

// Submit 确保某条通知有投递协程在处理；已有协程时唤醒它立即重试。
func (d *Dispatcher) Submit(id string) {
	d.mu.Lock()
	if wake, ok := d.running[id]; ok {
		select {
		case wake <- struct{}{}:
		default:
		}
		d.mu.Unlock()
		return
	}
	wake := make(chan struct{}, 1)
	d.running[id] = wake
	d.wg.Add(1)
	d.mu.Unlock()
	go d.loop(id, wake)
}

func (d *Dispatcher) loop(id string, wake chan struct{}) {
	defer d.wg.Done()
	defer func() {
		d.mu.Lock()
		delete(d.running, id)
		d.mu.Unlock()
	}()
	for {
		if d.ctx.Err() != nil || !d.attempt(id) {
			return
		}
		timer := time.NewTimer(d.store.NextRetryIn(id))
		select {
		case <-d.ctx.Done():
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// attempt 投递一次并记录结果，返回是否需要继续重试。
func (d *Dispatcher) attempt(id string) bool {
	dlv, ok := d.store.PrepareDelivery(id)
	if !ok {
		return false
	}
	if dlv.Err != nil {
		return d.record(id, dlv, Attempt{Error: dlv.Err.Error(), Time: time.Now()})
	}
	if dlv.NotifyURL == "" {
		return false
	}

	settings := d.store.Settings()
	key := d.store.Platform().SigningKey("", settings.PlatformMode)
	timestamp := time.Now().Unix()
	nonce := randomNonce(32)
	signature, probeErr := SignSHA256WithRSA(key.Key, fmt.Sprintf("%d\n%s\n%s\n", timestamp, nonce, dlv.Body))
	if dlv.Probe {
		// 签名探测流量的签名值不是合法的 Base64，只保证无法通过验签。
		signature, probeErr = SignTestPrefix+randomNonce(32), nil
	}
	if probeErr != nil {
		return d.record(id, dlv, Attempt{Error: "平台签名失败: " + probeErr.Error(), Time: time.Now()})
	}

	ctx, cancel := context.WithTimeout(d.ctx, settings.CallbackTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dlv.NotifyURL, bytes.NewReader(dlv.Body))
	if err != nil {
		return d.record(id, dlv, Attempt{Error: "回调地址无效: " + err.Error(), Time: time.Now()})
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "wechatpay-sim")
	req.Header.Set("Wechatpay-Signature-Type", SignatureType)
	req.Header.Set("Wechatpay-Serial", key.Serial)
	req.Header.Set("Wechatpay-Timestamp", fmt.Sprint(timestamp))
	req.Header.Set("Wechatpay-Nonce", nonce)
	req.Header.Set("Wechatpay-Signature", signature)

	start := time.Now()
	att := Attempt{Seq: dlv.Attempts + 1, Time: start, Probe: dlv.Probe}
	resp, err := d.client.Do(req)
	if err != nil {
		att.Error = trimForLog(err.Error(), maxResponseLog)
	} else {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseLog))
		resp.Body.Close()
		att.StatusCode = resp.StatusCode
		att.Response = trimForLog(string(body), maxResponseLog)
		att.Accepted = resp.StatusCode >= 200 && resp.StatusCode < 300
	}
	att.LatencyMS = time.Since(start).Milliseconds()

	if ctx.Err() != nil && !att.Accepted {
		// 停机导致的中断不算一次失败的投递。
		return false
	}
	return d.record(id, dlv, att)
}

// record 写入投递结果；分发器已停止时不再继续重试。
func (d *Dispatcher) record(id string, dlv *Delivery, att Attempt) bool {
	if d.ctx.Err() != nil {
		return false
	}
	return d.store.RecordAttempt(id, att)
}

// trimForLog 截断过长的文本，避免日志与状态文件膨胀。
func trimForLog(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + fmt.Sprintf("...（已截断，共 %d 字节）", len(s))
}
