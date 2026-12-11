'use strict';

// 控制台是一个单页应用：轮询控制 API 刷新数据，所有操作都直接调用控制 API。
const $ = (selector, root = document) => root.querySelector(selector);

const S = {
  tab: 'orders',
  overview: null,
  merchants: [],
  orders: [],
  ordersTotal: 0,
  events: [],
  refunds: [],
  logs: [],
  faults: [],
  settingsRendered: false,
  settingsDirty: false,
  modalRefresh: null,
  polling: false,
  filter: { mchid: '', state: '', q: '' },
};

// ---------- 工具 ----------

function esc(value) {
  return String(value ?? '').replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ));
}

const pad = (n) => String(n).padStart(2, '0');
const yuan = (fen) => (Number(fen || 0) / 100).toFixed(2);

function isZero(iso) {
  return !iso || String(iso).startsWith('0001-01-01');
}

// Go 输出的是纳秒精度的 RFC3339，统一裁成毫秒再交给 Date 解析。
function toDate(iso) {
  return new Date(String(iso).replace(/(\.\d{3})\d+/, '$1'));
}

function fmtTime(iso) {
  if (isZero(iso)) return '-';
  const d = toDate(iso);
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function fmtFull(iso) {
  if (isZero(iso)) return '-';
  const d = toDate(iso);
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function pretty(text) {
  try {
    return JSON.stringify(JSON.parse(text), null, 2);
  } catch (err) {
    return text;
  }
}

async function api(path, method = 'GET', body) {
  const res = await fetch(path, {
    method,
    headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (res.status === 204) return null;
  const text = await res.text();
  let data = null;
  try {
    data = text ? JSON.parse(text) : null;
  } catch (err) {
    data = { message: text };
  }
  if (!res.ok) {
    const error = new Error((data && data.message) || `HTTP ${res.status}`);
    error.data = data;
    throw error;
  }
  return data;
}

function toast(message, kind = 'ok') {
  const el = document.createElement('div');
  el.className = `toast ${kind}`;
  el.textContent = message;
  $('#toast-root').appendChild(el);
  setTimeout(() => el.remove(), kind === 'error' ? 6000 : 2400);
}

async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
  } catch (err) {
    const ta = document.createElement('textarea');
    ta.value = text;
    document.body.appendChild(ta);
    ta.select();
    document.execCommand('copy');
    ta.remove();
  }
  toast('已复制到剪贴板');
}

const emptyRow = (cols, message) => `<tr><td colspan="${cols}" class="empty">${esc(message)}</td></tr>`;

// 记录每个容器上一次渲染出的内容。
const rendered = {};

// 页面每 2 秒轮询一次，但只有内容真的变了才重设 innerHTML：
// 否则按钮节点不停被替换，正在进行的点击、展开的下拉框都会被打断。
// 返回是否更新了 DOM，调用方据此决定要不要重新绑定事件。
function renderInto(selector, html) {
  if (rendered[selector] === html) return false;
  rendered[selector] = html;
  $(selector).innerHTML = html;
  return true;
}

function modal(title, body, refresh) {
  S.modalRefresh = refresh || null;
  $('#modal-root').innerHTML = `
    <div class="modal-backdrop" id="modal-backdrop">
      <div class="modal">
        <div class="modal-head">
          <h2>${title}</h2>
          <button class="btn btn-sm" data-act="close-modal">关闭</button>
        </div>
        ${body}
      </div>
    </div>`;
}

function closeModal() {
  $('#modal-root').innerHTML = '';
  S.modalRefresh = null;
}

async function run(action) {
  try {
    await action();
  } catch (err) {
    toast(err && err.message ? err.message : String(err), 'error');
  }
}

// ---------- 徽标 ----------

const STATE_DESC = {
  SUCCESS: '支付成功', REFUND: '转入退款', NOTPAY: '未支付', CLOSED: '已关闭',
  REVOKED: '已撤销', USERPAYING: '用户支付中', PAYERROR: '支付失败',
};
const EVENT_STATUS = {
  pending: ['neutral', '待投递'],
  succeeded: ['', '已送达'],
  failed: ['warn', '失败，等待重试'],
  exhausted: ['bad', '已放弃'],
};

const stateBadge = (state) => `<span class="state ${esc(state)}">${esc(state)}</span> <span class="muted">${esc(STATE_DESC[state] || '')}</span>`;
const eventBadge = (status) => {
  const [cls, label] = EVENT_STATUS[status] || ['neutral', status || '-'];
  return `<span class="chip ${cls}">${esc(label)}</span>`;
};
const callbackBadge = (state) => (state ? eventBadge(state) : '<span class="muted">-</span>');

const SIGN_LABEL = {
  verified: ['已验签', ''], skipped: ['跳过验签', 'warn'], failed: ['验签失败', 'bad'], none: ['无签名', 'bad'],
};
const signBadge = (state) => {
  const [label, cls] = SIGN_LABEL[state] || [state, 'neutral'];
  return `<span class="chip ${cls}">${esc(label)}</span>`;
};

// ---------- 顶部与轮询 ----------

function renderHeader() {
  const ov = S.overview;
  if (!ov) return;
  const p = ov.platform;
  const pubMode = p.mode === 'public_key';
  $('#version').textContent = `v${ov.version}`;
  $('#base-url').textContent = ov.base_url;
  $('#serial-label').textContent = pubMode ? '微信支付公钥 ID（应答头 Wechatpay-Serial）' : '平台证书序列号（应答头 Wechatpay-Serial）';
  $('#serial').textContent = pubMode ? p.public_key_id : p.cert_serial;

  $('#chip-mode').textContent = pubMode ? '微信支付公钥模式' : '平台证书模式';
  $('#chip-sign').textContent = ov.settings.strict_sign ? '严格验签' : '宽松验签：未登记商户跳过验签';
  $('#chip-sign').className = `chip ${ov.settings.strict_sign ? '' : 'warn'}`;
  $('#chip-autopay').textContent = ov.settings.auto_pay ? `自动支付：开，延迟 ${ov.settings.auto_pay_delay_ms} ms` : '自动支付：关';
  $('#chip-autopay').className = `chip ${ov.settings.auto_pay ? '' : 'neutral'}`;
  $('#chip-conn').textContent = '运行中';
  $('#chip-conn').className = 'chip';

  const st = ov.stats;
  $('#chip-stats').textContent = `订单 ${st.orders} · 待投递回调 ${st.pending_events} · 商户 ${st.merchants}`;
  const secs = Math.floor((Date.now() - toDate(ov.started_at).getTime()) / 1000);
  $('#uptime').textContent = `${pad(Math.floor(secs / 3600))}:${pad(Math.floor(secs / 60) % 60)}:${pad(secs % 60)}`;
  $('#badge-orders').textContent = st.orders || '';
  $('#badge-refunds').textContent = st.refunds || '';
  const byStatus = st.events_by_status || {};
  const attention = (byStatus.pending || 0) + (byStatus.failed || 0) + (byStatus.exhausted || 0);
  const badge = $('#badge-events');
  badge.textContent = attention ? String(attention) : (st.events ? String(st.events) : '');
  badge.className = `badge${attention ? ' hot' : ''}`;

  $('#pubkey-pem').value = p.public_key_pem || '';
  $('#cert-pem').value = p.cert_pem || '';
  $('#pubkey-label').textContent = pubMode ? '微信支付公钥（pub_key.pem）— 当前模式使用' : '微信支付公钥（pub_key.pem）— 公钥模式下使用';
  $('#cert-label').textContent = pubMode ? '平台证书 — 证书模式下使用' : '平台证书 — 当前模式使用';
  $('#platform-hint').textContent = pubMode
    ? `当前为微信支付公钥模式：应答与回调由公钥 ID ${p.public_key_id} 对应的私钥签名。把上面的公钥保存为 pub_key.pem，连同公钥 ID 配置到项目里。`
    : `当前为平台证书模式：项目通过 GET /v3/certificates 下载平台证书，并用 APIv3 密钥解密；证书序列号为 ${p.cert_serial}。`;
  renderMerchantFilter();
}

function renderMerchantFilter() {
  const select = $('#order-mchid');
  const current = S.filter.mchid;
  const options = ['<option value="">全部商户</option>'].concat(
    S.merchants.map((m) => `<option value="${esc(m.mchid)}" ${m.mchid === current ? 'selected' : ''}>${esc(m.label)}（${esc(m.mchid)}）</option>`),
  );
  renderInto('#order-mchid', options.join(''));
}

async function poll() {
  if (S.polling) return;
  S.polling = true;
  try {
    const [ov, merchants] = await Promise.all([api('/mock/api/overview'), api('/mock/api/merchants')]);
    S.overview = ov;
    S.merchants = merchants.merchants || [];
    renderHeader();
    if (S.settingsRendered && !S.settingsDirty) renderSettings();
    await refreshTab();
  } catch (err) {
    const chip = $('#chip-conn');
    chip.textContent = '无法连接模拟器';
    chip.className = 'chip offline';
  } finally {
    S.polling = false;
  }
}

async function refreshTab() {
  switch (S.tab) {
    case 'orders': await loadOrders(); break;
    case 'events': await loadEvents(); break;
    case 'refunds': await loadRefunds(); break;
    case 'logs': await loadLogs(); break;
    case 'settings': await loadFaults(); break;
    case 'merchants': renderMerchants(); break;
    default: break;
  }
}

function switchTab(tab) {
  S.tab = tab;
  document.querySelectorAll('.tab').forEach((el) => el.classList.toggle('active', el.dataset.tab === tab));
  document.querySelectorAll('.tabpane').forEach((el) => el.classList.toggle('hide', el.dataset.pane !== tab));
  if (tab === 'settings' && !S.settingsRendered) {
    renderSettings();
    renderFaultForm();
    S.settingsRendered = true;
  }
  run(refreshTab);
}

// ---------- 订单 ----------

function isExpired(order) {
  return !isZero(order.time_expire) && toDate(order.time_expire).getTime() <= Date.now();
}

// 未支付且没过支付结束时间的订单才能支付；过了支付结束时间需要项目先调用关单接口。
function payable(order) {
  return order.trade_state === 'NOTPAY' && !isExpired(order);
}

const PROBE_HINT = '签名探测：微信支付会极少数地用错误的签名（WECHATPAY/SIGNTEST/ 开头）应答或回调，检验商户系统有没有验签。';

function orderActions(view) {
  const o = view.order;
  const path = `/mock/api/orders/${encodeURIComponent(o.mchid)}/${encodeURIComponent(o.out_trade_no)}`;
  let html = `<button class="btn btn-sm" data-act="order-detail" data-path="${esc(path)}">详情</button>`;
  if (!payable(o)) return html;
  html = `
    <button class="btn btn-sm btn-primary" data-act="pay" data-path="${esc(path)}">模拟支付成功</button>
    <button class="btn btn-sm" data-act="pay-error" data-path="${esc(path)}">支付失败</button>${html}`;
  if (view.cashier_url) {
    html += ` <a class="btn btn-sm" href="${esc(view.cashier_url)}" target="_blank" rel="noopener">收银台</a>`;
  }
  return html;
}

function orderRow(view) {
  const o = view.order;
  let state = stateBadge(o.trade_state);
  if (o.trade_state === 'NOTPAY' && isExpired(o)) state += '<br><span class="chip warn">已过支付结束时间</span>';
  if (o.pay_failures) state += `<br><span class="muted">支付失败 ${o.pay_failures} 次</span>`;
  if (view.refunded > 0) state += `<br><span class="muted">已退 ¥${yuan(view.refunded)}</span>`;
  return `<tr>
    <td class="nowrap muted">${fmtTime(o.create_time)}</td>
    <td class="mono break">${esc(o.out_trade_no)}</td>
    <td class="mono">${esc(o.mchid)}</td>
    <td>${esc(o.trade_type)}</td>
    <td class="nowrap">¥${yuan(o.amount_total)}</td>
    <td class="nowrap">${state}</td>
    <td>${callbackBadge(view.callback_state)}</td>
    <td class="nowrap">${orderActions(view)}</td>
  </tr>`;
}

async function loadOrders() {
  const params = new URLSearchParams({ limit: '200' });
  Object.entries(S.filter).forEach(([key, value]) => { if (value) params.set(key, value); });
  const data = await api(`/mock/api/orders?${params}`);
  S.orders = data.orders || [];
  S.ordersTotal = data.total || 0;
  $('#orders-total').textContent = `共 ${S.ordersTotal} 笔`;
  renderInto('#orders-body', S.orders.length
    ? S.orders.map(orderRow).join('')
    : emptyRow(8, '暂无订单。让你的项目调用下单接口，订单会出现在这里。'));
}

async function showOrder(path) {
  const d = await api(path);
  const o = d.order;
  const kv = [
    ['交易状态', stateBadge(o.trade_state)],
    ['订单金额', `¥${yuan(o.amount_total)}`],
    ['剩余可退', `¥${yuan(d.refundable)}`],
    ['商户号', esc(o.mchid)],
    ['appid', esc(o.appid)],
    ['支付场景', `${esc(o.scene || o.trade_type)}（trade_type：${esc(o.trade_type)}）`],
    ['商品描述', esc(o.description)],
    ...(o.scene_info ? [['scene_info', esc(JSON.stringify(o.scene_info))]] : []),
    ['商户数据 attach', esc(o.attach || '-')],
    ['微信支付订单号', o.trade_state === 'NOTPAY' || o.trade_state === 'CLOSED'
      ? '<span class="muted">未支付，查单接口不返回</span>'
      : esc(o.transaction_id || '-')],
    ['prepay_id', esc(o.prepay_id || '-')],
    ['code_url', esc(o.code_url || '-')],
    ['h5_url', esc(o.h5_url || '-')],
    ['通知地址 notify_url', esc(o.notify_url)],
    ['创建时间', fmtFull(o.create_time)],
    ['支付时间', fmtFull(o.success_time)],
    ['支付结束时间', `${fmtFull(o.time_expire)}${o.trade_state === 'NOTPAY' && isExpired(o) ? ' <span class="chip warn">已过期，需项目调用关单接口</span>' : ''}`],
    ...(o.pay_failures ? [['支付失败', `${o.pay_failures} 次，最近一次：${esc(o.last_pay_fail_reason || '-')}（${fmtFull(o.last_pay_fail_time)}）`]] : []),
  ].map(([k, v]) => `<div><div class="k">${k}</div><div class="v">${v}</div></div>`).join('');

  const events = d.events || [];
  const refunds = d.refunds || [];
  modal(`订单 ${esc(o.out_trade_no)}`, `
    <div class="actions">${orderActions(d)}</div>
    <div class="kv">${kv}</div>
    <h4>回调通知（${events.length}）</h4>
    <div class="table-wrap"><table>
      <thead><tr><th>事件类型</th><th>状态</th><th>已尝试</th><th>下次重试</th><th>最近应答</th><th>操作</th></tr></thead>
      <tbody>${events.length ? events.map((ev) => eventRow(ev, { time: false, ref: false, url: false })).join('') : emptyRow(6, '暂无回调通知')}</tbody>
    </table></div>
    <h4>退款单（${refunds.length}）</h4>
    <div class="table-wrap"><table>
      <thead><tr><th>商户退款单号</th><th>微信退款单号</th><th>退款金额</th><th>状态</th><th>操作</th></tr></thead>
      <tbody>${refunds.length ? refunds.map(refundRow).join('') : emptyRow(5, '暂无退款单')}</tbody>
    </table></div>
    <h4>微信查单接口返回的交易对象</h4>
    <pre class="json">${esc(JSON.stringify(d.transaction, null, 2))}</pre>
    <details><summary>模拟器内部订单数据</summary><pre class="json">${esc(JSON.stringify(o, null, 2))}</pre></details>
  `, () => showOrder(path));
}

// ---------- 模拟支付失败 ----------

const PAY_FAIL_REASONS = [
  '用户取消支付',
  '余额不足，支付失败',
  '支付验证签名失败',
  '此商家的收款功能已被限制，暂无法支付。商家可登录微信商户平台/微信支付商家助手小程序/经营账户页面查看原因和解决方案',
];

function payFailModal(path) {
  modal('模拟支付失败', `
    <div class="hint">
      用户在微信里取消支付或者支付出错时，微信支付不会通知商户：订单保持「未支付」，不会推送回调，
      项目只能通过查单发现订单还没支付。失败原因只是记在模拟器里，方便核对。
    </div>
    <div class="field wide" style="margin-top:10px">
      <label>失败原因</label>
      <select id="pay-fail-reason">
        ${PAY_FAIL_REASONS.map((r) => `<option value="${esc(r)}">${esc(r)}</option>`).join('')}
        <option value="">自定义…</option>
      </select>
      <input type="text" id="pay-fail-custom" class="hide" placeholder="自定义失败原因" style="margin-top:6px">
    </div>
    <div class="actions" style="margin-top:12px">
      <button class="btn btn-primary" data-act="pay-fail-confirm" data-path="${esc(path)}">确认支付失败</button>
      <button class="btn" data-act="close-modal">取消</button>
    </div>
  `);
  // 选了「自定义…」才显示输入框。
  $('#pay-fail-reason').addEventListener('change', (event) => {
    $('#pay-fail-custom').classList.toggle('hide', event.target.value !== '');
  });
}

// ---------- 回调通知 ----------

function lastAttemptText(ev) {
  const attempts = ev.attempts || [];
  if (!attempts.length) return '-';
  const last = attempts[attempts.length - 1];
  const probe = last.probe ? '签名探测 · ' : '';
  if (last.status_code) return `${probe}HTTP ${last.status_code}${last.response ? ' ' + esc(last.response) : ''}`;
  return probe + esc(last.error || '失败');
}

// 商户对签名探测的通知也应答成功，说明项目没有验签。
function probeWarning(ev) {
  return ev.probe_accepted
    ? '<br><span class="chip bad" title="' + esc(PROBE_HINT) + '">项目未验签：接受了错误签名的通知</span>'
    : '';
}

function eventRow(ev, cols = { time: true, ref: true, url: true }) {
  const retrying = ev.status === 'failed' || ev.status === 'pending';
  return `<tr>
    ${cols.time ? `<td class="nowrap muted">${fmtTime(ev.create_time)}</td>` : ''}
    <td class="mono">${esc(ev.event_type)}</td>
    ${cols.ref ? `<td class="mono break">${esc(ev.out_refund_no || ev.out_trade_no)}</td>` : ''}
    <td class="nowrap">${eventBadge(ev.status)}${probeWarning(ev)}</td>
    <td class="nowrap">${(ev.attempts || []).length} 次</td>
    <td class="nowrap muted">${retrying ? fmtTime(ev.next_retry_at) : '-'}</td>
    ${cols.url ? `<td class="mono break">${esc(ev.notify_url)}</td>` : ''}
    <td class="break">${lastAttemptText(ev)}</td>
    <td class="nowrap">
      <button class="btn btn-sm" data-act="resend" data-id="${esc(ev.id)}">重发</button>
      <button class="btn btn-sm" data-act="probe" data-id="${esc(ev.id)}" title="${esc(PROBE_HINT)}">签名探测</button>
      <button class="btn btn-sm" data-act="event-detail" data-id="${esc(ev.id)}">详情</button>
    </td>
  </tr>`;
}

async function loadEvents() {
  const params = new URLSearchParams({ limit: '200' });
  const status = $('#event-status').value;
  if (status) params.set('status', status);
  const data = await api(`/mock/api/events?${params}`);
  S.events = data.events || [];
  renderInto('#events-body', S.events.length
    ? S.events.map((ev) => eventRow(ev)).join('')
    : emptyRow(9, '暂无回调通知'));
}

async function showEvent(id) {
  const ev = await api(`/mock/api/events/${encodeURIComponent(id)}`);
  const attempts = (ev.attempts || []).slice().reverse().map((a) => `<tr>
    <td>${a.seq}</td>
    <td class="muted nowrap">${fmtFull(a.time)}</td>
    <td>${a.probe ? '<span class="chip warn" title="' + esc(PROBE_HINT) + '">签名探测</span> ' : ''}${a.accepted ? '成功' : '失败'}</td>
    <td>${a.status_code || '-'}</td>
    <td>${a.latency_ms} ms</td>
    <td class="break">${esc(a.response || a.error || '-')}</td>
  </tr>`).join('');
  const kv = [
    ['事件类型', esc(ev.event_type)],
    ['状态', eventBadge(ev.status)],
    ['通知地址', esc(ev.notify_url)],
    ['关联单号', esc(ev.out_trade_no || ev.out_refund_no || '-')],
    ['产生时间', fmtFull(ev.create_time)],
    ['下次重试', fmtTime(ev.next_retry_at)],
    ...(ev.probe_accepted ? [['验签检查', '<span class="chip bad">未通过：项目接受了错误签名的通知，应先验签再处理业务</span>']] : []),
  ].map(([k, v]) => `<div><div class="k">${k}</div><div class="v">${v}</div></div>`).join('');
  modal(`回调通知 ${esc(ev.id)}`, `
    <div class="actions">
      <button class="btn btn-primary" data-act="resend" data-id="${esc(ev.id)}">立即重发</button>
      <button class="btn" data-act="probe" data-id="${esc(ev.id)}" title="${esc(PROBE_HINT)}">用错误签名重发（签名探测）</button>
    </div>
    <div class="hint">${esc(PROBE_HINT)}项目应验签失败并应答 4xx / 5xx，随后模拟器会带着正确的签名重新投递。</div>
    <div class="kv">${kv}</div>
    <h4>解密后的通知明文</h4>
    <pre class="json">${esc(pretty(ev.plaintext))}</pre>
    <h4>加密信息</h4>
    <div class="kv">
      <div><div class="k">algorithm</div><div class="v mono">AEAD_AES_256_GCM</div></div>
      <div><div class="k">associated_data</div><div class="v mono">${esc(ev.associated_data)}</div></div>
      <div><div class="k">nonce</div><div class="v mono">${esc(ev.nonce)}</div></div>
    </div>
    <details><summary>密文 ciphertext</summary><pre class="json">${esc(ev.ciphertext)}</pre></details>
    <h4>投递记录（${(ev.attempts || []).length} 次）</h4>
    <div class="table-wrap"><table>
      <thead><tr><th>次数</th><th>时间</th><th>结果</th><th>HTTP 状态码</th><th>耗时</th><th>项目应答 / 错误</th></tr></thead>
      <tbody>${attempts || emptyRow(6, '尚未投递')}</tbody>
    </table></div>
  `, () => showEvent(id));
}

// ---------- 退款单 ----------

function refundActions(mchid, outRefundNo, status) {
  const base = `/mock/api/refunds/${encodeURIComponent(mchid)}/${encodeURIComponent(outRefundNo)}`;
  if (status === 'PROCESSING' || status === 'ABNORMAL') {
    return `<button class="btn btn-sm btn-primary" data-act="refund-succeed" data-path="${esc(base)}">置为退款成功</button>
      <button class="btn btn-sm" data-act="refund-close" data-path="${esc(base)}">关闭退款</button>`;
  }
  return '';
}

function refundRow(item) {
  const r = item.refund;
  return `<tr>
    <td class="mono break">${esc(r.out_refund_no)}</td>
    <td class="mono break">${esc(r.refund_id)}</td>
    <td class="nowrap">¥${yuan(r.amount.refund)}</td>
    <td><span class="state ${r.status === 'SUCCESS' ? 'SUCCESS' : r.status === 'CLOSED' ? 'CLOSED' : 'REFUND'}">${esc(r.status)}</span></td>
    <td class="nowrap">${refundActions(r.mchid, r.out_refund_no, r.status)}</td>
  </tr>`;
}

async function loadRefunds() {
  const data = await api('/mock/api/refunds');
  S.refunds = data.refunds || [];
  renderInto('#refunds-body', S.refunds.length
    ? S.refunds.map((item) => `<tr>
        <td class="nowrap muted">${fmtTime(item.refund.create_time)}</td>
        <td class="mono break">${esc(item.refund.out_refund_no)}</td>
        <td class="mono break">${esc(item.refund.out_trade_no)}</td>
        <td class="mono">${esc(item.refund.mchid)}</td>
        <td class="nowrap">¥${yuan(item.refund.amount.refund)}</td>
        <td><span class="state ${item.refund.status === 'SUCCESS' ? 'SUCCESS' : item.refund.status === 'CLOSED' ? 'CLOSED' : 'REFUND'}">${esc(item.refund.status)}</span></td>
        <td>${refundActions(item.refund.mchid, item.refund.out_refund_no, item.refund.status) || '-'}</td>
      </tr>`).join('')
    : emptyRow(7, '暂无退款单'));
}

// ---------- 商户 ----------

function maskKey(key) {
  return key && key.length > 8 ? `${key.slice(0, 4)}****${key.slice(-4)}` : (key || '-');
}

function merchantRow(m) {
  const source = m.generated ? '模拟器生成' : m.auto_registered ? '自动登记' : '手工登记';
  const verify = m.public_key
    ? '<span class="chip">已配置证书，严格验签</span>'
    : '<span class="chip warn">未配置证书，跳过验签</span>';
  const mchid = esc(m.mchid);
  return `<tr>
    <td class="mono">${mchid}</td>
    <td>${esc(m.label || '')}</td>
    <td class="mono break">${esc(m.serial_no || '-')}</td>
    <td class="mono break">${esc((m.appids || []).join('、') || '-')}</td>
    <td class="mono">
      <span class="secret-text">${esc(maskKey(m.apiv3_key))}</span>
      <button class="link" data-act="toggle-secret">显示</button>
      <button class="link" data-act="copy" data-text="${esc(m.apiv3_key)}">复制</button>
    </td>
    <td>${verify}</td>
    <td class="nowrap">${source}</td>
    <td class="nowrap">
      <button class="btn btn-sm" data-act="merchant-edit" data-mchid="${mchid}">编辑</button>
      ${m.generated ? `<button class="btn btn-sm" data-act="merchant-secret" data-mchid="${mchid}">私钥</button>` : ''}
      <button class="btn btn-sm btn-danger" data-act="merchant-delete" data-mchid="${mchid}">删除</button>
    </td>
  </tr>`;
}

function renderMerchants() {
  renderInto('#merchants-body', S.merchants.length
    ? S.merchants.map(merchantRow).join('')
    : emptyRow(8, '暂无商户。项目第一次调用接口时会自动登记，或者点上方按钮生成 / 登记商户。'));
}

function keyValueRow(label, value, copyable = true) {
  return `<div><div class="k">${label}</div><div class="v mono break">${esc(value)}
    ${copyable ? `<button class="link" data-act="copy" data-text="${esc(value)}">复制</button>` : ''}</div></div>`;
}

function credentialsModal(m, ov) {
  const p = ov.platform;
  const pubMode = p.mode === 'public_key';
  modal('测试商户已生成', `
    <div class="hint">把下面这些信息配置到你的项目里。私钥只在这里和「私钥」按钮中可见，请妥善保存。</div>
    <h4>商户侧（相当于商户平台的 API 安全配置）</h4>
    <div class="kv">
      ${keyValueRow('商户号 mchid', m.mchid)}
      ${keyValueRow('商户 API 证书序列号', m.serial_no)}
      ${keyValueRow('APIv3 密钥', m.apiv3_key)}
      ${keyValueRow('appid', (m.appids || []).join('、'))}
    </div>
    <h4>商户 API 私钥 apiclient_key.pem</h4>
    <pre class="json" id="merchant-private-key">${esc(m.private_key)}</pre>
    <div><button class="btn btn-sm" data-act="copy" data-target="merchant-private-key">复制私钥</button></div>
    <h4>商户 API 证书 apiclient_cert.pem</h4>
    <pre class="json" id="merchant-cert">${esc(m.certificate)}</pre>
    <div><button class="btn btn-sm" data-act="copy" data-target="merchant-cert">复制证书</button></div>
    <h4>平台侧（微信支付）</h4>
    <div class="kv">
      ${keyValueRow(pubMode ? '微信支付公钥 ID' : '平台证书序列号', pubMode ? p.public_key_id : p.cert_serial)}
    </div>
    ${pubMode ? `<h4>微信支付公钥 pub_key.pem</h4><pre class="json">${esc(p.public_key_pem)}</pre>` : ''}
    <div class="hint" style="margin-top:10px">API 地址填 <code>${esc(ov.base_url)}</code>。${pubMode ? '项目需使用微信支付公钥模式验签。' : '项目会通过 GET /v3/certificates 自动下载平台证书。'}</div>
  `);
}

function merchantForm(m) {
  const isNew = !m;
  const mchidField = isNew
    ? fieldHTML('mchid', '商户号 mchid', 'text', '', '必填')
    : `<div class="field"><label>商户号</label><code>${esc(m.mchid)}</code></div>`;
  modal(isNew ? '登记已有商户' : `编辑商户 ${esc(m.mchid)}`, `
    <div class="hint">填入项目当前使用的商户号、APIv3 密钥与商户 API 证书（apiclient_cert.pem 的内容，或证书公钥），模拟器就能校验项目的请求签名。</div>
    <form class="form" id="merchant-form" style="margin-top:10px">
      ${mchidField}
      ${fieldHTML('label', '名称', 'text', m ? m.label : '', '便于识别，可留空')}
      ${fieldHTML('apiv3_key', 'APIv3 密钥（32 位）', 'text', m ? m.apiv3_key : '', '与项目配置的一致，否则解密回调会失败')}
      ${fieldHTML('appids', '绑定的 appid', 'text', m ? (m.appids || []).join(',') : '', '多个用逗号分隔；留空不校验')}
      ${fieldHTML('refund_notify_url', '退款回调地址', 'text', m ? (m.refund_notify_url || '') : '', '相当于商户平台「退款配置」里的回调地址；申请退款时没传 notify_url，退款结果通知就发到这里')}
      <div class="field wide">
        <label>商户 API 证书或公钥（PEM）</label>
        <textarea name="public_key" rows="8" placeholder="-----BEGIN CERTIFICATE-----">${esc(m && m.public_key ? m.public_key : '')}</textarea>
        <div class="hint">留空则该商户跳过请求验签。</div>
      </div>
    </form>
    <div style="margin-top:14px"><button class="btn btn-primary" data-act="merchant-save" data-mchid="${m ? esc(m.mchid) : ''}">保存</button></div>
  `);
}

// ---------- 请求日志 ----------

async function loadLogs() {
  const data = await api('/mock/api/logs');
  S.logs = data.logs || [];
  renderInto('#logs-body', S.logs.length
    ? S.logs.map((l) => `<tr>
        <td class="nowrap muted">${fmtTime(l.time)}</td>
        <td class="mono">${esc(l.method)}</td>
        <td class="mono break">${esc(l.path)}</td>
        <td class="mono">${esc(l.mchid || '-')}</td>
        <td>${signBadge(l.sign_state)}</td>
        <td class="mono">${l.status}${l.probe ? ' <span class="chip warn" title="' + esc(PROBE_HINT) + '">签名探测</span>' : ''}</td>
        <td class="nowrap">${l.latency_ms} ms</td>
        <td><button class="btn btn-sm" data-act="log-detail" data-seq="${l.seq}">详情</button></td>
      </tr>`).join('')
    : emptyRow(8, '暂无请求'));
}

function showLog(seq) {
  const l = S.logs.find((item) => String(item.seq) === String(seq));
  if (!l) return;
  modal(`请求日志 #${l.seq}`, `
    <div class="kv">
      ${keyValueRow('请求', `${l.method} ${l.path}`, false)}
      ${keyValueRow('时间', fmtFull(l.time), false)}
      ${keyValueRow('商户号', l.mchid || '-', false)}
      ${keyValueRow('商户证书序列号', l.serial_no || '-', false)}
      ${keyValueRow('验签', (SIGN_LABEL[l.sign_state] || [l.sign_state])[0], false)}
      ${keyValueRow('应答', `HTTP ${l.status}，${l.latency_ms} ms`, false)}
      ${l.probe ? keyValueRow('签名探测', '应答的 Wechatpay-Signature 以 WECHATPAY/SIGNTEST/ 开头，无法通过验签；项目应舍弃这个应答', false) : ''}
    </div>
    <h4>请求体</h4><pre class="json">${esc(pretty(l.request_body) || '-')}</pre>
    <h4>应答体</h4><pre class="json">${esc(pretty(l.response_body) || '-')}</pre>
  `);
}

// ---------- 设置与故障注入 ----------

function fieldHTML(name, label, type, value, hint) {
  return `<div class="field">
    <label>${label}</label>
    <input type="${type}" name="${name}" value="${esc(value)}">
    ${hint ? `<span class="hint">${hint}</span>` : ''}
  </div>`;
}

function settingsField(name, label, control, hint) {
  return `<div class="field">
    <label>${label}</label>
    ${control}
    ${hint ? `<span class="hint">${hint}</span>` : ''}
  </div>`;
}

function settingsSelect(name, options, value) {
  return `<select data-setting="${name}">${options.map(([v, text]) => `<option value="${esc(v)}" ${v === value ? 'selected' : ''}>${esc(text)}</option>`).join('')}</select>`;
}

function settingsSwitch(name, checked) {
  return `<div class="switch"><input type="checkbox" data-setting="${name}" ${checked ? 'checked' : ''}><span>${checked ? '已开启' : '已关闭'}</span></div>`;
}

function settingsNumber(name, value, min) {
  return `<input type="number" data-setting="${name}" value="${esc(value)}" min="${min ?? 0}">`;
}

function renderSettings() {
  const st = S.overview ? S.overview.settings : {};
  const updated = renderInto('#settings-form', [
    settingsField('platform_mode', '应答与回调的签名方式', settingsSelect('platform_mode', [
      ['cert', '平台证书模式'], ['public_key', '微信支付公钥模式'],
    ], st.platform_mode), '项目用平台证书验签就选证书模式，用微信支付公钥验签就选公钥模式'),
    settingsField('strict_sign', '严格验签', settingsSwitch('strict_sign', st.strict_sign), '开启后未登记证书的商户请求一律返回 401 SIGN_ERROR'),
    settingsField('default_apiv3_key', '默认 APIv3 密钥（32 位）', `<input type="text" data-setting="default_apiv3_key" value="${esc(st.default_apiv3_key)}">`, '宽松模式下自动登记的商户用它加密回调与平台证书；把项目的 APIv3 密钥填在这里，不登记商户也能解密回调'),
    settingsField('auto_pay', '自动支付', settingsSwitch('auto_pay', st.auto_pay), '下单后自动模拟支付成功'),
    settingsField('auto_pay_delay_ms', '自动支付延迟（毫秒）', settingsNumber('auto_pay_delay_ms', st.auto_pay_delay_ms)),
    settingsField('refund_result', '新建退款的默认结果', settingsSelect('refund_result', [
      ['SUCCESS', 'SUCCESS 成功'], ['ABNORMAL', 'ABNORMAL 异常'], ['PROCESSING', 'PROCESSING 处理中'], ['CLOSED', 'CLOSED 关闭'],
    ], st.refund_result)),
    settingsField('callback_retry_speedup', '回调重试加速倍数', settingsNumber('callback_retry_speedup', st.callback_retry_speedup, 1), '填 60 时 15s 的间隔变成 250ms'),
    settingsField('callback_max_retries', '回调最大重试次数（0-15）', settingsNumber('callback_max_retries', st.callback_max_retries)),
    settingsField('callback_timeout_ms', '回调请求超时（毫秒）', settingsNumber('callback_timeout_ms', st.callback_timeout_ms)),
    settingsField('latency_ms', '/v3 接口固定延迟（毫秒）', settingsNumber('latency_ms', st.latency_ms)),
    settingsField('mock_openid', '模拟付款人 openid', `<input type="text" data-setting="mock_openid" value="${esc(st.mock_openid)}">`, 'JSAPI 以外的场景支付时使用的付款人'),
    settingsField('strict_notify_url', '严格校验 notify_url', settingsSwitch('strict_notify_url', st.strict_notify_url), '开启后 notify_url 必须是 https 且不能带查询串（官方要求）；关闭后允许 http://127.0.0.1 这类本地回调地址'),
    settingsField('public_base_url', '对外基础地址', `<input type="text" data-setting="public_base_url" value="${esc(st.public_base_url)}">`, '用于拼接 h5_url 与收银台地址；留空则按请求的 Host 生成'),
    settingsField('fee_rate', '交易手续费费率（%）', `<input type="number" data-setting="fee_rate" value="${esc(st.fee_rate)}" min="0" max="100" step="0.01">`, '只影响交易账单里的手续费列'),
  ].join(''));
  if (!updated) return;
  document.querySelectorAll('#settings-form [data-setting][type=checkbox]').forEach((el) => {
    el.addEventListener('change', () => { el.parentElement.querySelector('span').textContent = el.checked ? '已开启' : '已关闭'; });
  });
}

function renderFaultForm() {
  $('#fault-form').innerHTML = [
    settingsField('method', '请求方法', settingsSelect('method', [['', '任意'], ['GET', 'GET'], ['POST', 'POST']], 'POST').replace('data-setting=', 'data-fault=')),
    fieldHTML('path_prefix', '路径前缀', 'text', '', '如 /v3/pay/transactions/jsapi，留空匹配全部').replace('name="path_prefix"', 'data-fault="path_prefix"'),
    settingsField('http_status', '返回的 HTTP 状态码', '<input type="number" data-fault="http_status" value="500" min="0" max="599">', '0 表示不改应答，只加延迟'),
    settingsField('code', '错误码 code', '<input type="text" data-fault="code" value="SYSTEM_ERROR">'),
    settingsField('message', '错误说明 message', '<input type="text" data-fault="message" value="系统繁忙，请稍后重试">'),
    settingsField('latency_ms', '额外延迟（毫秒）', '<input type="number" data-fault="latency_ms" value="0" min="0">'),
    settingsField('probe_signature', '签名探测', '<div class="switch"><input type="checkbox" data-fault="probe_signature"><span>已关闭</span></div>', esc(PROBE_HINT) + '勾选后应答内容照常返回，但签名是错的；项目应舍弃这个应答。此时不使用上面的状态码、错误码与错误说明'),
    settingsField('remaining', '剩余触发次数', '<input type="number" data-fault="remaining" value="1" min="0">', '0 表示一直生效'),
  ].join('');
  document.querySelectorAll('#fault-form [data-fault][type=checkbox]').forEach((el) => {
    el.addEventListener('change', () => { el.parentElement.querySelector('span').textContent = el.checked ? '已开启' : '已关闭'; });
  });
}

function formData(root, attr) {
  const out = {};
  root.querySelectorAll(`[${attr}]`).forEach((el) => {
    const value = el.type === 'checkbox' ? el.checked : el.value;
    if (el.type === 'number' || (el.dataset.number === '1')) out[el.getAttribute(attr)] = value === '' ? 0 : Number(value);
    else out[el.getAttribute(attr)] = value;
  });
  return out;
}

async function loadFaults() {
  const data = await api('/mock/api/faults');
  S.faults = data.faults || [];
  renderInto('#faults-body', S.faults.length
    ? S.faults.map((f) => `<tr>
        <td class="mono">${esc(f.method || '任意方法')} ${esc(f.path_prefix || '任意路径')}</td>
        <td>${f.probe_signature ? '<span class="chip warn">签名探测</span> 应答使用错误的签名' : (f.http_status ? `HTTP ${f.http_status} ${esc(f.code || '')} ${esc(f.message || '')}` : '不改应答')}${f.latency_ms ? `，延迟 +${f.latency_ms} ms` : ''}</td>
        <td>${f.hits}</td>
        <td>${f.remaining > 0 ? f.remaining : '一直生效'}</td>
        <td><button class="btn btn-sm btn-danger" data-act="fault-delete" data-id="${esc(f.id)}">删除</button></td>
      </tr>`).join('')
    : emptyRow(5, '没有生效中的故障规则'));
}

async function saveSettings() {
  const payload = formData($('#settings-form'), 'data-setting');
  const data = await api('/mock/api/settings', 'PATCH', payload);
  S.overview.settings = data.settings;
  S.settingsDirty = false;
  renderSettings();
  toast('设置已保存');
  run(poll);
}

// ---------- 事件绑定 ----------

document.addEventListener('click', (event) => {
  const el = event.target.closest('[data-act]');
  if (!el) return;
  const act = el.dataset.act;
  const withBusy = async (fn) => {
    el.disabled = true;
    try {
      await fn();
    } finally {
      el.disabled = false;
    }
  };
  run(async () => {
    switch (act) {
      case 'tab': switchTab(el.dataset.tab); break;
      case 'close-modal': closeModal(); break;
      case 'copy': {
        const target = el.dataset.target ? document.getElementById(el.dataset.target) : null;
        await copyText(el.dataset.text || (target ? (target.value !== undefined ? target.value : target.textContent) : ''));
        break;
      }
      case 'refresh': await refreshTab(); break;
      case 'order-detail': await showOrder(el.dataset.path); break;
      case 'pay': {
        await withBusy(async () => {
          await api(`${el.dataset.path}/pay`, 'POST');
          toast('已模拟支付成功，正在推送回调');
          await refreshTab();
          if (S.modalRefresh) await S.modalRefresh();
        });
        break;
      }
      case 'pay-error': payFailModal(el.dataset.path); break;
      case 'pay-fail-confirm': {
        await withBusy(async () => {
          const reason = $('#pay-fail-reason').value || $('#pay-fail-custom').value.trim();
          await api(`${el.dataset.path}/pay-error`, 'POST', { reason });
          S.modalRefresh = null;
          closeModal();
          toast('已模拟支付失败：订单保持未支付，不会推送回调');
          await refreshTab();
        });
        break;
      }
      case 'probe': {
        await withBusy(async () => {
          await api(`/mock/api/events/${encodeURIComponent(el.dataset.id)}/resend`, 'POST', { probe: true });
          toast('已用错误的签名重发：项目应验签失败并应答 4xx / 5xx', 'warn');
          await refreshTab();
          if (S.modalRefresh) await S.modalRefresh();
        });
        break;
      }
      case 'resend': {
        await withBusy(async () => {
          await api(`/mock/api/events/${encodeURIComponent(el.dataset.id)}/resend`, 'POST');
          toast('已触发重发');
          await refreshTab();
          if (S.modalRefresh) await S.modalRefresh();
        });
        break;
      }
      case 'event-detail': await showEvent(el.dataset.id); break;
      case 'refund-succeed':
      case 'refund-close': {
        await withBusy(async () => {
          await api(`${el.dataset.path}/${act === 'refund-succeed' ? 'succeed' : 'close'}`, 'POST');
          toast(act === 'refund-succeed' ? '退款单已置为成功' : '退款单已关闭');
          await refreshTab();
          if (S.modalRefresh) await S.modalRefresh();
        });
        break;
      }
      case 'merchant-generate': {
        const generated = await api('/mock/api/merchants/generate', 'POST', {});
        await poll();
        credentialsModal(generated, S.overview);
        break;
      }
      case 'merchant-new': merchantForm(null); break;
      case 'merchant-edit': merchantForm(S.merchants.find((m) => m.mchid === el.dataset.mchid) || null); break;
      case 'merchant-save': {
        const form = $('#merchant-form');
        const body = {};
        new FormData(form).forEach((value, key) => { body[key] = value; });
        // 接口里的 appids 是数组，表单里填的是逗号分隔的字符串。
        body.appids = body.appids.split(/[\s,]+/).filter(Boolean);
        if (el.dataset.mchid) await api(`/mock/api/merchants/${encodeURIComponent(el.dataset.mchid)}`, 'PUT', body);
        else await api('/mock/api/merchants', 'POST', body);
        await poll();
        closeModal();
        toast('商户已保存');
        break;
      }
      case 'merchant-secret': {
        const m = await api(`/mock/api/merchants/${encodeURIComponent(el.dataset.mchid)}/secret`);
        credentialsModal(m, S.overview);
        break;
      }
      case 'merchant-delete': {
        if (!window.confirm(`确定删除商户 ${el.dataset.mchid} 吗？其历史订单会保留。`)) break;
        await api(`/mock/api/merchants/${encodeURIComponent(el.dataset.mchid)}`, 'DELETE');
        await poll();
        toast('商户已删除');
        break;
      }
      case 'toggle-secret': {
        const span = el.parentElement.querySelector('.secret-text');
        const m = S.merchants.find((item) => item.mchid === el.closest('tr').querySelector('td').textContent);
        if (m) {
          const showing = el.textContent === '隐藏';
          span.textContent = showing ? maskKey(m.apiv3_key) : m.apiv3_key;
          el.textContent = showing ? '显示' : '隐藏';
        }
        break;
      }
      case 'log-detail': showLog(el.dataset.seq); break;
      case 'save-settings': await saveSettings(); break;
      case 'add-fault': {
        const values = {};
        $('#fault-form').querySelectorAll('[data-fault]').forEach((node) => {
          values[node.dataset.fault] = node.type === 'checkbox' ? node.checked : node.value;
        });
        await api('/mock/api/faults', 'POST', {
          method: values.method,
          path_prefix: values.path_prefix,
          // 签名探测规则返回正常的应答内容，只是签名是错的，所以不改状态码。
          http_status: values.probe_signature ? 0 : Number(values.http_status),
          code: values.code,
          message: values.message,
          latency_ms: Number(values.latency_ms),
          probe_signature: !!values.probe_signature,
          remaining: Number(values.remaining),
        });
        await loadFaults();
        toast('故障规则已添加');
        break;
      }
      case 'fault-delete':
        await api(`/mock/api/faults/${encodeURIComponent(el.dataset.id)}`, 'DELETE');
        await loadFaults();
        break;
      case 'reset':
        if (!window.confirm('确定清空全部订单、退款单、回调通知与日志吗？')) break;
        await api('/mock/api/reset', 'POST');
        closeModal();
        await poll();
        toast('已清空测试数据');
        break;
      default: break;
    }
  });
});

$('#order-mchid').addEventListener('change', (event) => { S.filter.mchid = event.target.value; run(loadOrders); });
$('#order-state').addEventListener('change', (event) => { S.filter.state = event.target.value; run(loadOrders); });
let searchTimer = null;
$('#order-q').addEventListener('input', (event) => {
  clearTimeout(searchTimer);
  searchTimer = setTimeout(() => { S.filter.q = event.target.value.trim(); run(loadOrders); }, 250);
});
$('#event-status').addEventListener('change', () => run(loadEvents));

$('#modal-root').addEventListener('click', (event) => {
  if (event.target.id === 'modal-backdrop') closeModal();
});
document.addEventListener('keydown', (event) => {
  if (event.key === 'Escape' && !event.target.closest('input, textarea, select')) closeModal();
});

$('#settings-form').addEventListener('input', () => { S.settingsDirty = true; });

// ---------- 启动 ----------

(async () => {
  await poll();
  setInterval(poll, 2000);
})();
