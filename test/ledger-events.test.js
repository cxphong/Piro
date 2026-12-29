'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const { toLedgerPayment, feeBps } = require('../lib/ledger-events');
const { toUnits, fromUnits, getCurrency } = require('../lib/currencies');

const finished = {
  payment_id: 5077125051, invoice_id: 4522625843, payment_status: 'finished',
  price_amount: 100, price_currency: 'usd', pay_amount: 0.0016, pay_currency: 'btc',
  outcome_amount: 99.5, outcome_currency: 'usdttrc20', updated_at: '2026-12-24T12:00:00.000Z',
};

test('đổi số tiền không sai một đơn vị nào', () => {
  assert.equal(toUnits(98.5, 6), 98500000n);
  assert.equal(toUnits(0.1 + 0.2, 6), 300000n); // số thực là 0.30000000000000004
  assert.equal(toUnits('1.2345679', 6), 1234567n); // bỏ phần thừa, không làm tròn lên
  assert.equal(toUnits(123456789.123456, 6), 123456789123456n);
  for (const bad of [0, -1, '0.0000001', 1e-7, 'abc', '', null, undefined, NaN]) assert.equal(toUnits(bad, 6), null, String(bad));
});

test('hiện số tiền cho người đọc', () => {
  for (const [units, text] of [['98500000', '98.5'], ['100000000', '100'], ['1', '0.000001'], ['0', '0'], [1000000n, '1']]) {
    assert.equal(fromUnits(units, 6), text);
  }
});

test('địa chỉ nhận phải đúng mạng', () => {
  const tron = 'TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t';
  assert.ok(getCurrency('usdttrc20').address.test(tron));
  assert.ok(!getCurrency('usdterc20').address.test(tron));
});

test('OUR_FEE_BPS phải là số từ 0 tới 9999', () => {
  assert.equal(feeBps('200'), 200n);
  assert.equal(feeBps('0'), 0n);
  for (const bad of [undefined, '', '2%', '-1', '10000', '1.5']) assert.equal(feeBps(bad), null, String(bad));
});

test('ghi số tiền thật nhận được, không ghi giá đơn', () => {
  assert.deepEqual(toLedgerPayment(finished, 'shop-1', 200n).body, {
    payment_id: 'nowpayments-5077125051', shop_id: 'shop-1', provider: 'nowpayments', currency: 'USDTTRC20',
    amount: '99500000', fee: '1990000', occurred_at: '2026-12-24T12:00:00.000Z',
  });
});

test('không chắc thì để người xem, không đoán', () => {
  const problem = (change, shop = 'shop-1', bps = 200n) => toLedgerPayment({ ...finished, ...change }, shop, bps).problem;
  assert.match(problem({}, null), /không tìm thấy đơn/);
  assert.match(problem({ outcome_currency: 'btc' }), /loại tiền "btc"/);
  assert.match(problem({ outcome_currency: 'constructor' }), /loại tiền/);
  assert.match(problem({ outcome_amount: null }), /outcome_amount/);
  assert.match(problem({ payment_id: undefined }), /payment_id/);
  assert.match(problem({}, 'shop-1', null), /OUR_FEE_BPS/);
});
