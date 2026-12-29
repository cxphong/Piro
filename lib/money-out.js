'use strict';

// Tiền rời ví: trả shop và hoàn khách. Code ở đây không tự gửi tiền. Nhân viên gửi, rồi báo kết quả
// bằng bin/money-out.js. Mỗi bước đổi trạng thái và ghi việc cần báo cho ledger trong cùng một transaction.

const { LedgerEvent, MoneyOut, sequelize } = require('../models');
const { getCurrency, toUnits } = require('./currencies');

class MoneyOutError extends Error {
  constructor(status, code, message) {
    super(message);
    this.status = status;
    this.code = code;
  }
}
const invalid = (message) => new MoneyOutError(400, 'invalid_request', message);

function checkRequestId(requestId) {
  if (typeof requestId !== 'string' || !/^[\w.-]{1,100}$/.test(requestId)) {
    throw invalid('request_id phải là chuỗi 1 tới 100 ký tự, gồm chữ, số, dấu . _ -');
  }
}

function checkAddress(currency, address) {
  if (typeof address !== 'string' || !currency.address.test(address)) {
    throw invalid(`địa chỉ nhận không đúng kiểu của ${currency.code}`);
  }
}

/** Tạo yêu cầu và báo ledger giữ tiền. Cùng request_id thì trả yêu cầu cũ, nội dung khác thì từ chối. */
async function create(row, event) {
  return sequelize.transaction(async (transaction) => {
    const { shop_id, kind, request_id } = row;
    const [out, created] = await MoneyOut.findOrCreate({
      where: { shop_id, kind, request_id }, defaults: row, transaction,
    });
    if (created) {
      await LedgerEvent.create({ kind: `${kind}_start`, source_id: out.id, payment_id: row.payment_id, body: event(out.id) }, { transaction });
      return out;
    }
    const same = out.to_address === row.to_address && out.currency === row.currency
      && (kind === 'refund' ? out.payment_id === row.payment_id : String(out.amount) === row.amount);
    if (!same) throw new MoneyOutError(409, 'idempotency_conflict', 'request_id này đã dùng cho một yêu cầu khác');
    return out;
  });
}

async function requestPayout(shop, { request_id, currency: code, amount, address } = {}) {
  checkRequestId(request_id);
  const currency = getCurrency(code);
  if (!currency) throw invalid('loại tiền chưa hỗ trợ');
  checkAddress(currency, address);
  // Bắt buộc là chuỗi: số thực của JSON có thể đã sai trước khi tới đây
  const exact = new RegExp(`^\\d+(\\.\\d{1,${currency.decimals}})?$`);
  const units = typeof amount === 'string' && exact.test(amount) ? toUnits(amount, currency.decimals) : null;
  if (units === null) throw invalid(`amount phải là chuỗi lớn hơn 0, tối đa ${currency.decimals} chữ số lẻ, ví dụ "98.5"`);
  const row = { kind: 'payout', shop_id: shop.id, request_id, currency: currency.code, amount: String(units), to_address: address };
  return create(row, (id) => ({ payout_id: id, shop_id: shop.id, currency: currency.code, amount: String(units) }));
}

async function requestRefund(shop, { request_id, payment_id, address } = {}) {
  checkRequestId(request_id);
  if (typeof payment_id !== 'string' || !/^[0-9a-f-]{36}$/i.test(payment_id)) throw invalid('payment_id không hợp lệ');
  const received = await LedgerEvent.findAll({ where: { kind: 'payment_received', payment_id } });
  // Tin theo shop đã ghi vào sổ, không theo bảng payments, vì bảng đó sửa được
  const mine = received.filter((e) => e.body?.shop_id === shop.id);
  if (mine.length === 0) throw new MoneyOutError(404, 'payment_not_found', 'đơn này chưa có tiền về');
  if (mine.length > 1 || mine[0].status !== 'sent') {
    throw new MoneyOutError(409, 'needs_person', 'đơn này cần người xem trước khi hoàn');
  }
  const { payment_id: ledgerPaymentId, currency: code } = mine[0].body;
  checkAddress(getCurrency(code), address);
  const row = { kind: 'refund', shop_id: shop.id, request_id, payment_id, ledger_payment_id: ledgerPaymentId, currency: code, to_address: address };
  return create(row, (id) => ({ refund_id: id, payment_id: ledgerPaymentId }));
}

/** Đổi trạng thái có khóa dòng, để hai nhân viên không cùng gửi một khoản. */
async function move(id, from, change, eventFor) {
  return sequelize.transaction(async (transaction) => {
    const out = await MoneyOut.findByPk(id, { transaction, lock: transaction.LOCK.UPDATE });
    if (!out) throw new MoneyOutError(404, 'not_found', `không có khoản ${id}`);
    if (!from.includes(out.status)) {
      throw new MoneyOutError(409, 'wrong_status', `khoản này đang là ${out.status}, cần là ${from.join(' hoặc ')}`);
    }
    await out.update(change(out), { transaction });
    const event = eventFor?.(out);
    if (event) await LedgerEvent.create({ source_id: out.id, payment_id: out.payment_id, ...event }, { transaction });
    return out;
  });
}

/** Nhân viên nhận việc. Phải gọi trước khi gửi tiền. */
const take = (id) => move(id, ['holding'], () => ({ status: 'sending' }));

/** Tiền đã tới nơi và đủ xác nhận. */
const succeeded = (id, txHash) => move(id, ['sending'], (out) => {
  if (!getCurrency(out.currency).txHash.test(txHash ?? '')) throw invalid('mã giao dịch blockchain không đúng');
  return { status: 'succeeded', tx_hash: txHash.toLowerCase() };
}, (out) => ({
  kind: `${out.kind}_succeeded`,
  body: {
    occurred_at: new Date().toISOString(),
    ...(out.kind === 'refund' && { paid_from: 'wallet' }), // tiền đã về ví mình, nên mình gửi từ ví
  },
}));

/** Chắc chắn tiền chưa đi. Không chắc thì đừng gọi, vì tiền sẽ mở lại cho shop rút lần nữa. */
const failed = (id, reason) => move(id, ['holding', 'sending'], () => {
  if (!reason) throw invalid('cần ghi lý do');
  return { status: 'failed', reason };
}, (out) => ({ kind: `${out.kind}_failed`, body: {} }));

module.exports = { MoneyOutError, requestPayout, requestRefund, take, succeeded, failed };
