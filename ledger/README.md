# Ledger

Sổ tiền của Omnipay-Hub, viết bằng Go và Postgres. Mục tiêu: không ghi trùng, không lệch số dư, kể cả khi nhiều request cùng lúc.

## Chạy

Cần Go 1.25 trở lên và Docker.

```
docker compose up -d --wait      # bật Postgres để test, cổng 55432
go test -run TestTask01 .        # test phần 1, đổi số để test phần khác
go test -short ./...             # test tất cả, bản nhanh
go test -race ./...              # đủ 10.000 giao dịch, kèm kiểm tra race
docker compose down              # tắt Postgres
```

## Chạy HTTP API

Database trong `docker-compose.yml` nằm trong RAM, chỉ để chạy thử. Tắt container là mất hết.

```
docker compose up -d --wait
export LEDGER_DATABASE_URL='postgres://ledger:ledger@localhost:55432/ledger?sslmode=disable'
export LEDGER_API_TOKEN=$(openssl rand -hex 32)
go run ./cmd/ledger migrate      # tạo bảng, chạy lại nhiều lần không sao
go run ./cmd/ledger              # nghe ở 127.0.0.1:8090, đổi bằng LEDGER_ADDR
```

Mở Terminal khác, đặt lại đúng `LEDGER_API_TOKEN` rồi thử:

```
curl -s localhost:8090/v1/payments -H "Authorization: Bearer $LEDGER_API_TOKEN" -d '{
  "payment_id":"123","shop_id":"ABC","provider":"nowpayments","currency":"USDT",
  "amount":"100","fee":"2","occurred_at":"2026-12-24T12:00:00Z"}'
curl -s 'localhost:8090/v1/shops/ABC/balance?currency=USDT' -H "Authorization: Bearer $LEDGER_API_TOKEN"
```

| Gọi | Khi nào |
|---|---|
| `POST /v1/payments` | Khách đã trả xong |
| `POST /v1/settlements` | Tiền đã về ví |
| `POST /v1/payments/{id}/release` | Cho shop rút tiền của đơn đó |
| `POST /v1/refunds` | Trước khi hoàn tiền cho khách |
| `POST /v1/refunds/{id}/succeeded`, `/failed` | Biết chắc kết quả hoàn |
| `POST /v1/payouts` | Trước khi trả tiền cho shop |
| `POST /v1/payouts/{id}/succeeded`, `/failed` | Biết chắc kết quả trả |
| `GET /v1/shops/{id}/balance?currency=USDT` | Xem tiền của shop |

- Số tiền là chuỗi, theo đơn vị nhỏ nhất.
- Gửi lại cùng mã thì không ghi thêm. Timeout hoặc lỗi 500 thì cứ gửi lại y như cũ.
- Với refund và payout, chỉ gọi ra ngoài khi `status` trả về là `holding`.
- Hoàn tiền thì gửi khách `customer_amount`, không phải `amount`. Lúc báo `succeeded` phải nói `paid_from` là `wallet` hay `provider`.

## Sửa đơn ghi nhầm

Đơn 123 giá 100 mà ghi thành 1000:

```
go run ./cmd/ledger correct -id fix-1 -payment 123 -amount 100 -fee 2 -reason "gõ dư số 0, Lan duyệt"
```

Dòng cũ giữ nguyên, sổ chỉ ghi thêm. Shop đã rút mất phần dư, hoặc đơn đang hoàn, thì lệnh bị từ chối và không ghi gì.

## Nối với api

```
Khách trả:  NOWPayments báo finished -> khách trả -> tiền về ví -> chờ RELEASE_AFTER_DAYS -> shop rút được
Trả shop:   shop POST /payouts -> ledger giữ tiền -> nhân viên gửi -> báo kết quả
Hoàn khách: shop POST /refunds -> ledger giữ tiền -> nhân viên gửi -> báo kết quả
```

