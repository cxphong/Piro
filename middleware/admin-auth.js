'use strict';
const crypto = require('crypto');

const hash = (s) => crypto.createHash('sha256').update(s).digest();

/** Trang quản trị: cần header "Authorization: Bearer <ADMIN_API_TOKEN>". Chưa đặt token thì khóa hẳn. */
module.exports = function adminAuth(req, res, next) {
  const token = process.env.ADMIN_API_TOKEN ?? '';
  if (token.length < 32) return res.status(403).json({ error: 'admin_disabled' });
  const given = /^Bearer (.+)$/.exec(req.get('authorization') ?? '')?.[1] ?? '';
  if (!crypto.timingSafeEqual(hash(given), hash(token))) return res.status(401).json({ error: 'unauthorized' });
  next();
};
