#!/usr/bin/env node
'use strict';
// Nhân viên trả shop và hoàn khách. Lệnh này không gửi tiền, chỉ ghi lại việc đã làm.
//
//   node bin/money-out.js list                    các khoản đang chờ
//   node bin/money-out.js take <id>               nhận việc, rồi mới đi gửi tiền
//   node bin/money-out.js sent <id> <mã giao dịch>  tiền đã tới nơi
//   node bin/money-out.js failed <id> <lý do>     chắc chắn tiền chưa đi
//
// Không biết tiền đã đi chưa thì xem trên blockchain trước. Đừng đoán là failed.
const { MoneyOut, sequelize } = require('../models');
const { getCurrency, fromUnits } = require('../lib/currencies');
const { take, succeeded, failed } = require('../lib/money-out');

const line = (o) => [o.id, o.kind, o.status, o.amount === null ? '?' : fromUnits(o.amount, getCurrency(o.currency).decimals),
  o.currency, `tới ${o.to_address}`].join('  ');

async function main([command, id, ...rest]) {
  const actions = { take: () => take(id), sent: () => succeeded(id, rest[0]), failed: () => failed(id, rest.join(' ')) };
  if (command === 'list') {
    const rows = await MoneyOut.findAll({ where: { status: ['requested', 'holding', 'sending'] }, order: ['createdAt'], logging: false });
    console.log(rows.map(line).join('\n') || 'không có khoản nào đang chờ');
  } else if (Object.hasOwn(actions, command ?? '') && /^[0-9a-f-]{36}$/i.test(id ?? '')) {
    console.log(line(await actions[command]()));
  } else {
    throw new Error('dùng: list | take <id> | sent <id> <mã giao dịch> | failed <id> <lý do>');
  }
}

sequelize.options.logging = false;
main(process.argv.slice(2))
  .catch((e) => {
    console.error(e.name === 'SequelizeUniqueConstraintError' ? 'mã giao dịch này đã dùng cho khoản khác' : e.message);
    process.exitCode = 1;
  })
  .finally(() => sequelize.close());
