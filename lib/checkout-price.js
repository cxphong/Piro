'use strict';
const { CheckoutSession, NowpaymentPlan, Subscription, Subscription_NowpaymentPlan_Map: PlanMap } = require('../models');

/**
 * Giá phải trả là giá shop đã đặt lúc tạo phiên thanh toán bằng API key. Không bao giờ lấy từ trình duyệt của khách.
 * Trả { amount, currency }, hoặc null nếu phiên này không có giá.
 */
async function checkoutPrice(session) {
  const checkout = await CheckoutSession.findByPk(session.id);
  const amount = Number(checkout?.amount);
  const currency = checkout?.currency?.toLowerCase();
  return Number.isFinite(amount) && amount > 0 && currency ? { amount, currency } : null;
}

/** Gói đăng ký khách chọn có đúng là gói của shop này không. Không thì khách chọn được gói rẻ của shop khác. */
async function isShopPlan(shopId, session, providerPlanId) {
  if (session.meta?.plan_id && String(session.meta.plan_id) !== String(providerPlanId)) return false;
  const plan = await NowpaymentPlan.findOne({ where: { provider_plan_id: String(providerPlanId), active: true } });
  if (!plan) return false;
  const maps = await PlanMap.findAll({ where: { nowpaymentPlanId: plan.id } });
  return (await Subscription.count({ where: { id: maps.map((m) => m.subscriptionId), userId: shopId } })) > 0;
}

module.exports = { checkoutPrice, isShopPlan };
