'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const { verifyWhop, verifyChangelly, requireSignature } = require('../lib/webhook-signature');

const now = Date.now();
const seconds = String(Math.floor(now / 1000));
const request = (headers, text) => ({
  rawBody: Buffer.from(text), body: JSON.parse(text), get: (name) => headers[name],
});
const hmac = (secret, text, encoding) => crypto.createHmac('sha256', secret).update(text).digest(encoding);

test('Whop kiểu mới', () => {
  const body = '{"type":"payment.succeeded", "data":{"id":"pay_1"}}'; // có dấu cách, để chắc là ký trên byte gốc
  const headers = (change = {}) => ({
    'webhook-id': 'msg_1', 'webhook-timestamp': seconds,
    'webhook-signature': `v1,${hmac('ws_khoa', `msg_1.${seconds}.${body}`, 'base64')}`, ...change,
  });
  const ok = (h, b = body, key = 'ws_khoa', at = now) => verifyWhop(request(h, b), key, at);
  assert.equal(ok(headers()), true);
  assert.equal(ok(headers({ 'webhook-signature': `v1,cu ${headers()['webhook-signature']}` })), true);
  assert.equal(ok(headers(), body.replace('pay_1', 'pay_2')), false);
  assert.equal(ok(headers({ 'webhook-id': 'msg_2' })), false);
  assert.equal(ok(headers(), body, 'khoa-khac'), false);
  assert.equal(ok(headers(), body, 'ws_khoa', now + 301_000), false); // bắt được rồi gửi lại sau
  assert.equal(ok({}), false);
});

test('Whop kiểu cũ', () => {
  const body = '{"action":"payment.succeeded","data":{"id":"pay_1"}}';
  const good = `t=${seconds},v1=${hmac('khoa', `${seconds}.${body}`, 'hex')}`;
  const ok = (header, b = body) => verifyWhop(request({ 'x-whop-signature': header }, b), 'khoa', now);
  assert.equal(ok(good), true);
  assert.equal(ok(good, body.replace('pay_1', 'pay_2')), false);
  for (const bad of [undefined, '', 'rác', `t=${seconds}`, `t=${seconds},v1=`, `t=${seconds},v1=ab`, good.replace(/t=\d+/, 't=1')]) {
    assert.equal(ok(bad), false, String(bad));
  }
});

test('Changelly', () => {
  const { publicKey, privateKey } = crypto.generateKeyPairSync('rsa', { modulusLength: 2048 });
  const pem = publicKey.export({ type: 'pkcs1', format: 'pem' });
  const signature = crypto.sign('sha256', Buffer.from('{"orderId":"o-1"}'), privateKey).toString('base64');
  const ok = (body, key = pem) => verifyChangelly(request({ 'x-callback-signature': signature }, body), key);
  assert.equal(ok('{"status":"completed","orderId":"o-1"}'), true);
  assert.equal(ok('{"status":"completed","orderId":"o-2"}'), false);
  assert.equal(ok('{"status":"completed"}'), false);
  assert.equal(ok('{"orderId":"o-1"}', Buffer.from(pem).toString('base64')), true);
  assert.equal(verifyChangelly(request({}, '{"orderId":"o-1"}'), pem), false);
});

test('sai chữ ký thì 401, thiếu khóa thì 503, không bao giờ cho qua', () => {
  const run = (verify) => {
    let out;
    requireSignature('test', verify)({}, { sendStatus: (s) => { out = s; } }, () => { out = 'qua'; });
    return out;
  };
  assert.equal(run(() => true), 'qua');
  assert.equal(run(() => false), 401);
  assert.equal(run(() => verifyWhop(request({}, '{}'), '')), 503);
  assert.equal(run(() => verifyChangelly(request({}, '{}'), '')), 503);
});
