-- LEDGER v2: đọc tên là hiểu. Số tiền là số nguyên theo đơn vị nhỏ nhất.

-- 1. Có những tài khoản nào, của ai
CREATE TABLE accounts (
  id            uuid PRIMARY KEY,
  name          text NOT NULL,             -- "Shop ABC: rút được"
  account_type  text NOT NULL,
  owner_type    text NOT NULL,             -- shop, hoặc platform là mình
  owner_id      text NOT NULL,             -- mã shop, hoặc 'omnipay'
  provider_code text,                      -- ai đang giữ hộ, chỉ có ở held_by_provider
  increases_on  text NOT NULL,             -- ghi bên nào thì số dư tăng
  currency      text NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now(),
  UNIQUE NULLS NOT DISTINCT (account_type, owner_type, owner_id, provider_code, currency),
  UNIQUE (id, currency),
  -- mỗi loại tài khoản chỉ có một cách khai đúng
  CONSTRAINT account_type_valid CHECK (
    CASE account_type
      WHEN 'held_by_provider'  THEN increases_on = 'debit'  AND owner_type = 'platform' AND provider_code IS NOT NULL
      WHEN 'our_wallet'        THEN increases_on = 'debit'  AND owner_type = 'platform' AND provider_code IS NULL
      WHEN 'provider_fee_paid' THEN increases_on = 'debit'  AND owner_type = 'platform' AND provider_code IS NULL
      WHEN 'shop_pending'      THEN increases_on = 'credit' AND owner_type = 'shop'     AND provider_code IS NULL
      WHEN 'shop_available'    THEN increases_on = 'credit' AND owner_type = 'shop'     AND provider_code IS NULL
      WHEN 'our_fee_earned'    THEN increases_on = 'credit' AND owner_type = 'platform' AND provider_code IS NULL
      ELSE false
    END),
  CHECK (owner_id <> '' AND (owner_type <> 'platform' OR owner_id = 'omnipay'))
);

-- 2. Việc gì đã xảy ra, từ đơn nào. Chỉ ghi thêm
CREATE TABLE ledger_transactions (
  id                      uuid PRIMARY KEY,
  transaction_type        text NOT NULL CHECK (transaction_type IN
    ('payment_received','provider_settled','shop_funds_released','refund_completed','shop_paid_out','reversal')),
  reference_type          text NOT NULL CHECK (reference_type IN ('payment','settlement','refund','payout','transaction')),
  reference_id            text NOT NULL,   -- mã đơn, mã đợt tiền về, mã hoàn, mã trả shop
  description             text NOT NULL,   -- câu cho người đọc
  idempotency_key         text NOT NULL UNIQUE,
  request_hash            bytea NOT NULL,  -- cùng key mà khác nội dung thì báo lỗi
  reverses_transaction_id uuid UNIQUE REFERENCES ledger_transactions(id),
  occurred_at             timestamptz NOT NULL,
  created_at              timestamptz NOT NULL DEFAULT now(),
  CHECK ((transaction_type = 'reversal') = (reverses_transaction_id IS NOT NULL))
);
CREATE INDEX ON ledger_transactions (reference_type, reference_id);

-- 3. Việc đó cộng trừ tài khoản nào. Chỉ ghi thêm
CREATE TABLE ledger_entries (
  id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  transaction_id uuid NOT NULL REFERENCES ledger_transactions(id),
  account_id     uuid NOT NULL,
  direction      text NOT NULL CHECK (direction IN ('debit','credit')),
  amount         numeric(38,0) NOT NULL CHECK (amount > 0),
  currency       text NOT NULL,
  slot           int NOT NULL DEFAULT 0,   -- ghi vào ngăn nào của tài khoản, xem account_balances
  balance_after  numeric(38,0) NOT NULL,   -- số dư của ngăn đó ngay sau dòng này
  FOREIGN KEY (account_id, currency) REFERENCES accounts(id, currency)
);
CREATE INDEX ON ledger_entries (account_id, id);
CREATE INDEX ON ledger_entries (transaction_id);

