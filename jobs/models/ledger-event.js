'use strict';
const { Model, DataTypes } = require('sequelize');

// Mỗi dòng là một việc cần báo cho ledger. api ghi, jobs/ledger-sender.js gửi.
module.exports = (sequelize) => {
  class LedgerEvent extends Model {}

  LedgerEvent.init(
    {
      id: { type: DataTypes.UUID, defaultValue: DataTypes.UUIDV4, primaryKey: true },
      // payment_received | settlement | release | provider_refunded
      // payout_start | payout_succeeded | payout_failed | refund_start | refund_succeeded | refund_failed
      kind: { type: DataTypes.STRING, allowNull: false },
      // mã đơn trong ledger, hoặc id của money_out nếu là payout_* và refund_*
      source_id: { type: DataTypes.STRING, allowNull: false },
      // đơn trong bảng payments, NULL nếu tiền về mà không biết của đơn nào
      payment_id: { type: DataTypes.UUID, allowNull: true },
      // gửi nguyên văn cho ledger. Tính một lần rồi giữ nguyên, để gửi lại luôn giống hệt
      body: { type: DataTypes.JSONB, allowNull: true },
      // pending | sent | needs_person | skipped
      status: { type: DataTypes.STRING, allowNull: false, defaultValue: 'pending' },
      attempts: { type: DataTypes.INTEGER, allowNull: false, defaultValue: 0 },
      next_attempt_at: { type: DataTypes.DATE, allowNull: false, defaultValue: DataTypes.NOW },
      last_error: { type: DataTypes.TEXT, allowNull: true },
    },
    {
      sequelize,
      modelName: 'LedgerEvent',
      tableName: 'ledger_events',
      timestamps: true,
      indexes: [
        { unique: true, fields: ['kind', 'source_id'] },
        { fields: ['status', 'next_attempt_at'] },
      ],
    }
  );

  return LedgerEvent;
};
