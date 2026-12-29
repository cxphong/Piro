'use strict';

// Gửi các việc trong bảng ledger_events sang ledger. Gửi lại bao nhiêu lần cũng được,
// vì ledger chỉ ghi mỗi mã một lần.
//
// Một đơn đi theo chuỗi, bước trước vào sổ rồi mới tạo bước sau:
//   payment_received -> settlement (tiền về ví) -> release (cho shop rút, sau RELEASE_AFTER_DAYS ngày)

const { QueryTypes } = require('sequelize');
const { sequelize, LedgerEvent, MoneyOut } = require('./models');

const POLL_MS = 1000;
const BATCH = 20;
const TIMEOUT_MS = 5000;
const LEASE_SECONDS = 180; // dài hơn thời gian gửi hết một lượt, chết giữa chừng thì sau đó gửi lại
const MAX_WAIT_SECONDS = 300;

const PATHS = {
  payment_received: () => '/v1/payments',
  settlement: () => '/v1/settlements',
  release: (id) => `/v1/payments/${encodeURIComponent(id)}/release`,
  payout_start: () => '/v1/payouts',
  payout_succeeded: (id) => `/v1/payouts/${id}/succeeded`,
  payout_failed: (id) => `/v1/payouts/${id}/failed`,
  refund_start: () => '/v1/refunds',
  refund_succeeded: (id) => `/v1/refunds/${id}/succeeded`,
  refund_failed: (id) => `/v1/refunds/${id}/failed`,
};

/** Nhận một lượt việc tới hạn. SKIP LOCKED để chạy nhiều bản jobs mà không giành nhau. */
function claim() {
  return sequelize.query(
    `UPDATE ledger_events
        SET attempts = attempts + 1, next_attempt_at = now() + make_interval(secs => :lease), "updatedAt" = now()
      WHERE id IN (SELECT id FROM ledger_events
                    WHERE status = 'pending' AND next_attempt_at <= now()
                    ORDER BY next_attempt_at LIMIT :batch FOR UPDATE SKIP LOCKED)
      RETURNING id, kind, source_id, payment_id, body, attempts`,
    { replacements: { lease: LEASE_SECONDS, batch: BATCH }, type: QueryTypes.SELECT }
  );
}

/** Gọi ledger. Trả { ok, status, answer }, hoặc { error } nếu không biết ledger đã nhận chưa. */
async function call(event, { url, token }) {
  try {
    const res = await fetch(new URL(PATHS[event.kind](event.source_id), url), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
      body: JSON.stringify(event.body),
      signal: AbortSignal.timeout(TIMEOUT_MS),
    });
    const text = await res.text();
    let answer = {};
    try { answer = JSON.parse(text); } catch { /* proxy hay trang lỗi, không phải ledger */ }
    return { ok: res.ok, status: res.status, code: answer.error?.code, answer, error: res.ok ? null : `ledger trả ${res.status}: ${text.slice(0, 300)}` };
  } catch (e) {
    // Timeout là không biết, không phải thất bại. Gửi lại cùng mã là an toàn.
    return { ok: false, error: e.cause?.code || e.name };
  }
}

const REFUSED = ['invalid_request', 'insufficient_funds', 'idempotency_conflict', 'already_refunded', 'hold_closed', 'payment_not_found'];

/** Từ câu trả lời của ledger, quyết định việc này xong chưa và việc gì tiếp theo. */
async function apply(event, reply, releaseAfterDays, transaction) {
  const isStart = event.kind === 'payout_start' || event.kind === 'refund_start';
  if (reply.ok) {
    if (event.kind === 'payment_received') await addNext('settlement', event, settlementOf(event.body), new Date(), transaction);
    if (event.kind === 'settlement') {
      const due = new Date(Date.now() + releaseAfterDays * 86_400_000);
      await addNext('release', event, { occurred_at: due.toISOString() }, due, transaction);
    }
    if (isStart) {
      const change = reply.answer.status === 'holding'
        ? { status: 'holding', amount: reply.answer.customer_amount ?? reply.answer.amount }
        : { status: 'rejected', reason: `ledger báo khoản giữ là ${reply.answer.status}` };
      await MoneyOut.update(change, { where: { id: event.source_id, status: 'requested' }, transaction });
    }
    return { status: 'sent' };
  }
  if (isStart && REFUSED.includes(reply.code)) {
    // Ledger từ chối là câu trả lời rõ ràng, ví dụ shop không đủ tiền. Báo cho shop, không cần người xem.
    await MoneyOut.update({ status: 'rejected', reason: reply.code }, { where: { id: event.source_id, status: 'requested' }, transaction });
    return { status: 'sent' };
  }
  if (event.kind === 'release' && reply.code === 'already_refunded') {
    // Đang hoàn thì chờ kết quả: hoàn hỏng thì vẫn phải mở tiền cho shop.
    const refunded = await MoneyOut.count({ where: { ledger_payment_id: event.source_id, kind: 'refund', status: 'succeeded' }, transaction });
    return refunded ? { status: 'skipped' } : { status: 'pending', wait: 3600 };
  }
  // 400: dữ liệu sai. 409: sổ đang khác với điều mình báo. Còn lại (401, 404, 429, 5xx) là do cấu hình,
  // do bước trước chưa vào sổ, hoặc ledger đang hỏng: thử lại. Tiền đã đi thật thì sớm muộn cũng phải vào sổ.
  return { status: [400, 409].includes(reply.status) ? 'needs_person' : 'pending' };
}