- `api` ghi việc cần báo vào bảng `ledger_events`, `jobs/ledger-sender.js` gửi sang ledger. Ledger chết thì việc nằm chờ, sống lại thì gửi tiếp, lâu nhất 5 phút thử một lần.
- Số tiền ghi vào sổ là `outcome_amount`, tức là số thật nhận được, không phải giá đơn.
- Giả định: ví nhận tiền ở NOWPayments là ví của mình, nên `finished` nghĩa là tiền đã về ví. Dùng Custody của họ thì giả định này sai.
- Không chắc thì không đoán. Dòng đó thành `needs_person` và `last_error` nói lý do:
  `SELECT * FROM ledger_events WHERE status = 'needs_person'`.
  Xử lý xong, muốn gửi lại thì sửa `body` cho đúng rồi đặt `status = 'pending'`.

Shop gọi bằng header `x-key-id` và `x-api-key`. Gửi lại cùng `request_id` thì không tạo khoản mới.

```
GET  /balances/USDTTRC20
POST /payouts  {"request_id":"rut-1","currency":"USDTTRC20","amount":"98.5","address":"T..."}
POST /refunds  {"request_id":"hoan-1","payment_id":"<id đơn>","address":"<ví của khách>"}
GET  /payouts/<id>    GET /refunds/<id>
```

Code không tự gửi tiền. Nhân viên gửi, và ghi lại bằng lệnh này:

```
docker compose exec api node bin/money-out.js list
docker compose exec api node bin/money-out.js take <id>                  # nhận việc TRƯỚC khi gửi, để không ai gửi trùng
docker compose exec api node bin/money-out.js sent <id> <mã giao dịch>   # tiền đã tới nơi
docker compose exec api node bin/money-out.js failed <id> <lý do>        # CHẮC CHẮN tiền chưa đi
```

Đặt trong `.env` ở thư mục `payment`:

| Biến | Nghĩa |
|---|---|
| `LEDGER_API_TOKEN` | Ít nhất 32 ký tự, tạo bằng `openssl rand -hex 32` |
| `OUR_FEE_BPS` | Phí của mình, 200 là 2%. Chưa đặt thì đơn nào cũng thành `needs_person` |
| `RELEASE_AFTER_DAYS` | Tiền về ví bao nhiêu ngày thì cho shop rút. Không đặt là 1 |
| `LEDGER_DB_PASSWORD` | Mật khẩu database của ledger. Đặt trước lần chạy đầu tiên |

Chưa nối: webhook của Whop, Changelly.

## Log và cảnh báo

Server ghi mỗi request một dòng JSON, có mã đơn, status và số mili giây. Tìm một đơn: lọc log theo `payment_id`.

Server cũng tự kiểm tra lúc khởi động và mỗi 10 phút. Có chuyện mới thì ghi log mức ERROR và gửi tới webhook, mỗi chuyện chỉ báo một lần:

| Chuyện | Nghĩa là | Làm gì |
|---|---|---|
| `SỔ LỆCH` | số dư khác tổng các dòng, có lỗi hoặc ai đó sửa tay | dừng trả shop, tìm nguyên nhân, đừng sửa số dư cho khớp |
| đang giữ tiền mà chưa có kết quả | trả shop hoặc hoàn tiền chưa rõ xong chưa | tra bên nhà cung cấp hoặc blockchain rồi báo succeeded hoặc failed |
| khách đã trả mà chưa mở cho shop rút | tiền chưa về, hoặc `api` quên gọi release | xem đợt tiền về, rồi gọi release |

Kiểm tra ngay bằng tay: `go run ./cmd/ledger check`. Có chuyện thì in ra và thoát với mã 1.

| Biến | Mặc định | |
|---|---|---|
| `LEDGER_ALERT_WEBHOOK` | không có | nơi nhận cảnh báo, dạng incoming webhook của Slack. Là bí mật |
| `LEDGER_CHECK_EVERY` | `10m` | bao lâu kiểm tra một lần |
| `LEDGER_HOLD_LIMIT` | `1h` | giữ tiền quá lâu thì báo |
| `LEDGER_PAYMENT_LIMIT` | `72h` | đơn chưa mở quá lâu thì báo |

Kiểm tra sổ đọc lại toàn bộ các dòng, nên khi sổ lớn thì tăng `LEDGER_CHECK_EVERY`. Server chết thì không ai tự báo, phải có bên ngoài gọi `GET /healthz`.

## Đối soát

So sổ với bên ngoài. Lệnh chỉ đọc và chỉ ra chỗ lệch, không tự sửa sổ.

