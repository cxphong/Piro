'use strict';
// Khách cầm link checkout thì làm được gì. Cần database trống như ledger-flow.test.js.
const test = require('node:test');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');

test('link checkout', { skip: process.env.TEST_LEDGER_FLOW ? false : 'cần TEST_LEDGER_FLOW=1' }, async (t) => {
  process.env.NOWPAYMENTS_API_KEY = 'khoa-gia';
  process.env.ADMIN_API_TOKEN = 'a'.repeat(32);
  process.env.WHOP_WEBHOOK_SECRET = 'khoa-whop';
  const sent = []; // những gì gửi sang nhà cung cấp, không gọi ra ngoài thật
  require('axios').post = async (url, data) => {
    const body = typeof data === 'string' ? JSON.parse(data) : data;
    sent.push({ url, body });
    return { data: url.endsWith('/plans') ? { id: `plan_${crypto.randomUUID()}` } : { id: crypto.randomUUID(), token: 'x' } };
  };
  const db = require('../models');
  const { generateApiKey, hashSecret } = require('../lib/crypto-utils');
  await db.sequelize.sync();
  const server = require('../app').listen(0);
  t.after(async () => { server.close(); await db.sequelize.close(); });

  const call = async (method, path, { body, headers } = {}) => {
    const r = await fetch(`http://127.0.0.1:${server.address().port}${path}`, {
      method, headers: { 'Content-Type': 'application/json', ...headers }, body: body && JSON.stringify(body),
    });
    return { status: r.status, body: await r.json().catch(() => null) };
  };
  const run = crypto.randomUUID().slice(0, 8);
  const newShop = async (name) => {
    const user = await db.User.create({ email: `${run}-${name}@test.invalid` });
    const { key_id, secret } = generateApiKey();
    await db.ApiKey.create({ userId: user.id, key_id, secret_hash: await hashSecret(secret) });
    return { user, headers: { 'x-key-id': key_id, 'x-api-key': secret } };
  };
  const [shop, other] = [await newShop('a'), await newShop('b')];
  if (!(await db.Provider.findOne({ where: { name: 'Crypto' } }))) await db.Provider.create({ name: 'Crypto' });
  const checkout = async (body, owner = shop) => {
    const r = await call('POST', '/sessions/checkout', { headers: owner.headers, body });
    assert.equal(r.status, 200);
    return new URL(r.body.checkout_url).search;
  };
  const link = await checkout({ amount: 100, currency: 'USD' });

  // Khách gửi giá 1, hóa đơn vẫn là 100
  const cheat = { provider: 'crypto-invoice', price_amount: 1, price_currency: 'vnd', amount: 1 };
  assert.equal((await call('POST', `/payments${link}`, { body: cheat })).status, 200);
  assert.deepEqual([sent.at(-1).body.price_amount, sent.at(-1).body.price_currency], [100, 'usd']);
  const saved = await db.Payment.findOne({ where: { user_id: shop.user.id } });
  assert.equal(Number(saved.amount), 100);

  // Phiên không có giá thì không bán, không dùng giá của khách
  const before = sent.length;
  for (const bad of [{}, { amount: 100 }, { amount: 0, currency: 'usd' }, { amount: -5, currency: 'usd' }]) {
    assert.equal((await call('POST', `/payments${await checkout(bad)}`, { body: cheat })).status, 400, JSON.stringify(bad));
  }
  assert.equal(sent.length, before);

  // Whop: giá lẻ không bị làm tròn thành gói khác, và không nhận tiền khác USD
  const whop = await db.Whop.create({ name: 'w', api_key: 'bi-mat-whop', product_id: 'p' });
  await db.UserWhopMap.create({ userId: shop.user.id, whopId: whop.id });
  const whopPrices = async (amount) => {
    const from = sent.length;
    assert.equal((await call('POST', `/payments${await checkout({ amount, currency: 'usd' })}`, { body: { provider: 'whop', amount: 1 } })).status, 200);
    return sent.slice(from).filter((s) => s.url.endsWith('/plans')).map((s) => s.body.initial_price);
  };
  assert.deepEqual(await whopPrices(9.99), [9.99]);
  assert.deepEqual(await whopPrices(10), [10]);
  assert.deepEqual(await whopPrices(10), []); // dùng lại gói 10
  assert.equal((await call('POST', `/payments${await checkout({ amount: 10, currency: 'eur' })}`, { body: { provider: 'whop' } })).status, 400);

  // Gói đăng ký phải là gói của đúng shop này
  const planOf = async (owner, code) => {
    const plan = await db.NowpaymentPlan.create({ name: code, price_amount: 5, provider_plan_id: `${run}-${code}` });
    const sub = await db.Subscription.create({ userId: owner.user.id, product_id: code, price_amount: 5, price_currency: 'USD' });
    await db.Subscription_NowpaymentPlan_Map.create({ subscriptionId: sub.id, nowpaymentPlanId: plan.id });
    return `${run}-${code}`;
  };
  const [mine, theirs] = [await planOf(shop, 'cua-minh'), await planOf(other, 'cua-nguoi-khac')];
  const subscribe = async (plan, l = link) => (await call('POST', `/payments${l}`, {
    body: { provider: 'crypto-subscription', email: 'k@test.invalid', subscription_plan_id: plan },
  })).status;
  assert.equal(await subscribe(mine), 200);
  assert.equal(await subscribe(theirs), 400);
  assert.equal(await subscribe('khong-co'), 400);
  assert.equal(await subscribe(mine, await checkout({ meta: { plan_id: 'goi-khac' } })), 400);

  // Link checkout không mở được trang quản trị và đơn của người khác
  assert.equal((await call('GET', `/payments/${saved.id}${link}`)).status, 200);
  assert.equal((await call('GET', `/payments/${saved.id}${await checkout({ amount: 1, currency: 'usd' }, other)}`)).status, 404);
  const adminOnly = [['GET', '/users'], ['POST', '/users'], ['GET', '/payments'], ['PUT', `/payments/${saved.id}`],
    ['DELETE', `/payments/${saved.id}`], ['GET', '/whops'], ['GET', `/whops/${whop.id}`], ['GET', '/USERS'], ['GET', '//users']];
  for (const [method, path] of adminOnly) {
    assert.equal((await call(method, path + link, { body: method === 'GET' ? undefined : { amount: 1 } })).status, 401, `${method} ${path}`);
  }
  await saved.reload();
  assert.equal(Number(saved.amount), 100);

  // Quản trị có token thì vào được, nhưng không thấy khóa bí mật
  const admin = { headers: { Authorization: `Bearer ${process.env.ADMIN_API_TOKEN}` } };
  for (const path of ['/whops', `/whops/${whop.id}`, '/users']) {
    const r = await call('GET', path, admin);
    assert.equal(r.status, 200);
    assert.ok(!/bi-mat-whop|api_key|client_secret/.test(JSON.stringify(r.body)), path);
  }
  const created = await call('POST', '/users', { ...admin, body: { email: `${run}-c@test.invalid` } });
  assert.equal(created.status, 201);
  assert.equal((await call('POST', '/sessions/checkout', {
    headers: { 'x-key-id': created.body.api_key.key_id, 'x-api-key': created.body.api_key.secret }, body: {},
  })).status, 200);
  delete process.env.ADMIN_API_TOKEN;
  assert.equal((await call('GET', '/users', { headers: { Authorization: 'Bearer ' } })).status, 403);

  // Webhook giả không vào được, webhook thật thì qua
  const event = { data: { id: `pay_${run}`, status: 'paid' } };
  const ts = Math.floor(Date.now() / 1000);
  const sig = crypto.createHmac('sha256', 'khoa-whop').update(`${ts}.${JSON.stringify(event)}`).digest('hex');
  assert.equal((await call('POST', '/webhooks/whop', { body: event })).status, 401);
  assert.equal((await call('POST', '/webhooks/changelly', { body: { orderId: 'x', status: 'finished' } })).status, 503); // chưa đặt khóa
  assert.equal(await db.WhopWh.count({ where: { whop_payment_id: event.data.id } }), 0);
  assert.equal((await call('POST', '/webhooks/whop', { body: event, headers: { 'x-whop-signature': `t=${ts},v1=${sig}` } })).status, 200);
  assert.equal(await db.WhopWh.count({ where: { whop_payment_id: event.data.id } }), 1);
});
