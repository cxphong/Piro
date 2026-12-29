'use strict';

// Kiểm tra webhook có đúng do nhà cung cấp gửi không. Ký trên đúng từng byte họ gửi (req.rawBody),
// vì đọc JSON rồi viết lại thì có thể khác, và chữ ký sẽ sai.
//
// Thiếu khóa thì ném lỗi, không bao giờ cho qua: webhook giả là đơn giả.

const crypto = require('crypto');
const { ChangellyFiatClient } = require('@changelly/fiat-api-sdk-node');

class MissingKeyError extends Error {}

const MAX_SKEW_SECONDS = 300;

function sameBytes(a, b) {
  const x = Buffer.from(a);
  const y = Buffer.from(b);
  return x.length === y.length && crypto.timingSafeEqual(x, y);
}

function isFresh(seconds, now) {
  return /^\d+$/.test(seconds ?? '') && Math.abs(now / 1000 - Number(seconds)) <= MAX_SKEW_SECONDS;
}

/**
 * Whop có hai kiểu, tùy phiên bản webhook đã chọn trên trang của họ:
 *   v1 (mới): header webhook-id, webhook-timestamp, webhook-signature = "v1,<base64>", ký "id.timestamp.body"
 *   v5 (cũ):  header x-whop-signature = "t=<giây>,v1=<hex>", ký "t.body"
 */
function verifyWhop(req, secret = process.env.WHOP_WEBHOOK_SECRET, now = Date.now()) {
  if (!secret) throw new MissingKeyError('chưa đặt WHOP_WEBHOOK_SECRET');
  if (!req.rawBody) return false;
  const sign = (prefix, encoding) => crypto.createHmac('sha256', secret).update(prefix).update(req.rawBody).digest(encoding);

  const signature = req.get('webhook-signature');
  if (signature) {
    const id = req.get('webhook-id');
    const timestamp = req.get('webhook-timestamp');
    if (!id || !isFresh(timestamp, now)) return false;
    const expected = `v1,${sign(`${id}.${timestamp}.`, 'base64')}`;
    return signature.split(' ').some((s) => sameBytes(s, expected)); // lúc đổi khóa thì có nhiều chữ ký
  }

  const old = Object.fromEntries((req.get('x-whop-signature') ?? '').split(',').map((p) => p.trim().split('=')));
  if (!old.v1 || !isFresh(old.t, now)) return false;
  return sameBytes(old.v1, sign(`${old.t}.`, 'hex'));
}

/**
 * Changelly chỉ ký mã đơn, không ký trạng thái và số tiền. Nên chữ ký đúng chỉ chứng minh Changelly có gửi
 * webhook cho đơn này. Trước khi ghi tiền vào ledger thì phải hỏi lại API của họ.
 */
function verifyChangelly(req, callbackPublicKey = process.env.CHANGELLY_CALLBACK_PUBLIC_KEY) {
  if (!callbackPublicKey) throw new MissingKeyError('chưa đặt CHANGELLY_CALLBACK_PUBLIC_KEY');
  const signature = req.get('x-callback-signature');
  const orderId = req.body?.orderId;
  if (!signature || typeof orderId !== 'string' || !orderId) return false;
  // Thư viện của họ cần cả khối PEM được mã hóa base64. Dán thẳng PEM vào .env cũng được
  const key = callbackPublicKey.includes('BEGIN') ? Buffer.from(callbackPublicKey).toString('base64') : callbackPublicKey;
  return new ChangellyFiatClient({ publicKey: '', privateKey: '', callbackPublicKey: key }).validateOrderCallbackSignature(signature, orderId);
}

/** Middleware: sai chữ ký thì 401, thiếu khóa thì 503 để nhà cung cấp gửi lại sau. */
const requireSignature = (name, verify) => (req, res, next) => {
  try {
    if (verify(req)) return next();
    console.error(`webhook ${name}: sai chữ ký, bỏ qua`);
    return res.sendStatus(401);
  } catch (e) {
    console.error(`webhook ${name}: không kiểm tra được chữ ký:`, e.message);
    return res.sendStatus(503);
  }
};

module.exports = { verifyWhop, verifyChangelly, requireSignature };
