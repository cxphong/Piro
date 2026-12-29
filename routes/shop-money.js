'use strict';
const express = require('express');
const shopAuth = require('../middleware/shop-auth');
const { MoneyOut } = require('../models');
const { getCurrency, fromUnits } = require('../lib/currencies');
const { MoneyOutError, requestPayout, requestRefund } = require('../lib/money-out');

// Shop xem tiền, xin rút tiền và xin hoàn tiền. Mỗi shop chỉ thấy và chỉ đụng được tiền của mình.
const router = express.Router();

const show = (out) => ({
  id: out.id,
  request_id: out.request_id,
  payment_id: out.payment_id ?? undefined,
  currency: out.currency,
  amount: out.amount === null ? null : fromUnits(out.amount, getCurrency(out.currency).decimals),
  address: out.to_address,
  status: out.status,
  tx_hash: out.tx_hash,
  reason: out.reason,
  created_at: out.createdAt,
});

const handle = (fn) => async (req, res) => {
  try {
    await fn(req, res);
  } catch (e) {
    if (e instanceof MoneyOutError) return res.status(e.status).json({ error: e.code, message: e.message });
    console.error('shop-money error:', e);
    res.status(500).json({ error: 'internal' });
  }
};

/**
 * @openapi
 * /balances/{currency}:
 *   get:
 *     summary: Shop balance (pending, available, held)
 *     tags: [Shop money]
 *     parameters:
 *       - { name: currency, in: path, required: true, schema: { type: string, enum: [USDTTRC20, USDTERC20] } }
 *     responses:
 *       200: { description: Amounts as decimal strings }
 */
router.get('/balances/:currency', shopAuth, handle(async (req, res) => {
  const currency = getCurrency(req.params.currency);
  if (!currency) return res.status(400).json({ error: 'invalid_request', message: 'loại tiền chưa hỗ trợ' });
  const { LEDGER_URL, LEDGER_API_TOKEN } = process.env;
  const url = new URL(`/v1/shops/${req.shop.id}/balance?currency=${currency.code}`, LEDGER_URL);
  const r = await fetch(url, { headers: { Authorization: `Bearer ${LEDGER_API_TOKEN}` }, signal: AbortSignal.timeout(5000) });
  const body = await r.json();
  // Shop chưa có đơn nào thì ledger chưa mở tài khoản
  const units = body.error?.code === 'account_not_found' ? { pending: '0', available: '0', held: '0' } : body;
  if (!r.ok && units === body) throw new Error(`ledger trả ${r.status}`);
  const show = (v) => fromUnits(v, currency.decimals);
  res.json({ currency: currency.code, pending: show(units.pending), available: show(units.available), held: show(units.held) });
}));

/**
 * @openapi
 * /payouts:
 *   post:
 *     summary: Request a payout of the shop's available balance
 *     description: Safe to retry with the same request_id. Status becomes holding or rejected within seconds.
 *     tags: [Shop money]
 *     requestBody:
 *       required: true
 *       content:
 *         application/json:
 *           schema:
 *             type: object
 *             required: [request_id, currency, amount, address]
 *             properties:
 *               request_id: { type: string }
 *               currency: { type: string, enum: [USDTTRC20, USDTERC20] }
 *               amount: { type: string, example: "98.5" }
 *               address: { type: string }
 *     responses:
 *       202: { description: Accepted }
 * /refunds:
 *   post:
 *     summary: Request a full refund of a payment
 *     tags: [Shop money]
 *     requestBody:
 *       required: true
 *       content:
 *         application/json:
 *           schema:
 *             type: object
 *             required: [request_id, payment_id, address]
 *             properties:
 *               request_id: { type: string }
 *               payment_id: { type: string, format: uuid }
 *               address: { type: string, description: Customer wallet }
 *     responses:
 *       202: { description: Accepted }
 */
router.post('/payouts', shopAuth, handle(async (req, res) => res.status(202).json(show(await requestPayout(req.shop, req.body)))));
router.post('/refunds', shopAuth, handle(async (req, res) => res.status(202).json(show(await requestRefund(req.shop, req.body)))));

const read = (kind) => handle(async (req, res) => {
  if (!/^[0-9a-f-]{36}$/i.test(req.params.id)) return res.status(404).json({ error: 'not_found' });
  const out = await MoneyOut.findOne({ where: { id: req.params.id, kind, shop_id: req.shop.id } });
  if (!out) return res.status(404).json({ error: 'not_found' });
  res.json(show(out));
});
router.get('/payouts/:id', shopAuth, read('payout'));
router.get('/refunds/:id', shopAuth, read('refund'));

module.exports = router;
