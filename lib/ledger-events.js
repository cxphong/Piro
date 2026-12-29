'use strict';

// Tiền thật đã về thì phải báo cho ledger. File này đổi webhook thành việc cần báo và ghi vào
// bảng ledger_events, trong cùng transaction với webhook. jobs/ledger-sender.js gửi đi sau.
// Vì vậy ledger có chết thì webhook vẫn nhận được, và không đơn nào bị quên.

const { LedgerEvent } = require('../models');
const { getCurrency, toUnits } = require('./currencies');

/** OUR_FEE_BPS là phí của mình, 200 nghĩa là 2%. Chưa đặt hoặc đặt sai thì trả null. */
function feeBps(raw = process.env.OUR_FEE_BPS) {
  return /^\d{1,4}$/.test(raw ?? '') ? BigInt(raw) : null;
}

/**
 * Đổi webhook "finished" thành body của POST /v1/payments bên ledger.
 *
 * Số tiền là outcome_amount, tức là số thật sự vào tài khoản mình. Không dùng price_amount,
 * vì đó là giá của đơn, còn khách trả bao nhiêu và quy đổi được bao nhiêu là chuyện khác.
 *
 * Trả { body } nếu ghi được, hoặc { problem } nếu cần người xem.
 */
function toLedgerPayment(raw, shopId, bps = feeBps()) {
  if (!raw.payment_id) return { problem: 'webhook không có payment_id' };
  if (!shopId) return { problem: 'có tiền về nhưng không tìm thấy đơn' };
  const currency = getCurrency(raw.outcome_currency);
  if (!currency) return { problem: `chưa hỗ trợ loại tiền "${raw.outcome_currency}"` };
  const amount = toUnits(raw.outcome_amount, currency.decimals);
  if (amount === null) return { problem: `outcome_amount không hợp lệ: ${raw.outcome_amount}` };
  if (bps === null) return { problem: 'chưa đặt OUR_FEE_BPS' };
  const at = new Date(raw.updated_at ?? Date.now());
  return {
    body: {
      payment_id: ledgerPaymentId(raw),
      shop_id: String(shopId),
      provider: 'nowpayments',
      currency: currency.code,
      amount: String(amount),
      fee: String((amount * bps) / 10000n),
      occurred_at: (Number.isNaN(at.getTime()) ? new Date() : at).toISOString(),
    },
  };
}

// Dùng mã của lần trả tiền bên nhà cung cấp, không dùng mã đơn của mình: một đơn có thể được trả
// nhiều lần, mỗi lần là một khoản tiền riêng. Đối soát với báo cáo của họ cũng theo mã này.
function ledgerPaymentId(raw) {
  return `nowpayments-${raw.payment_id || 'khong-ma'}`;
}

/**
 * Ghi việc cần báo cho ledger. payment là đơn trong bảng payments, có thể null.
 * Webhook gửi lại thì không ghi thêm, vì (kind, source_id) là duy nhất.
 */
async function recordNowpayments(raw, payment, transaction) {
  let row;
  if (raw.payment_status === 'finished') {
    const { body, problem } = toLedgerPayment(raw, payment?.user_id);
    row = { kind: 'payment_received', body: body ?? null, problem };
  } else if (raw.payment_status === 'refunded') {
    // Nhà cung cấp tự hoàn, không qua yêu cầu hoàn của shop. Webhook không nói rõ đã hoàn bao nhiêu, nên để người xem.
    const paid = await LedgerEvent.findOne({
      where: { kind: 'payment_received', source_id: ledgerPaymentId(raw) }, transaction,
    });
    if (!paid) return;
    row = { kind: 'provider_refunded', body: null, problem: 'nhà cung cấp đã hoàn tiền, kiểm tra số tiền rồi ghi vào ledger' };
  } else {
    return;
  }
  if (row.problem) console.error('[ledger] cần người xem:', ledgerPaymentId(raw), row.problem);
  await LedgerEvent.bulkCreate([{
    kind: row.kind,
    source_id: ledgerPaymentId(raw),
    payment_id: payment?.id ?? null,
    body: row.body,
    status: row.problem ? 'needs_person' : 'pending',
    last_error: row.problem ?? null,
  }], { ignoreDuplicates: true, transaction });
}

module.exports = { recordNowpayments, toLedgerPayment, feeBps };