```
go run ./cmd/ledger reconcile -source nowpayments -currency USDT \
  -from 2026-12-24T00:00:00+07:00 -to 2026-12-25T00:00:00+07:00 \
  -file bao-cao.csv -balance 100
```

Báo cáo là CSV, số tiền theo đơn vị nhỏ nhất:

```
kind,id,amount
payment,123,100
settlement,s1,100
```

| `-source` | Thấy những gì | `amount` | `-balance` |
|---|---|---|---|
| mã nhà cung cấp | `payment`, `settlement`, `refund` họ tự hoàn | tiền về là số **chưa** trừ phí | tiền họ đang giữ cho mình |
| `wallet` | `settlement`, `payout`, `refund` mình tự gửi | tiền về là số **đã** trừ phí | số dư ví trên blockchain |

- `LỆCH`: cần người xem, lệnh thoát với mã 1. `CHỜ`: sát giờ cắt kỳ hoặc đang gửi, lần sau xem lại.
- Chạy cả hai nguồn. Nhà cung cấp báo sai mà sổ ghi theo thì chỉ ví thật mới lộ ra.
- Sau khi biết nguyên nhân: thiếu thì gọi API ghi bổ sung, sai số tiền thì dùng `ledger correct`.
- Chưa có: đổi báo cáo gốc của từng nhà cung cấp sang ba cột này, và lưu lại chỗ lệch để giao người xử lý.

## Đo tốc độ

```
go run ./cmd/loadtest -workers 32 -delay 1ms    # đơn chia cho 200 shop, database cách 1ms
go run ./cmd/loadtest -workers 32 -delay 1ms -shops 1    # mọi đơn dồn vào một shop
```

Postgres trong `docker-compose.yml` tắt fsync và nằm trong RAM, nên số đo ở đây chỉ để so trước với sau, không phải số của production.

## Đọc code theo thứ tự

| Test | Phần | File |
|---|---|---|
| 1 | Mở tài khoản, đọc số dư | `accounts.go` |
| 2 | Ghi một giao dịch | `transactions.go`: `post`, `lockBalances` |
| 3 | Chống ghi trùng | `transactions.go`: `post` |
| 4 | Thu tiền, tiền về, mở tiền cho shop | `rules.go`, `flows.go` |
| 5 | Bút toán đảo | `transactions.go`: `Reverse` |
| 6 | Kiểm tra sổ, số dư theo ngày | `check.go` |
| 8 | Giữ tiền, nhả tiền | `holds.go` |
| 9 | Chốt khoản giữ thành giao dịch | `holds.go`, `post` |
| 10 | Nhiều request cùng lúc | `transactions.go`: `lockBalances` |
| 11 | Chạy lại khi deadlock | `db.go`: `inTx` |
| 12 | Hoàn tiền | `rules.go`, `flows.go` |
| 13 | Trả tiền cho shop | `rules.go`, `flows.go` |
| 14 | Tài khoản nóng chia nhiều ngăn | `types.go`: `Slots`, `transactions.go`: `slotFor`, `lockBalances` |
| 15 | Sửa đơn ghi nhầm số tiền | `corrections.go` |
| 16 | Tìm sổ lệch và tiền kẹt | `problems.go` |
| 17 | Đối soát | `reconcile.go`, `report.go` |
| `TestWatch` | Cảnh báo | `watch/watch.go` |
| `TestAPI` | HTTP API | `httpapi/api.go`, `cmd/ledger/main.go` |

Đọc trước: `types.go` (kiểu dữ liệu và lỗi), `amount.go` (số tiền), `migrations/001_schema.sql` (5 bảng).

## Luật không được phá

1. Tổng debit bằng tổng credit trong mỗi giao dịch.
2. Không sửa, không xóa dòng đã ghi. Ghi sai thì ghi giao dịch đảo.
3. Số dư cập nhật cùng transaction với các dòng.
4. Giữ tiền trước, gọi ra ngoài sau. Timeout không phải là thất bại.

## Chưa có

- Nhận event từ Kafka.
- API cho nhân viên: xem lịch sử sổ, bắt buộc hai người duyệt. Sửa đơn ghi nhầm shop.
- User database chỉ có quyền cần thiết.
- Hoàn một phần, đổi tiền, phí mạng blockchain.
