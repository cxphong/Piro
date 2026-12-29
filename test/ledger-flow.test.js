'use strict';
// Đi trọn vòng: webhook thật vào api, qua ledger_events, tới một ledger đang chạy.
// Chỉ chạy với database trống dành cho test, vì nó tạo đơn giả và gửi hết việc đang chờ sang ledger.
// Chạy: TEST_LEDGER_FLOW=1 LEDGER_URL=... LEDGER_API_TOKEN=... npm test
const test = require('node:test');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const http = require('node:http');

const skip = process.env.TEST_LEDGER_FLOW ? false : 'cần TEST_LEDGER_FLOW=1';

test('webhook tới sổ', { skip }, async (t) => {
  process.env.NOWPAYMENTS_IPN_SECRET_KEY = 'khoa-chi-de-test';
  process.env.OUR_FEE_BPS = '200';
  const { Payment, Provider, Session, User, LedgerEvent, sequelize } = require('../models');
  const { sendBatch, reportStuck, releaseAfterDays } = require('../jobs/ledger-sender');
  const jobsDb = require('../jobs/models');
  await sequelize.sync();

  const server = require('../app').listen(0);
  const ledger = { url: process.env.LEDGER_URL, token: process.env.LEDGER_API_TOKEN, releaseAfterDays: 0 };
  t.after(async () => { server.close(); await sequelize.close(); await jobsDb.sequelize.close(); });

  const run = crypto.randomUUID().slice(0, 8);
  const shop = await User.create({ email: `${run}@test.invalid` });
  const session = await Session.create({ expires_at: new Date(Date.now() + 3_600_000) });
  const provider = await Provider.create({ name: 'Crypto', type: 'crypto' });
  const newPayment = (n, owner = shop) => Payment.create({
    session_id: session.id, user_id: owner.id, provider_payment_id: `inv-${run}-${n}`,
    provider_name: 'Crypto', provider_id: provider.id, amount: 100, currency: 'usd', status: 'sending',
  });
  const hook = (n, change = {}) => {
    const data = {
      payment_id: `${run}-${n}`, invoice_id: `inv-${run}-${n}`, payment_status: 'finished', price_amount: 100, price_currency: 'usd',
      outcome_amount: 99.5, outcome_currency: 'usdttrc20', updated_at: '2026-12-24T12:00:00.000Z',
      fee: { withdrawalFee: 0, currency: 'usdttrc20' }, ...change,
    };
    // Như tài liệu NOWPayments: ký trên JSON đã sắp key, còn body gửi đi thì thứ tự bất kỳ
    const sorted = (v) => (v && typeof v === 'object' ? Object.fromEntries(Object.keys(v).sort().map((k) => [k, sorted(v[k])])) : v);
    const body = JSON.stringify(data);
    const sig = crypto.createHmac('sha512', process.env.NOWPAYMENTS_IPN_SECRET_KEY).update(JSON.stringify(sorted(data))).digest('hex');
    return fetch(`http://127.0.0.1:${server.address().port}/webhooks/nowpayments`, {
      method: 'POST', headers: { 'Content-Type': 'application/json', 'x-nowpayments-sig': sig }, body,
    }).then((r) => r.status);
  };
  const event = (n, kind = 'payment_received') => LedgerEvent.findOne({ where: { source_id: `nowpayments-${run}-${n}`, kind } });
  const dueNow = () => LedgerEvent.update({ next_attempt_at: new Date(0) }, { where: { status: 'pending' } });
  const balance = async () => {
    const r = await fetch(`${ledger.url}/v1/shops/${shop.id}/balance?currency=USDTTRC20`, { headers: { Authorization: `Bearer ${ledger.token}` } });
    const b = await r.json();
    return String(BigInt(b.pending) + BigInt(b.available)); // chưa rút được cộng rút được
  };

  assert.equal(releaseAfterDays(undefined), 1);
  assert.equal(releaseAfterDays('0'), 0);
  assert.throws(() => releaseAfterDays('abc'));

  // Gửi 5 webhook giống nhau cùng lúc, vào sổ đúng một lần
  await newPayment(1);
  assert.deepEqual(await Promise.all(Array.from({ length: 5 }, () => hook(1))), Array(5).fill(200));
  assert.equal(await LedgerEvent.count({ where: { source_id: `nowpayments-${run}-1` } }), 1);
  await dueNow();
  await Promise.all([sendBatch(ledger), sendBatch(ledger)]); // hai bản jobs cùng chạy
  assert.equal((await event(1)).status, 'sent');
  assert.equal(await balance(), '97510000'); // 99.5 trừ phí 2%

  // Ledger đã ghi nhưng jobs không nhận được trả lời: gửi lại không ghi thêm
  await LedgerEvent.update({ status: 'pending', next_attempt_at: new Date(0) }, { where: { source_id: `nowpayments-${run}-1` } });
  await sendBatch(ledger);
  assert.equal(await balance(), '97510000');

  // Ledger chết: webhook vẫn 200, việc nằm chờ, ledger sống lại thì vào sổ
  await newPayment(2);
  assert.equal(await hook(2), 200);
  await dueNow();
  await sendBatch({ ...ledger, url: 'http://127.0.0.1:1' });
  let e = await event(2);
  assert.equal(e.status, 'pending');
  assert.ok(e.next_attempt_at > new Date(), 'phải chờ rồi mới thử lại');
  await sendBatch(ledger);
  assert.equal((await event(2)).attempts, 1, 'chưa tới hạn thì chưa gửi');
  await dueNow();
  await sendBatch(ledger);
  assert.equal(await balance(), '195020000');

  // Token sai, hoặc ledger treo: vẫn chờ, không bỏ
  await newPayment(3);
  await hook(3);
  await dueNow();
  await sendBatch({ ...ledger, token: 'sai' });
  assert.equal((await event(3)).status, 'pending');
  const hung = http.createServer(() => {}).listen(0);
  await dueNow();
  await sendBatch({ ...ledger, url: `http://127.0.0.1:${hung.address().port}` });
  hung.closeAllConnections();
  hung.close();
  e = await event(3);
  assert.equal(e.status, 'pending');
  assert.equal(e.last_error, 'TimeoutError');
  await dueNow();
  await sendBatch(ledger);

  // Cùng mã mà khác số tiền thì ledger từ chối, để người xem
  await LedgerEvent.update({ status: 'pending', next_attempt_at: new Date(0), body: { ...e.body, amount: '5' , fee: '0' } }, { where: { id: e.id } });
  await sendBatch(ledger);
  assert.equal((await event(3)).status, 'needs_person');

  // Trạng thái đơn không cho chuyển sang finished, nhưng tiền đã về thật thì vẫn vào sổ
  const p4 = await newPayment(4);
  await p4.update({ status: 'confirmed' });
  assert.equal(await hook(4), 200);
  assert.equal((await event(4)).status, 'pending');

  // Không thấy đơn, loại tiền lạ: không mất, để người xem
  assert.equal(await hook('la'), 200);
  assert.equal((await event('la')).status, 'needs_person');
  await newPayment(5);
  await hook(5, { outcome_currency: 'btc' });
  assert.equal((await event(5)).status, 'needs_person');
  assert.ok((await reportStuck()).needsPerson >= 3);

  // Nhà cung cấp hoàn tiền
  await hook(1, { payment_status: 'refunded' });
  assert.equal((await event(1, 'provider_refunded')).status, 'needs_person');

  // Chữ ký sai thì không ghi gì
  const bad = await fetch(`http://127.0.0.1:${server.address().port}/webhooks/nowpayments`, {
    method: 'POST', headers: { 'Content-Type': 'application/json', 'x-nowpayments-sig': 'sai' }, body: '{"payment_status":"finished"}',
  });
  assert.equal(bad.status, 400);

  // ---------- Từ đây: tiền về ví, trả shop, hoàn khách ----------

  const { hashSecret } = require('../lib/crypto-utils');
  const { MoneyOut, ApiKey } = require('../models');
  const { take, succeeded, failed } = require('../lib/money-out');
  const keyFor = async (user) => {
    const key_id = crypto.randomUUID();
    await ApiKey.create({ userId: user.id, key_id, secret_hash: await hashSecret('bi-mat') });
    return { 'x-key-id': key_id, 'x-api-key': 'bi-mat' };
  };
  const api = async (auth, method, path, body) => {
    const r = await fetch(`http://127.0.0.1:${server.address().port}${path}`, {
      method, headers: { ...auth, 'Content-Type': 'application/json' }, body: body && JSON.stringify(body),
    });
    return { status: r.status, body: await r.json().catch(() => null) };
  };
  // Đẩy hết việc đang chờ, vì mỗi bước vào sổ rồi mới sinh ra bước sau
  const drain = async () => {
    for (let i = 0; i < 6; i++) { await dueNow(); await sendBatch(ledger); }
  };
  const tron = `T${'A'.repeat(33)}`;
  const tx = () => crypto.randomBytes(32).toString('hex');

  const shopB = await User.create({ email: `${run}-b@test.invalid` });
  const [authA, authB] = [await keyFor(shop), await keyFor(shopB)];
  const money = async (auth) => {
    const { pending, available, held } = (await api(auth, 'GET', '/balances/usdttrc20')).body;
    return [pending, available, held];
  };
  assert.deepEqual(await money(authB), ['0', '0', '0']); // shop chưa có đơn nào
  assert.equal((await api({}, 'GET', '/balances/usdttrc20')).status, 401);
  assert.equal((await api({ ...authA, 'x-api-key': 'sai' }, 'GET', '/balances/usdttrc20')).status, 401);

  // Đơn của shop B: tiền về ví, chờ đủ ngày mới cho rút
  const order = await newPayment(20, shopB);
  await hook(20);
  await sendBatch({ ...ledger, releaseAfterDays: 2 });
  await sendBatch({ ...ledger, releaseAfterDays: 2 });
  assert.equal((await event(20, 'settlement')).status, 'sent');
  const release = await event(20, 'release');
  assert.equal(release.status, 'pending');
  assert.ok(release.next_attempt_at - Date.now() > 1.9 * 86_400_000, 'phải chờ 2 ngày');
  assert.deepEqual(await money(authB), ['97.51', '0', '0']);
  await drain(); // coi như đã qua 2 ngày
  assert.deepEqual(await money(authB), ['0', '97.51', '0']);

  // Shop xin rút
  const ask = { request_id: 'rut-1', currency: 'USDTTRC20', amount: '50', address: tron };
  for (const bad of [{ amount: 50 }, { amount: '0' }, { amount: '1.1234567' }, { amount: '-1' }, { currency: 'BTC' }, { address: 'x' }, { request_id: '' }]) {
    assert.equal((await api(authB, 'POST', '/payouts', { ...ask, ...bad })).status, 400, JSON.stringify(bad));
  }
  const asked = await Promise.all(Array.from({ length: 5 }, () => api(authB, 'POST', '/payouts', ask))); // bấm 5 lần
  assert.deepEqual(asked.map((a) => a.status), Array(5).fill(202));
  assert.equal(new Set(asked.map((a) => a.body.id)).size, 1);
  assert.equal((await api(authB, 'POST', '/payouts', { ...ask, amount: '60' })).status, 409);
  const payout = asked[0].body.id;
  assert.equal((await api(authA, 'GET', `/payouts/${payout}`)).status, 404); // shop khác không xem được
  await assert.rejects(take(payout), /đang là requested/); // ledger chưa giữ tiền thì không ai được gửi
  await drain();
  assert.equal((await api(authB, 'GET', `/payouts/${payout}`)).body.status, 'holding');
  assert.deepEqual(await money(authB), ['0', '47.51', '50']);

  // Rút quá số còn lại thì bị từ chối
  const tooMuch = (await api(authB, 'POST', '/payouts', { ...ask, request_id: 'rut-2' })).body.id;
  await drain();
  const refused = (await api(authB, 'GET', `/payouts/${tooMuch}`)).body;
  assert.deepEqual([refused.status, refused.reason], ['rejected', 'insufficient_funds']);

  // Hai nhân viên cùng nhận một khoản thì chỉ một người được
  await assert.rejects(succeeded(payout, tx()), /đang là holding/);
  const took = await Promise.allSettled([take(payout), take(payout)]);
  assert.deepEqual(took.map((r) => r.status).sort(), ['fulfilled', 'rejected']);
  await assert.rejects(succeeded(payout, 'abc'), /mã giao dịch/);
  const hash = tx();
  await succeeded(payout, hash);
  await assert.rejects(failed(payout, 'nhầm'), /đang là succeeded/);
  await drain();
  assert.deepEqual(await money(authB), ['0', '47.51', '0']);

  // Khoản thứ hai không gửi được, tiền trả lại shop. Mã giao dịch cũ không dùng lại được
  const second = (await api(authB, 'POST', '/payouts', { ...ask, request_id: 'rut-3', amount: '7.51' })).body.id;
  await drain();
  assert.deepEqual(await money(authB), ['0', '40', '7.51']);
  await take(second);
  await assert.rejects(succeeded(second, hash));
  await failed(second, 'ví hết TRX');
  await drain();
  assert.deepEqual(await money(authB), ['0', '47.51', '0']);

  // Hoàn tiền: shop B đã rút 50 nên không đủ 97.51, bị từ chối
  const back = { request_id: 'hoan-1', payment_id: order.id, address: tron };
  assert.equal((await api(authA, 'POST', '/refunds', back)).status, 404); // không hoàn được đơn của shop khác
  const poor = (await api(authB, 'POST', '/refunds', back)).body.id;
  await drain();
  assert.equal((await api(authB, 'GET', `/refunds/${poor}`)).body.reason, 'insufficient_funds');

  // Đơn mới, xin hoàn trước khi mở tiền: khách nhận đủ 99.5, gồm cả phí của mình
  const order2 = await newPayment(21, shopB);
  await hook(21);
  await sendBatch({ ...ledger, releaseAfterDays: 2 });
  await sendBatch({ ...ledger, releaseAfterDays: 2 });
  const refund = (await api(authB, 'POST', '/refunds', { ...back, payment_id: order2.id, request_id: 'hoan-2' })).body.id;
  await sendBatch(ledger);
  assert.deepEqual([(await api(authB, 'GET', `/refunds/${refund}`)).body.amount, ...await money(authB)], ['99.5', '0', '47.51', '97.51']);
  await drain(); // tới ngày mở tiền nhưng đơn đang hoàn: chờ, chưa bỏ
  assert.equal((await event(21, 'release')).status, 'pending');
  await take(refund);
  await failed(refund, 'khách đưa sai địa chỉ');
  await drain(); // hoàn hỏng thì tiền vẫn mở cho shop
  assert.equal((await event(21, 'release')).status, 'sent');
  assert.deepEqual(await money(authB), ['0', '145.02', '0']);

  // Hoàn lại lần nữa, lần này xong. Tiền đi từ ví của mình
  const again = (await api(authB, 'POST', '/refunds', { ...back, payment_id: order2.id, request_id: 'hoan-3' })).body.id;
  await drain();
  await take(again);
  await succeeded(again, tx());
  await drain();
  assert.deepEqual(await money(authB), ['0', '47.51', '0']);

  // Hoàn xong trước ngày mở tiền thì việc mở tiền được bỏ
  const order3 = await newPayment(22, shopB);
  await hook(22);
  await sendBatch({ ...ledger, releaseAfterDays: 2 });
  await sendBatch({ ...ledger, releaseAfterDays: 2 });
  const third = (await api(authB, 'POST', '/refunds', { ...back, payment_id: order3.id, request_id: 'hoan-4' })).body.id;
  await sendBatch(ledger);
  await take(third);
  await succeeded(third, tx());
  await drain();
  assert.equal((await event(22, 'release')).status, 'skipped');
  assert.deepEqual(await money(authB), ['0', '47.51', '0']);

  // Không việc nào của shop B bị kẹt
  const ids = (await MoneyOut.findAll({ where: { shop_id: shopB.id } })).map((m) => m.id);
  assert.equal(await LedgerEvent.count({ where: { source_id: ids, status: ['pending', 'needs_person'] } }), 0);
});
