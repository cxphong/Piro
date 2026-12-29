'use strict';
const { ApiKey, User } = require('../models');
const { verifySecret } = require('../lib/crypto-utils');

/** Shop gọi bằng header x-key-id và x-api-key. Đúng thì có req.shop. */
module.exports = async function shopAuth(req, res, next) {
  try {
    const keyId = req.get('x-key-id');
    const secret = req.get('x-api-key');
    if (!keyId || !secret) return res.status(401).json({ error: 'missing_api_key' });

    const key = await ApiKey.findOne({ where: { key_id: keyId, active: true } });
    const expired = key?.expires_at && key.expires_at <= new Date();
    if (!key || expired || !(await verifySecret(key.secret_hash, secret))) {
      return res.status(401).json({ error: 'bad_api_key' });
    }
    const shop = await User.findByPk(key.userId);
    if (!shop?.is_active) return res.status(403).json({ error: 'shop_inactive' });
    req.shop = shop;
    next();
  } catch (e) {
    console.error('shopAuth error:', e);
    res.status(500).json({ error: 'internal' });
  }
};
