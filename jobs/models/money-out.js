'use strict';
const { Model, DataTypes } = require('sequelize');

// Mỗi dòng là một lần tiền rời ví của mình: trả cho shop (payout) hoặc hoàn cho khách (refund).
//
// requested  shop đã yêu cầu, chờ ledger giữ tiền
// holding    ledger đã giữ tiền, chờ nhân viên gửi
// sending    một nhân viên đã nhận việc và đang gửi, người khác không được gửi nữa
// succeeded  tiền đã tới nơi
// failed     chắc chắn chưa gửi, tiền trả lại cho shop
// rejected   ledger từ chối, ví dụ shop không đủ tiền
module.exports = (sequelize) => {
  class MoneyOut extends Model {}

  MoneyOut.init(
    {
      id: { type: DataTypes.UUID, defaultValue: DataTypes.UUIDV4, primaryKey: true },
      kind: { type: DataTypes.STRING, allowNull: false }, // payout | refund
      shop_id: { type: DataTypes.UUID, allowNull: false },
      // mã do shop đặt. Gửi lại cùng mã thì trả về yêu cầu cũ, không tạo yêu cầu mới
      request_id: { type: DataTypes.STRING, allowNull: false },
      // hoàn cho đơn nào, chỉ có khi kind là refund
      payment_id: { type: DataTypes.UUID, allowNull: true },
      ledger_payment_id: { type: DataTypes.STRING, allowNull: true },
      currency: { type: DataTypes.STRING, allowNull: false },
      // số phải gửi, theo đơn vị nhỏ nhất. Với refund thì ledger cho biết, nên lúc đầu là NULL
      amount: { type: DataTypes.DECIMAL(38, 0), allowNull: true },
      to_address: { type: DataTypes.STRING, allowNull: false },
      status: { type: DataTypes.STRING, allowNull: false, defaultValue: 'requested' },
      tx_hash: { type: DataTypes.STRING, allowNull: true, unique: true },
      reason: { type: DataTypes.TEXT, allowNull: true }, // vì sao failed hoặc rejected
    },
    {
      sequelize,
      modelName: 'MoneyOut',
      tableName: 'money_out',
      timestamps: true,
      indexes: [
        { unique: true, fields: ['shop_id', 'kind', 'request_id'] },
        { fields: ['status'] },
      ],
    }
  );

  return MoneyOut;
};
