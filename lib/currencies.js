'use strict';

// Các đồng mình nhận và trả được. Mỗi mạng là một loại tiền riêng, vì nằm ở ví khác nhau.
const CURRENCIES = {
  USDTTRC20: { decimals: 6, address: /^T[1-9A-HJ-NP-Za-km-z]{33}$/, txHash: /^[0-9a-f]{64}$/i },
  USDTERC20: { decimals: 6, address: /^0x[0-9a-f]{40}$/i, txHash: /^0x[0-9a-f]{64}$/i },
};

/** Trả thông tin của đồng tiền, viết hoa hay thường đều được. Không có thì null. */
function getCurrency(code) {
  const name = String(code ?? '').toUpperCase();
  return Object.hasOwn(CURRENCIES, name) ? { code: name, ...CURRENCIES[name] } : null;
}

/**
 * Đổi 98.5 thành 98500000n (6 chữ số lẻ). Tính bằng chuỗi, vì số thực làm sai tiền.
 * Phần nhỏ hơn đơn vị nhỏ nhất thì bỏ, để không bao giờ ghi nhiều hơn số đã nhận.
 * Trả null nếu không phải số dương viết bình thường.
 */
function toUnits(value, decimals) {
  const m = /^(\d{1,20})(?:\.(\d+))?$/.exec(String(value ?? ''));
  if (!m) return null;
  const units = BigInt(m[1] + (m[2] || '').slice(0, decimals).padEnd(decimals, '0'));
  return units > 0n ? units : null;
}

/** Đổi 98500000 thành "98.5". */
function fromUnits(units, decimals) {
  const s = String(units).padStart(decimals + 1, '0');
  return `${s.slice(0, -decimals)}.${s.slice(-decimals)}`.replace(/\.?0+$/, '');
}

module.exports = { getCurrency, toUnits, fromUnits };