-- 4. Số dư hiện tại. Tài khoản của shop và ví có một dòng, số dư là dòng đó.
-- held_by_provider và our_fee_earned đơn nào cũng ghi vào, nên chia thành nhiều ngăn (slot)
-- để các đơn không phải chờ nhau. Số dư của tài khoản là tổng các ngăn.
CREATE TABLE account_balances (
  account_id       uuid NOT NULL REFERENCES accounts(id),
  slot             int NOT NULL DEFAULT 0 CHECK (slot >= 0),
  total_amount     numeric(38,0) NOT NULL DEFAULT 0,
  held_amount      numeric(38,0) NOT NULL DEFAULT 0 CHECK (held_amount >= 0),
  available_amount numeric(38,0) GENERATED ALWAYS AS (total_amount - held_amount) STORED,
  can_be_negative  boolean NOT NULL DEFAULT false,
  updated_at       timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (account_id, slot),
  CONSTRAINT not_enough_money CHECK (can_be_negative OR total_amount - held_amount >= 0)
);

-- 5. Tiền đang tạm giữ, để làm gì
CREATE TABLE holds (
  id              uuid PRIMARY KEY,
  account_id      uuid NOT NULL REFERENCES accounts(id),
  amount          numeric(38,0) NOT NULL CHECK (amount > 0),
  reason          text NOT NULL CHECK (reason IN ('refund','payout')),
  reference_id    text NOT NULL,           -- mã hoàn hoặc mã trả shop
  payment_id      text,                    -- hoàn cho đơn nào, chỉ có khi reason là refund
  status          text NOT NULL CHECK (status IN ('holding','completed','released')),
  transaction_id  uuid UNIQUE REFERENCES ledger_transactions(id),
  idempotency_key text NOT NULL UNIQUE,
  created_at      timestamptz NOT NULL DEFAULT now(),
  closed_at       timestamptz,
  CHECK ((status = 'completed') = (transaction_id IS NOT NULL)),
  CHECK ((status = 'holding') = (closed_at IS NULL)),
  CHECK ((reason = 'refund') = (payment_id IS NOT NULL))
);
-- Mỗi đơn chỉ có một lần hoàn đang chạy hoặc đã xong. Hoàn thất bại (released) thì được thử lại
CREATE UNIQUE INDEX one_refund_per_payment ON holds (payment_id) WHERE reason = 'refund' AND status <> 'released';

-- Để đọc sổ: hiện tên tài khoản và số cộng trừ có dấu
CREATE VIEW ledger_history AS
SELECT e.id, t.description, a.name AS account_name, e.direction, e.amount,
       CASE WHEN e.direction = a.increases_on THEN e.amount ELSE -e.amount END AS balance_change,
       e.slot, e.balance_after, e.currency, t.reference_type, t.reference_id, t.occurred_at
FROM ledger_entries e
JOIN ledger_transactions t ON t.id = e.transaction_id
JOIN accounts a ON a.id = e.account_id;

-- Tổng debit phải bằng tổng credit, và có ít nhất 2 dòng
CREATE FUNCTION check_transaction_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE tx uuid;
BEGIN
  IF TG_TABLE_NAME = 'ledger_entries' THEN tx := NEW.transaction_id; ELSE tx := NEW.id; END IF;
  IF (SELECT count(*) FROM ledger_entries WHERE transaction_id = tx) < 2 THEN
    RAISE EXCEPTION 'giao dịch % cần ít nhất 2 dòng', tx;
  END IF;
  IF EXISTS (SELECT 1 FROM ledger_entries WHERE transaction_id = tx GROUP BY currency
             HAVING sum(CASE direction WHEN 'debit' THEN amount ELSE -amount END) <> 0) THEN
    RAISE EXCEPTION 'giao dịch % lệch debit và credit', tx;
  END IF;
  RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER entries_balanced AFTER INSERT ON ledger_entries
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_transaction_balanced();
CREATE CONSTRAINT TRIGGER transaction_has_entries AFTER INSERT ON ledger_transactions
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_transaction_balanced();

-- Không thêm dòng vào giao dịch đã ghi xong. Ứng dụng không được tự truyền created_at
CREATE FUNCTION forbid_late_entry() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM ledger_transactions WHERE id = NEW.transaction_id AND created_at <> now()) THEN
    RAISE EXCEPTION 'giao dịch % đã đóng', NEW.transaction_id;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER entry_not_late BEFORE INSERT ON ledger_entries FOR EACH ROW EXECUTE FUNCTION forbid_late_entry();

-- Không sửa, không xóa sổ
CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION '% chỉ được ghi thêm', TG_TABLE_NAME; END $$;
CREATE TRIGGER transactions_append_only BEFORE UPDATE OR DELETE ON ledger_transactions FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER entries_append_only BEFORE UPDATE OR DELETE ON ledger_entries FOR EACH ROW EXECUTE FUNCTION forbid_change();