// NOWPayments báo finished nghĩa là tiền đã tới ví của mình, và outcome_amount là số thật nhận được.
// Phí của họ đã trừ trước đó nên ở đây là 0.
function settlementOf(payment) {
  return {
    settlement_id: payment.payment_id, provider: payment.provider, currency: payment.currency,
    gross_amount: payment.amount, provider_fee: '0', occurred_at: payment.occurred_at,
  };
}

function addNext(kind, event, body, due, transaction) {
  return LedgerEvent.bulkCreate([{ kind, source_id: event.source_id, payment_id: event.payment_id, body, next_attempt_at: due }],
    { ignoreDuplicates: true, transaction });
}

/** Gửi một lượt, trả số việc đã xử lý. */
async function sendBatch(config) {
  const events = await claim();
  for (const event of events) {
    const reply = await call(event, config);
    await sequelize.transaction(async (transaction) => {
      const next = await apply(event, reply, config.releaseAfterDays, transaction);
      if (reply.error) console.error('[ledger]', event.kind, event.source_id, `lần ${event.attempts}`, next.status, reply.error);
      const wait = next.wait ?? Math.min(MAX_WAIT_SECONDS, 2 ** Math.min(event.attempts, 10));
      await sequelize.query(
        `UPDATE ledger_events SET status = :status, last_error = :error,
                next_attempt_at = now() + make_interval(secs => :wait), "updatedAt" = now()
          WHERE id = :id AND status = 'pending'`,
        { replacements: { status: next.status, error: reply.error ?? null, wait, id: event.id }, type: QueryTypes.UPDATE, transaction }
      );
    });
  }
  return events.length;
}

/** Mỗi phút nhắc nếu còn việc chờ người xem hoặc gửi mãi không được. */
async function reportStuck() {
  const [row] = await sequelize.query(
    `SELECT count(*) FILTER (WHERE status = 'needs_person')::int AS "needsPerson",
            count(*) FILTER (WHERE status = 'pending' AND attempts >= 8)::int AS late
       FROM ledger_events`,
    { type: QueryTypes.SELECT }
  );
  if (row.needsPerson || row.late) {
    console.error(`[ledger] ${row.needsPerson} việc cần người xem, ${row.late} việc gửi nhiều lần chưa được. Xem bảng ledger_events`);
  }
  return row;
}

/** Chờ bao nhiêu ngày sau khi tiền về ví thì cho shop rút. Không đặt thì 1 ngày. */
function releaseAfterDays(raw = process.env.RELEASE_AFTER_DAYS) {
  if (raw === undefined || raw === '') return 1;
  const days = Number(raw);
  if (!Number.isFinite(days) || days < 0) throw new Error(`RELEASE_AFTER_DAYS không hợp lệ: ${raw}`);
  return days;
}

function start(env = process.env) {
  const config = { url: env.LEDGER_URL, token: env.LEDGER_API_TOKEN, releaseAfterDays: releaseAfterDays(env.RELEASE_AFTER_DAYS) };
  if (!config.url || !config.token) {
    console.error('[ledger] thiếu LEDGER_URL hoặc LEDGER_API_TOKEN, chưa gửi gì sang ledger. Việc vẫn nằm chờ trong ledger_events');
    return;
  }
  const loop = async () => {
    let n = 0;
    try {
      n = await sendBatch(config);
    } catch (e) {
      console.error('[ledger] lỗi khi gửi:', e.message);
    }
    setTimeout(loop, n === BATCH ? 0 : POLL_MS);
  };
  loop();
  setInterval(() => reportStuck().catch((e) => console.error('[ledger]', e.message)), 60_000);
}

module.exports = { start, sendBatch, reportStuck, releaseAfterDays };
